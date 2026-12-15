package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
)

// Raft 的日志和任期也放进 SQLite：一批日志一次事务、一次落盘，比逐条写文件快，
// 崩溃恢复也不用自己处理半截文件。
const raftSchema = `
CREATE TABLE IF NOT EXISTS logs (
  idx         INTEGER PRIMARY KEY,
  term        INTEGER NOT NULL,
  type        INTEGER NOT NULL,
  data        BLOB,
  appended_at TEXT NOT NULL DEFAULT '',
  extensions  BLOB
);
CREATE TABLE IF NOT EXISTS stable (
  k BLOB PRIMARY KEY,
  v BLOB NOT NULL
) WITHOUT ROWID;
`

type raftStore struct {
	db     *sql.DB
	path   string // 库文件的位置，后台检查点照着它另开一条连接
	ctx    context.Context
	cancel context.CancelFunc

	// 后台检查点和它那条连接，只有调过 startCheckpoints 才有。
	ck   *checkpointer
	ckDB *sql.DB

	// isLeader 用来判断「现在是不是主节点」，由 raftGroup 在建好 Raft 之后填。
	isLeader func() bool
	// onFail 在日志落盘出错时调用（raftGroup 填：停掉整个节点）。
	onFail func(error)

	// 日志一律先进队列，由后台一个协程写（写一批 = 一个事务 + 一次落盘），先后顺序只有这一个地方管。
	// 区别只在调用方等不等：
	//   从节点等。Raft 在处理主节点发来的消息时调 StoreLogs，它返回之后才回「收到」，
	//     所以从节点回「收到」时日志一定已经落盘。
	//   主节点不等。主节点的日志是在 Raft 自己的主循环里存的，等落盘会卡住整个循环（后面的日志发不出去、
	//     从节点的回执也处理不了）。不等并不会让一次写少等落盘：应用日志之前会先等这一条落盘
	//     （见 raftGroup.applyCommand），而应用日志不在那个主循环里。
	// 主节点不等还有个好处：一次落盘还没做完时又来了几条日志，它们会并进同一次落盘。
	qmu     sync.Mutex
	q       []*raft.Log
	wake    chan struct{} // 有活干了往里放一个信号（容量 1）
	idle    chan struct{} // 队列空、后台也没在写的时候是关闭的
	writing bool
	done    chan struct{} // 后台协程退出了

	// durable 是已经落盘的最大序号；它变了就关掉 durableCh 再换一个新的。
	// 落盘出了错记在 failErr 里，等的人都会拿到它。
	dmu       sync.Mutex
	durable   uint64
	durableCh chan struct{}
	failErr   error

	// 下面三项记录「日志落盘」这件事：每写完一批日志 persistSeq 加一、persistCh 关掉再换一个新的。
	// 主节点排下一批命令之前要等它（见 raftGroup.commitQueue）：上一批还在落盘时到的命令并进下一批。
	// 落盘快的机器上这一步几乎不等；落盘慢的机器上一批就能带上更多命令，全体节点都少落几次盘。
	persistMu  sync.Mutex
	persistSeq atomic.Uint64
	persistCh  chan struct{}

	// slow 一直有值：一批日志落盘超过 slowOp 才会被叫到。平时一次落盘十几毫秒，超过两百说明卡在盘上了，
	// 排查卡顿要靠它。
	slow func(n int, d time.Duration)
}

// closedCh 是一个已经关闭的通道。
var closedCh = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

func openRaftStore(path string) (*raftStore, error) {
	// 自动检查点关掉，改由后台定时做（见 startCheckpoints）：放在提交里做，就是某一批日志的落盘替所有人等。
	// synchronous(FULL)：日志是唯一的事实来源，提交了的日志必须在盘上。
	dsn := filepath.ToSlash(path) + "?_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=wal_autocheckpoint(0)&_pragma=temp_store(MEMORY)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	if _, err := db.Exec(raftSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("raft store: %w", err)
	}
	s := &raftStore{
		db:        db,
		path:      filepath.ToSlash(path),
		wake:      make(chan struct{}, 1),
		idle:      closedCh,
		done:      make(chan struct{}),
		durableCh: make(chan struct{}),
		persistCh: make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	// 已经在盘上的那些不用等。
	if last, err := s.edge("MAX"); err == nil {
		s.durable = last
	}
	go s.writeLoop()
	return s, nil
}

// afterPersist 给出一个通道：它关闭表示「第 seq 轮之后又有一次日志落盘完成」。已经有过就返回 nil，不用等。
func (s *raftStore) afterPersist(seq uint64) <-chan struct{} {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.persistSeq.Load() > seq {
		return nil
	}
	return s.persistCh
}

func (s *raftStore) persistDone() {
	s.persistSeq.Add(1)
	s.persistMu.Lock()
	close(s.persistCh)
	s.persistCh = make(chan struct{})
	s.persistMu.Unlock()
}

// startCheckpoints 起后台检查点。日志库只有一条连接，写日志的协程一直要用它，所以检查点另开一条连接，
// 两边互不等待：检查点正在回填的时候，新日志照样能往 WAL 里追加。
func (s *raftStore) startCheckpoints(log *slog.Logger) error {
	if s.ck != nil {
		return nil
	}
	db, err := openCheckpointConn(s.path)
	if err != nil {
		return err
	}
	s.ckDB = db
	s.ck = startCheckpointer(db, 0, log)
	return nil
}

func (s *raftStore) Close() error {
	// 关之前让排队的日志写完。正常停机时 Raft 先停了，队列本来就是空的；万一盘卡住了，最多等 5 秒。
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	s.qmu.Lock()
	ch := s.idle
	s.qmu.Unlock()
	select {
	case <-ch:
	case <-timer.C:
	}
	s.cancel()
	<-s.done
	if s.ck != nil {
		s.ck.Close()
		s.ck = nil
		_ = s.ckDB.Close()
	}
	return s.db.Close()
}

func (s *raftStore) FirstIndex() (uint64, error) { return s.edge("MIN") }

func (s *raftStore) LastIndex() (uint64, error) { return s.edge("MAX") }

// edge 取第一条或最后一条日志的序号。读之前先等排队的日志写完，不然会把还没写的漏掉。
func (s *raftStore) edge(fn string) (uint64, error) {
	if err := s.drain(); err != nil {
		return 0, err
	}
	var v sql.NullInt64
	if err := s.db.QueryRowContext(s.ctx, `SELECT `+fn+`(idx) FROM logs`).Scan(&v); err != nil || !v.Valid {
		return 0, err
	}
	return uint64(v.Int64), nil
}

func (s *raftStore) GetLog(index uint64, log *raft.Log) error {
	if err := s.drain(); err != nil {
		return err
	}
	var typ int
	var appended string
	err := s.db.QueryRowContext(s.ctx, `SELECT term, type, data, appended_at, extensions FROM logs WHERE idx = ?`, index).
		Scan(&log.Term, &typ, &log.Data, &appended, &log.Extensions)
	if errors.Is(err, sql.ErrNoRows) {
		return raft.ErrLogNotFound
	}
	if err != nil {
		return err
	}
	log.Index = index
	log.Type = raft.LogType(typ)
	log.AppendedAt = parseTime(appended)
	return nil
}

func (s *raftStore) StoreLog(log *raft.Log) error { return s.StoreLogs([]*raft.Log{log}) }

// StoreLogs 把一批日志写下去。主节点排进队列就返回，其余角色等它落了盘才返回（原因见 raftStore 的字段说明）。
func (s *raftStore) StoreLogs(logs []*raft.Log) error {
	s.enqueue(logs)
	if s.asyncOK() {
		return nil
	}
	if err := s.drain(); err != nil {
		return err
	}
	s.dmu.Lock()
	err := s.failErr
	s.dmu.Unlock()
	return err
}

func (s *raftStore) asyncOK() bool {
	return s.isLeader != nil && s.isLeader()
}

// enqueue 把日志排到队尾。
func (s *raftStore) enqueue(logs []*raft.Log) {
	s.qmu.Lock()
	if len(s.q) == 0 && !s.writing {
		s.idle = make(chan struct{})
	}
	s.q = append(s.q, logs...)
	s.qmu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// drain 等排在前面（包括刚排进去）的日志都写完。
func (s *raftStore) drain() error {
	s.qmu.Lock()
	ch := s.idle
	s.qmu.Unlock()
	select {
	case <-ch:
		return nil
	case <-s.ctx.Done():
		return errors.New("raft 日志库已经关了")
	}
}

func (s *raftStore) writeLoop() {
	defer close(s.done)
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.wake:
		}
		for {
			s.qmu.Lock()
			if len(s.q) == 0 {
				if s.writing {
					s.writing = false
					close(s.idle)
				}
				s.qmu.Unlock()
				break
			}
			logs := s.q
			s.q = nil
			s.writing = true
			s.qmu.Unlock()
			s.store(logs)
		}
	}
}

// store 把一批日志写进一个事务。落了盘才算成功，才把「落到哪了」往前推。
// 事务不跟着 s.ctx 走：关库的时候正在写的这一批要写完，不能写到一半被撤掉。
func (s *raftStore) store(logs []*raft.Log) {
	t0 := time.Now()
	bg := context.Background()
	tx, err := s.db.BeginTx(bg, nil)
	if err == nil {
		for _, l := range logs {
			if _, err = tx.ExecContext(bg, `INSERT OR REPLACE INTO logs (idx, term, type, data, appended_at, extensions) VALUES (?, ?, ?, ?, ?, ?)`,
				l.Index, l.Term, int(l.Type), l.Data, fmtTime(l.AppendedAt), l.Extensions); err != nil {
				break
			}
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	if err != nil {
		// 这批日志没写进去。记下错误，等落盘的地方（应用日志、同步写的调用方）都会拿到它。
		s.dmu.Lock()
		if s.failErr == nil {
			s.failErr = fmt.Errorf("Raft 日志落盘失败: %w", err)
		}
		close(s.durableCh)
		s.durableCh = make(chan struct{})
		s.dmu.Unlock()
		if s.onFail != nil {
			s.onFail(s.failErr)
		}
		return
	}
	last := logs[len(logs)-1].Index
	s.dmu.Lock()
	if last > s.durable {
		s.durable = last
		close(s.durableCh)
		s.durableCh = make(chan struct{})
	}
	s.dmu.Unlock()
	s.persistDone()
	d := time.Since(t0)
	if d > slowOp && s.slow != nil {
		s.slow(len(logs), d)
	}
}

// waitDurable 等到序号不超过 index 的日志都落了盘。已经是了就马上返回。
func (s *raftStore) waitDurable(index uint64) error {
	for {
		s.dmu.Lock()
		cur, ch, ferr := s.durable, s.durableCh, s.failErr
		s.dmu.Unlock()
		if cur >= index {
			return nil
		}
		if ferr != nil {
			return ferr
		}
		select {
		case <-ch:
		case <-s.ctx.Done():
			return errors.New("raft 日志库已经关了")
		}
	}
}

func (s *raftStore) DeleteRange(min, max uint64) error {
	if err := s.drain(); err != nil {
		return err
	}
	_, err := s.db.ExecContext(s.ctx, `DELETE FROM logs WHERE idx >= ? AND idx <= ?`, min, max)
	return err
}

func (s *raftStore) Set(key, b []byte) error {
	_, err := s.db.ExecContext(s.ctx, `INSERT INTO stable (k, v) VALUES (?, ?) ON CONFLICT(k) DO UPDATE SET v = excluded.v`, key, b)
	return err
}

// Get 取不到时必须返回文本恰好是 not found 的错误——Raft 用它判断「任期还没写过」。
func (s *raftStore) Get(key []byte) ([]byte, error) {
	var v []byte
	err := s.db.QueryRowContext(s.ctx, `SELECT v FROM stable WHERE k = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("not found")
	}
	return v, err
}

func (s *raftStore) SetUint64(key []byte, val uint64) error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], val)
	return s.Set(key, b[:])
}

func (s *raftStore) GetUint64(key []byte) (uint64, error) {
	b, err := s.Get(key)
	if err != nil {
		return 0, err
	}
	if len(b) != 8 {
		return 0, errors.New("raft stable store: value is not 8 bytes")
	}
	return binary.BigEndian.Uint64(b), nil
}

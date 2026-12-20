package shard

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/raft"
	_ "modernc.org/sqlite" // 注册 SQLite 驱动：Raft 日志库就是一个 SQLite 文件
)

// Raft 的日志和任期放进一个 SQLite 库：所有分区共用一个库文件，靠「分区编号」一列分开。
// 一批日志一个事务、一次落盘，比逐条写文件快，崩溃恢复也不用自己处理半截文件。
//
// 日志一律先进队列，由后台一个协程写（写一批 = 一个事务 + 一次落盘）。主节点上各个分区的日志排在同一条
// 队列里，一次落盘能带上几个分区的日志。区别只在调用方等不等：
//
//	从节点等。Raft 在处理主节点发来的消息时调 StoreLogs，它返回之后才回「收到」，
//	  所以从节点回「收到」时日志一定已经落盘。
//	主节点不等。主节点的日志是在 Raft 自己的主循环里存的，等落盘会卡住整个循环。
//	  不等并不会少等落盘：应用日志之前会先等这一条落盘（见 Group.applyLog），而应用日志不在那个主循环里。
const logSchema = `
CREATE TABLE IF NOT EXISTS logs (
  shard       INTEGER NOT NULL,
  idx         INTEGER NOT NULL,
  term        INTEGER NOT NULL,
  type        INTEGER NOT NULL,
  data        BLOB,
  appended_at TEXT NOT NULL DEFAULT '',
  extensions  BLOB,
  PRIMARY KEY (shard, idx)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS stable (
  shard INTEGER NOT NULL,
  k     BLOB NOT NULL,
  v     BLOB NOT NULL,
  PRIMARY KEY (shard, k)
) WITHOUT ROWID;
`

type logStore struct {
	db     *sql.DB
	path   string // 库文件的位置，后台检查点照着它另开一条连接
	ctx    context.Context
	cancel context.CancelFunc

	// 后台检查点和它那条连接，只有调过 startCheckpoints 才有。
	ck   *checkpointer
	ckDB *sql.DB

	// isLeader 判断某个分区现在是不是由本机当领头节点（领头节点的日志不等落盘）。
	isLeader func(id uint64) bool
	// onFail 在日志落盘出错时调用：一个库坏了，所有分区都不可信，停掉整个节点。
	onFail func(error)

	qmu   sync.Mutex
	q     []shardLogs              // 排着还没写的
	count map[uint64]int           // 每个分区「排着 + 正在写」的日志条数
	idle  map[uint64]chan struct{} // 某个分区还有日志没落完时，这里有一个开着的通道；写完了关掉
	wake  chan struct{}            // 有活干了往里放一个信号（容量 1）
	done  chan struct{}            // 后台协程退出了

	// durable 是每个分区已经落盘的最大序号；它变了就关掉那个分区的 durableCh 再换一个新的。
	// 落盘出了错记在 failErr 里，等的人都会拿到它。
	dmu       sync.Mutex
	durable   map[uint64]uint64
	durableCh map[uint64]chan struct{}
	failErr   error

	// noops 记每个分区里那些不交给状态机的空日志的序号（主节点一上台补的那条）。读对齐要认得它们：
	// 对齐等的位置落在空日志上时，下面的命令都应用过了就算到了（见 Group.caughtUp）。
	nmu   sync.Mutex
	noops map[uint64][]uint64

	// 下面三项记录「日志落盘」这件事：每写完一批 persistSeq 加一、persistCh 关掉再换一个新的。
	// 主节点排下一批命令之前要等它（见 Group.commitQueue）：上一批还在落盘时到的命令并进下一批。
	persistMu  sync.Mutex
	persistSeq atomic.Uint64
	persistCh  chan struct{}

	// slow 一直有值：一批日志落盘超过 slowOp 才会被叫到。
	slow func(n int, d time.Duration)
}

// shardLogs 是排在一起的一批日志，它们属于同一个分区。
type shardLogs struct {
	id   uint64
	logs []*raft.Log
}

func openLogStore(path string) (*logStore, error) {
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
	if _, err := db.Exec(logSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("raft log store: %w", err)
	}
	s := &logStore{
		db:        db,
		path:      filepath.ToSlash(path),
		count:     make(map[uint64]int),
		idle:      make(map[uint64]chan struct{}),
		wake:      make(chan struct{}, 1),
		done:      make(chan struct{}),
		durable:   make(map[uint64]uint64),
		durableCh: make(map[uint64]chan struct{}),
		persistCh: make(chan struct{}),
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	go s.writeLoop()
	return s, nil
}

// afterPersist 给出一个通道：它关闭表示「第 seq 轮之后又有一次日志落盘完成」。已经有过就返回 nil，不用等。
func (s *logStore) afterPersist(seq uint64) <-chan struct{} {
	s.persistMu.Lock()
	defer s.persistMu.Unlock()
	if s.persistSeq.Load() > seq {
		return nil
	}
	return s.persistCh
}

func (s *logStore) persistDone() {
	s.persistSeq.Add(1)
	s.persistMu.Lock()
	close(s.persistCh)
	s.persistCh = make(chan struct{})
	s.persistMu.Unlock()
}

// startCheckpoints 起后台检查点。日志库只有一条连接，写日志的协程一直要用它，所以检查点另开一条连接。
func (s *logStore) startCheckpoints(log *slog.Logger) error {
	if s.ck != nil {
		return nil
	}
	db, err := openCheckpointConn(s.path)
	if err != nil {
		return err
	}
	s.ckDB = db
	s.ck = startCheckpointer(db, walCheckpointEvery, log)
	return nil
}

func (s *logStore) Close() error {
	// 关之前让排队的日志写完。正常停机时各分区的 Raft 已经停了，队列本来就是空的；盘卡住了最多等 5 秒。
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	s.qmu.Lock()
	waiting := make([]chan struct{}, 0, len(s.idle))
	for _, ch := range s.idle {
		waiting = append(waiting, ch)
	}
	s.qmu.Unlock()
	for _, ch := range waiting {
		select {
		case <-ch:
		case <-timer.C:
			break
		}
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

// ---- 每个分区看到的那一份 ----

// shardLogStore 是一个分区的 Raft 日志库和稳定存储，背后是共用的 logStore。
type shardLogStore struct {
	s  *logStore
	id uint64
}

// drop 删掉一个分区的全部日志和稳定存储。这个分区在本机已经不再是副本时调用。
func (s *logStore) drop(id uint64) error {
	if err := s.drain(s.ctx, id); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(s.ctx, `DELETE FROM logs WHERE shard = ?`, id); err != nil {
		return err
	}
	_, err := s.db.ExecContext(s.ctx, `DELETE FROM stable WHERE shard = ?`, id)
	s.dmu.Lock()
	delete(s.durable, id)
	delete(s.durableCh, id)
	s.dmu.Unlock()
	return err
}

// noopsKept 是每个分区记住多少条空日志的序号。主节点每换一次才多一条，这个数用不完。
const noopsKept = 32

// noteNoop 记下某个分区的一条空日志。写日志（主节点自己写的、从节点跟着写的）和读日志（重启后的重放）
// 两条路都经过这里，所以一条空日志能当对齐目标的时候，这里一定已经记下它了。
func (s *logStore) noteNoop(id, index uint64) {
	s.nmu.Lock()
	defer s.nmu.Unlock()
	if s.noops == nil {
		s.noops = map[uint64][]uint64{}
	}
	l := append(s.noops[id], index)
	if len(l) > noopsKept {
		l = l[len(l)-noopsKept:]
	}
	s.noops[id] = l
}

// isNoop 说某个序号是不是一条不交给状态机的空日志。
func (s *logStore) isNoop(id, index uint64) bool {
	s.nmu.Lock()
	defer s.nmu.Unlock()
	return slices.Contains(s.noops[id], index)
}

// drain 等某个分区排在前面（包括刚排进去）的日志都写完。
func (s *logStore) drain(ctx context.Context, id uint64) error {
	s.qmu.Lock()
	ch := s.idle[id]
	s.qmu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return errors.New("Raft 日志库已经关了")
	}
}

func (v shardLogStore) FirstIndex() (uint64, error) { return v.edge("MIN") }

func (v shardLogStore) LastIndex() (uint64, error) { return v.edge("MAX") }

// edge 取这个分区第一条或最后一条日志的序号。读之前先等排队的日志写完，不然会把还没写的漏掉。
func (v shardLogStore) edge(fn string) (uint64, error) {
	if err := v.s.drain(v.s.ctx, v.id); err != nil {
		return 0, err
	}
	var n sql.NullInt64
	if err := v.s.db.QueryRowContext(v.s.ctx, `SELECT `+fn+`(idx) FROM logs WHERE shard = ?`, v.id).Scan(&n); err != nil || !n.Valid {
		return 0, err
	}
	return uint64(n.Int64), nil
}

func (v shardLogStore) GetLog(index uint64, log *raft.Log) error {
	if err := v.s.drain(v.s.ctx, v.id); err != nil {
		return err
	}
	var typ int
	var appended string
	err := v.s.db.QueryRowContext(v.s.ctx, `SELECT term, type, data, appended_at, extensions FROM logs WHERE shard = ? AND idx = ?`, v.id, index).
		Scan(&log.Term, &typ, &log.Data, &appended, &log.Extensions)
	if errors.Is(err, sql.ErrNoRows) {
		return raft.ErrLogNotFound
	}
	if err != nil {
		return err
	}
	log.Index = index
	log.Type = raft.LogType(typ)
	if log.Type == raft.LogNoop {
		v.s.noteNoop(v.id, index) // 重启之后库重放日志走的是这条路
	}
	log.AppendedAt = parseTime(appended)
	return nil
}

func (v shardLogStore) StoreLog(log *raft.Log) error { return v.StoreLogs([]*raft.Log{log}) }

// StoreLogs 把一批日志写下去。领头节点排进队列就返回，其余角色等它落了盘才返回（原因见 logStore）。
func (v shardLogStore) StoreLogs(logs []*raft.Log) error {
	if len(logs) == 0 {
		return nil
	}
	for _, l := range logs {
		if l.Type == raft.LogNoop {
			v.s.noteNoop(v.id, l.Index)
		}
	}
	v.s.enqueue(v.id, logs)
	if v.s.isLeader != nil && v.s.isLeader(v.id) {
		return nil
	}
	if err := v.s.drain(v.s.ctx, v.id); err != nil {
		return err
	}
	v.s.dmu.Lock()
	err := v.s.failErr
	v.s.dmu.Unlock()
	return err
}

func (v shardLogStore) DeleteRange(min, max uint64) error {
	if err := v.s.drain(v.s.ctx, v.id); err != nil {
		return err
	}
	_, err := v.s.db.ExecContext(v.s.ctx, `DELETE FROM logs WHERE shard = ? AND idx >= ? AND idx <= ?`, v.id, min, max)
	return err
}

func (v shardLogStore) Set(key, b []byte) error {
	_, err := v.s.db.ExecContext(v.s.ctx, `INSERT INTO stable (shard, k, v) VALUES (?, ?, ?) ON CONFLICT(shard, k) DO UPDATE SET v = excluded.v`, v.id, key, b)
	return err
}

// Get 取不到时必须返回文本恰好是 not found 的错误——Raft 用它判断「任期还没写过」。
func (v shardLogStore) Get(key []byte) ([]byte, error) {
	var val []byte
	err := v.s.db.QueryRowContext(v.s.ctx, `SELECT v FROM stable WHERE shard = ? AND k = ?`, v.id, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("not found")
	}
	return val, err
}

func (v shardLogStore) SetUint64(key []byte, val uint64) error {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], val)
	return v.Set(key, b[:])
}

func (v shardLogStore) GetUint64(key []byte) (uint64, error) {
	b, err := v.Get(key)
	if err != nil {
		return 0, err
	}
	if len(b) != 8 {
		return 0, errors.New("raft stable store: value is not 8 bytes")
	}
	return binary.BigEndian.Uint64(b), nil
}

// ---- 队列 ----

// enqueue 把一批日志排到队尾。
func (s *logStore) enqueue(id uint64, logs []*raft.Log) {
	s.qmu.Lock()
	if s.count[id] == 0 {
		s.idle[id] = make(chan struct{})
	}
	s.count[id] += len(logs)
	s.q = append(s.q, shardLogs{id, logs})
	s.qmu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *logStore) writeLoop() {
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
				s.qmu.Unlock()
				break
			}
			batch := s.q
			s.q = nil
			s.qmu.Unlock()
			s.store(batch)
		}
	}
}

// store 把一批日志写进一个事务。落了盘才算成功，才把这批里每个分区「落到哪了」往前推。
// 事务不跟着 s.ctx 走：关库的时候正在写的这一批要写完，不能写到一半被撤掉。
func (s *logStore) store(batch []shardLogs) {
	t0 := time.Now()
	bg := context.Background()
	tx, err := s.db.BeginTx(bg, nil)
	if err == nil {
		for _, seg := range batch {
			for _, l := range seg.logs {
				if _, err = tx.ExecContext(bg, `INSERT OR REPLACE INTO logs (shard, idx, term, type, data, appended_at, extensions) VALUES (?, ?, ?, ?, ?, ?, ?)`,
					seg.id, l.Index, l.Term, int(l.Type), l.Data, fmtTime(l.AppendedAt), l.Extensions); err != nil {
					break
				}
			}
			if err != nil {
				break
			}
		}
		if err == nil {
			err = tx.Commit()
		} else {
			_ = tx.Rollback()
		}
	}
	s.qmu.Lock()
	for _, seg := range batch {
		s.count[seg.id] -= len(seg.logs)
		if s.count[seg.id] <= 0 {
			delete(s.count, seg.id)
			if ch, ok := s.idle[seg.id]; ok {
				delete(s.idle, seg.id)
				close(ch)
			}
		}
	}
	s.qmu.Unlock()
	if err != nil {
		// 这批日志没写进去。记下错误，等落盘的地方（应用日志、同步写的调用方）都会拿到它。
		s.dmu.Lock()
		if s.failErr == nil {
			s.failErr = fmt.Errorf("Raft 日志落盘失败: %w", err)
		}
		for _, seg := range batch {
			if ch, ok := s.durableCh[seg.id]; ok {
				close(ch)
				delete(s.durableCh, seg.id)
			}
		}
		s.dmu.Unlock()
		if s.onFail != nil {
			s.onFail(s.failErr)
		}
		return
	}
	s.dmu.Lock()
	for _, seg := range batch {
		last := seg.logs[len(seg.logs)-1].Index
		if last > s.durable[seg.id] {
			s.durable[seg.id] = last
			if ch, ok := s.durableCh[seg.id]; ok {
				close(ch)
				delete(s.durableCh, seg.id)
			}
		}
	}
	s.dmu.Unlock()
	s.persistDone()
	if d := time.Since(t0); d > slowOp && s.slow != nil {
		n := 0
		for _, seg := range batch {
			n += len(seg.logs)
		}
		s.slow(n, d)
	}
}

// waitDurable 等某个分区序号不超过 index 的日志都落了盘。已经是了就马上返回。
func (s *logStore) waitDurable(ctx context.Context, id, index uint64) error {
	for {
		s.dmu.Lock()
		cur, ferr := s.durable[id], s.failErr
		if cur >= index || ferr != nil {
			s.dmu.Unlock()
			if ferr != nil {
				return ferr
			}
			return nil
		}
		ch, ok := s.durableCh[id]
		if !ok {
			ch = make(chan struct{})
			s.durableCh[id] = ch
		}
		s.dmu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return errors.New("Raft 日志库已经关了")
		}
	}
}

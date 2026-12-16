package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"strconv"
	"time"

	// 纯 Go 的 SQLite 驱动，编进二进制，部署方不用装任何东西。
	"modernc.org/sqlite"
)

// ErrSettingNotFound 表示设置项还不存在。
var ErrSettingNotFound = errors.New("setting not found")

// dbtx 是 *sql.DB 和 *sql.Tx 共有的那部分。状态机里的 SQL 一律通过 m.q 执行：
// 应用日志时它指向事务，平时指向连接池。这样同一个方法既能单独跑，也能并进一条日志的事务里。
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// sqliteMeta 是 Meta 的 SQLite 实现（也就是状态机）。
type sqliteMeta struct {
	// path 是库文件的位置，后台检查点要按它另开一条连接。
	path string
	db   *sql.DB
	q    dbtx
	ro   bool // 只读连接：只用来查询，写进去会得到 SQLITE_READONLY

	// 下面三项只在应用一条日志期间有值
	tx    *sql.Tx
	at    time.Time
	freed []FreedChunk

	// 后台检查点，只有调过 startCheckpoints 的可写实例才有。ckDB 是它专用的那一条连接。
	ck   *checkpointer
	ckDB *sql.DB
}

// openMeta 打开元数据库。readonly 为 true 时用只读方式打开（query_only：能正常读 WAL，
// 但任何写入都会报错），建表只对可写连接做。
func openMeta(path string, readonly bool) (*sqliteMeta, error) {
	dsn := path + "?_txlock=immediate&_pragma=busy_timeout(10000)"
	if readonly {
		dsn += "&_pragma=query_only(true)"
	} else {
		// synchronous(NORMAL)：提交时不刷盘（WAL 模式下只有检查点时才刷）。进程崩溃不丢数据，断电可能丢掉
		// 最后几条提交——但这里的数据都是从 Raft 日志回放出来的，日志库（raft.db）是 synchronous(FULL)，
		// 重启后从本库记的「应用到了哪」接着重放就补回来了（见 raft_group.go 的 applyCommand）。
		// 这样每次提交少一次 fsync：压测时它是写路径上最贵的一笔。
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
		// 自动检查点关掉，改由后台定时做（见 startCheckpoints）。
		dsn += "&_pragma=wal_autocheckpoint(0)"
		// temp_store(MEMORY)：SQLite 的临时对象（语句日志、排序用的中间结果）一律放内存，不落临时文件。
		// 应用合并日志时事务里带着保存点，SQLite 会给里面的语句开「语句日志」；攒过 64 KiB 就要落成临时文件，
		// 临时目录找不到就报 disk I/O error (6410)，整个事务被回滚。运行镜像里没有 shell 也没有 /tmp，
		// 状态机也不该依赖机器上的临时目录——各节点必须算出一样的结果。
		dsn += "&_pragma=temp_store(MEMORY)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	m := &sqliteMeta{path: path, db: db, q: db, ro: readonly}
	if !readonly {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
		if err := m.migrate(); err != nil {
			db.Close()
			return nil, err
		}
		_ = os.Chmod(path, 0o600) // 库里存着密钥明文，文件只给运行账号读；Windows 上忽略结果
	} else {
		// 只读连接池：空闲数要和上限一样。database/sql 默认只留 2 个空闲连接，读请求一多，
		// 排在后头的用完就被关掉、下个请求再重开——每开一个连接都要重新打开文件、读一遍表结构，
		// 压测时这是主节点上最贵的一笔开销。连接一直留着就没有这笔钱。
		db.SetMaxOpenConns(16)
		db.SetMaxIdleConns(16)
		db.SetConnMaxLifetime(0)
		db.SetConnMaxIdleTime(0)
	}
	return m, nil
}

// Close 先停掉后台检查点（等它这一次做完），关掉它专用的连接，再关连接池。
func (m *sqliteMeta) Close() error {
	if m.ck != nil {
		c := m.ck
		m.ck = nil
		c.Close()
	}
	if m.ckDB != nil {
		db := m.ckDB
		m.ckDB = nil
		_ = db.Close()
	}
	return m.db.Close()
}

// openCheckpointConn 打开后台检查点专用的连接。不跟写入、读取的连接池共用，原因有两个：
//   - 等锁的上限要短（下面 busyWait）：重头开始用 WAL 要等正在用 WAL 的读事务结束，等不到就下次再试，
//     不能占着写锁等上十秒；
//   - 连接池里的一条连接被检查点占着的时候，那边正好有读写要用，就得再开一条新的。
//
// synchronous(NORMAL)：WAL 在检查点前、主库文件在检查点后各刷一次盘，足够了。
func openCheckpointConn(path string) (*sql.DB, error) {
	dsn := path + "?_pragma=busy_timeout(" + strconv.Itoa(int(busyWait.Milliseconds())) + ")" +
		"&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=wal_autocheckpoint(0)&_pragma=temp_store(MEMORY)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	return db, nil
}

// openMetaForCopy 打开一条只用来做 VACUUM INTO（整库复制，拍快照用）的连接。它不带 query_only：
// 那条设置会把这个命令也拦下来——它读的是原库、写的是新文件，但库把它算成写操作。
// 这条连接上除了 VACUUM INTO 不跑别的语句，也不做建表。
func openMetaForCopy(path string) (*sqliteMeta, error) {
	db, err := sql.Open("sqlite", path+"?_txlock=immediate&_pragma=busy_timeout(10000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return &sqliteMeta{db: db, q: db}, nil
}

// checkpointer 在后台定期做 WAL 检查点（把 WAL 里写过的页回填进主库文件，再刷盘），用的连接由调用方给。
//
// 检查点不放在提交里做（wal_autocheckpoint=0）：放在提交里，就是某一笔写入替所有人等——回填要写盘、刷盘，
// 一次几十毫秒，碰上磁盘忙就是几百毫秒到几秒；而且各节点应用的是同一串命令，会同时撞上同一个门槛，
// 几份回填一起压到盘上。挪到后台以后提交只管往 WAL 里追加。第一次等一个随机相位，各节点就不会挤在同一刻；
// 之后每次只回填一小段，WAL 文件也短，重启后恢复得快。
//
// 用被动的（PASSIVE）：能回填多少回填多少，不等读事务结束，也不挡新的写入。回填不完的下一次接着做。
//
// 光回填还不够：WAL 文件要「重头开始用」才会变短，而 SQLite 只在 WAL 全部回填完、并且此刻没有读事务在用
// WAL 的时候，才让下一个写事务从头写。一直有读请求的时候这个条件几乎碰不上，WAL 就一直长——压测时主节点
// 半分钟长到四十多 MiB。所以 WAL 长到 walRestartFrames 帧时，再做一次 RESTART：它拿一下写锁（新攒的几帧
// 先回填完）、等已经在用 WAL 的读事务结束（最多等 busyWait，等不到就下次再试），然后把 WAL 从头开始用。
// 代价是写入被挡几毫秒；碰上有人正在整库复制（读得久），最多被挡 busyWait。
type checkpointer struct {
	db *sql.DB
	// every 是两次检查点之间的间隔。
	every   time.Duration
	stop    chan struct{}
	done    chan struct{}
	lastErr error // 最近一次检查点的错误。只在没有别的协程碰它的那一个里读写
}

// walCheckpointEvery 是两次检查点之间的默认间隔，说明见 checkpointer。
var walCheckpointEvery = time.Second

// walRestartFrames 是 WAL 长到多少帧就让它从头开始用（一帧是一页，4 KiB；4000 帧约 16 MiB）。
// 重启后要重放的就是 WAL 里还没回填的部分，所以这个数也是恢复时间的上限。
var walRestartFrames = 4000

// busyWait 是检查点专用连接等锁的上限：重头开始用 WAL 要等读事务结束，等不到就放手，下次再试。
const busyWait = 200 * time.Millisecond

// slowCheckpoint 是一次检查点超过多久要记一笔告警的门槛（和其它慢日志同一个数）。
const slowCheckpoint = 200 * time.Millisecond

func startCheckpointer(db *sql.DB, every time.Duration, log *slog.Logger) *checkpointer {
	if every <= 0 {
		every = walCheckpointEvery
	}
	c := &checkpointer{db: db, every: every, stop: make(chan struct{}), done: make(chan struct{})}
	go c.loop(log)
	return c
}

// Close 停掉它，等正在做的那一次做完。只调一次。
func (c *checkpointer) Close() {
	close(c.stop)
	<-c.done
}

func (c *checkpointer) loop(log *slog.Logger) {
	defer close(c.done)
	t := time.NewTimer(c.every/2 + time.Duration(rand.Int64N(int64(c.every))))
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
		c.run(log)
		t.Reset(c.every)
	}
}

func (c *checkpointer) run(log *slog.Logger) {
	start := time.Now()
	busy, frames, done := c.checkpoint("PASSIVE")
	if frames < 0 {
		log.Warn("WAL 检查点失败", "err", c.lastErr)
		return
	}
	log.Debug("WAL 检查点", "ms", time.Since(start).Milliseconds(), "帧", frames, "已回填", done)
	if d := time.Since(start); d >= slowCheckpoint {
		log.Debug("WAL 检查点很慢", "ms", d.Milliseconds(), "帧", frames, "已回填", done, "MiB", float64(done)*4096/(1<<20))
	}
	// 长到门槛了：全部回填完也没有别的检查点在做，就让它从头开始用。等不到读事务结束（busy）就下次再试。
	if busy == 0 && frames >= walRestartFrames {
		start = time.Now()
		busy, frames, done = c.checkpoint("RESTART")
		if frames < 0 {
			log.Warn("WAL 重头开始用失败", "err", c.lastErr)
			return
		}
		d := time.Since(start)
		if busy != 0 {
			log.Debug("WAL 想重头开始用，有读事务没结束，下次再试", "ms", d.Milliseconds(), "帧", frames, "已回填", done)
			return
		}
		log.Debug("WAL 重头开始用", "ms", d.Milliseconds(), "帧", frames, "已回填", done)
		if d >= slowCheckpoint {
			log.Debug("WAL 重头开始用很慢", "ms", d.Milliseconds(), "帧", frames, "已回填", done)
		}
	}
}

// checkpoint 执行一次检查点，返回三个数：有没有没做完（1 有：别的检查点正在做，或者等读事务结束没等到）、
// WAL 里的帧数、这次回填了的帧数。出错时返回 (-1, -1, -1)，错误记在 c.lastErr 里。
func (c *checkpointer) checkpoint(mode string) (busy, frames, done int) {
	var err error
	if err = c.db.QueryRowContext(context.Background(), `PRAGMA wal_checkpoint(`+mode+`)`).Scan(&busy, &frames, &done); err != nil {
		c.lastErr = err
		return -1, -1, -1
	}
	return busy, frames, done
}

// startCheckpoints 给这个可写实例起后台检查点，用的是它专用的那条连接（见 openCheckpointConn）。
// 专用连接开不出来（几乎不会）就退回去用连接池，功能照常，只是等锁的上限变长。
func (m *sqliteMeta) startCheckpoints(log *slog.Logger) {
	if m.ck != nil {
		return
	}
	db, err := openCheckpointConn(m.path)
	if err != nil {
		log.Warn("检查点专用连接打不开，改用连接池", "err", err)
		db = m.db
	} else {
		m.ckDB = db
	}
	m.ck = startCheckpointer(db, walCheckpointEvery, log)
}

// now 是状态机眼里的「现在」。应用日志时是这条日志的提议时间，这样每个节点算出来的结果一模一样；
// 不在应用日志时（比如本机测试直接调）才用系统时间。
func (m *sqliteMeta) now() time.Time {
	if !m.at.IsZero() {
		return m.at
	}
	return time.Now().UTC().Truncate(time.Millisecond)
}

// write 在一个立即加锁的写事务里执行 fn。正在应用日志时直接用那条日志的事务，不再嵌套。
func (m *sqliteMeta) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
	if m.tx != nil {
		return fn(m.tx)
	}
	m.freed = nil
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// isReadonlyError 判断是不是「往只读连接里写」的错：说明这个操作其实是个写操作。
func isReadonlyError(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == 8
}

// isConstraintError 判断是不是违反约束（重名、非空、找不到外键）——这类错误是业务上的「不行」，原样告诉调用方。
func isConstraintError(err error) bool {
	var e *sqlite.Error
	return errors.As(err, &e) && e.Code()&0xff == 19
}

const (
	// 时间列用固定宽度的 UTC 文本：小数秒恒为 9 位，保证「按文本排序 / 比较」与按时间先后一致。
	timeLayout = "2006-01-02T15:04:05.000000000Z07:00"
	objectCols = `bucket, key, id, size, etag, content_type, meta, last_modified`
)

func fmtTime(t time.Time) string { return t.UTC().Format(timeLayout) }

func parseTime(s string) time.Time {
	t, err := time.Parse(timeLayout, s)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func fmtOpt(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return fmtTime(*t)
}

func parseOpt(s string) *time.Time {
	if s == "" {
		return nil
	}
	t := parseTime(s)
	return &t
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func encodeMeta(meta map[string]string) (string, error) {
	if len(meta) == 0 {
		return "{}", nil
	}
	b, err := json.Marshal(meta)
	return string(b), err
}

func decodeMeta(s string) map[string]string {
	m := map[string]string{}
	if s != "" && s != "{}" {
		_ = json.Unmarshal([]byte(s), &m)
	}
	return m
}

func encodeGrants(g []Grant) (string, error) {
	if len(g) == 0 {
		return "[]", nil
	}
	b, err := json.Marshal(g)
	return string(b), err
}

func decodeGrants(s string) []Grant {
	var g []Grant
	_ = json.Unmarshal([]byte(s), &g)
	return g
}

// encodeList 把字符串列表存成 JSON 数组；解码回来是 asRows 保证的非 nil 列表。
func encodeList(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	b, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(b)
}

func decodeList(s string) []string {
	var out []string
	_ = json.Unmarshal([]byte(s), &out)
	return asRows(out)
}

func asRows[T any](rows []T) []T {
	if rows == nil {
		return []T{}
	}
	return rows
}

func scanObject(row interface{ Scan(...any) error }) (Object, error) {
	var o Object
	var meta, lm string
	err := row.Scan(&o.Bucket, &o.Key, &o.ID, &o.Size, &o.ETag, &o.ContentType, &meta, &lm)
	if err != nil {
		return o, err
	}
	o.LastModified = parseTime(lm)
	o.Meta = decodeMeta(meta)
	return o, nil
}

func scanUpload(row interface{ Scan(...any) error }) (Upload, error) {
	var u Upload
	var meta, at string
	err := row.Scan(&u.ID, &u.Bucket, &u.Key, &u.ContentType, &meta, &at)
	if err != nil {
		return u, err
	}
	u.Meta = decodeMeta(meta)
	u.Initiated = parseTime(at)
	return u, nil
}

func scanPart(row interface{ Scan(...any) error }) (Part, error) {
	var p Part
	var lm string
	err := row.Scan(&p.PartNumber, &p.Size, &p.ETag, &lm)
	if err != nil {
		return p, err
	}
	p.LastModified = parseTime(lm)
	return p, nil
}

const (
	keyCols   = `access_key, secret_key, name, grants, enabled, expires_at, owner_id, created_by, created_at, last_used_at`
	adminCols = `id, user_name, password_hash, role, grants, status, must_change_pwd, token_version, created_at, last_login_at`
)

func scanKey(row interface{ Scan(...any) error }) (AccessKey, error) {
	var k AccessKey
	var grants, exp, created, last string
	var enabled int
	err := row.Scan(&k.AccessKey, &k.SecretKey, &k.Name, &grants, &enabled, &exp, &k.OwnerID, &k.CreatedBy, &created, &last)
	if err != nil {
		return k, err
	}
	k.Grants = decodeGrants(grants)
	k.Enabled = enabled != 0
	k.ExpiresAt = parseOpt(exp)
	k.LastUsedAt = parseOpt(last)
	k.CreatedAt = parseTime(created)
	return k, nil
}

func scanAdmin(row interface{ Scan(...any) error }) (Admin, error) {
	var a Admin
	var grants, created, last string
	var must int
	err := row.Scan(&a.ID, &a.UserName, &a.PasswordHash, &a.Role, &grants, &a.Status, &must, &a.TokenVersion, &created, &last)
	if err != nil {
		return a, err
	}
	if a.Role == "" {
		a.Role = RoleSuperAdmin
	}
	a.Grants = decodeGrants(grants)
	a.MustChangePwd = must != 0
	a.CreatedAt = parseTime(created)
	a.LastLoginAt = parseOpt(last)
	return a, nil
}

func scanSession(row interface{ Scan(...any) error }) (Session, error) {
	var s Session
	var created, exp string
	err := row.Scan(&s.ID, &s.AdminID, &s.TokenHash, &s.IP, &s.UserAgent, &created, &exp)
	if err != nil {
		return s, err
	}
	s.CreatedAt, s.ExpiresAt = parseTime(created), parseTime(exp)
	return s, nil
}

func scanLoginLog(row interface{ Scan(...any) error }) (LoginLog, error) {
	var l LoginLog
	var at string
	err := row.Scan(&l.ID, &l.AdminID, &l.UserName, &l.IP, &l.Browser, &l.Platform, &l.Status, &l.ErrorMsg, &at)
	if err != nil {
		return l, err
	}
	l.CreatedAt = parseTime(at)
	return l, nil
}

func scanOpLog(row interface{ Scan(...any) error }) (OpLog, error) {
	var l OpLog
	var at string
	err := row.Scan(&l.ID, &l.AdminID, &l.UserName, &l.Action, &l.Target, &l.Detail, &l.IP, &at)
	if err != nil {
		return l, err
	}
	l.CreatedAt = parseTime(at)
	return l, nil
}

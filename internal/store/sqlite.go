package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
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
	db *sql.DB
	q  dbtx
	ro bool // 只读连接：只用来查询，写进去会得到 SQLITE_READONLY

	// 下面三项只在应用一条日志期间有值
	tx    *sql.Tx
	at    time.Time
	freed []FreedChunk
}

// openMeta 打开元数据库。readonly 为 true 时用只读方式打开（query_only：能正常读 WAL，
// 但任何写入都会报错），建表只对可写连接做。
func openMeta(path string, readonly bool) (*sqliteMeta, error) {
	dsn := path + "?_txlock=immediate&_pragma=busy_timeout(10000)"
	if readonly {
		dsn += "&_pragma=query_only(true)"
	} else {
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	m := &sqliteMeta{db: db, q: db, ro: readonly}
	if !readonly {
		db.SetMaxOpenConns(4)
		db.SetMaxIdleConns(4)
		if err := m.migrate(); err != nil {
			db.Close()
			return nil, err
		}
		_ = os.Chmod(path, 0o600) // 库里存着密钥明文，文件只给运行账号读；Windows 上忽略结果
	} else {
		db.SetMaxOpenConns(8)
	}
	return m, nil
}

func (m *sqliteMeta) Close() error { return m.db.Close() }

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

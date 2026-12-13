package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	// 纯 Go 的 SQLite 驱动，编进二进制，部署方不用装任何东西。
	_ "modernc.org/sqlite"
)

// ErrSettingNotFound 表示设置项还不存在。
var ErrSettingNotFound = errors.New("setting not found")

// sqliteMeta 是 Meta 的 SQLite 实现。
type sqliteMeta struct{ db *sql.DB }

func (e *Engine) openMeta() error {
	dsn := e.dbPath + "?_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(4)
	m := &sqliteMeta{db: db}
	if err := m.migrate(); err != nil {
		db.Close()
		return err
	}
	_ = os.Chmod(e.dbPath, 0o600) // 库里存着密钥明文，文件只给运行账号读；Windows 上忽略结果
	e.Meta = m
	return nil
}

func (m *sqliteMeta) Close() error { return m.db.Close() }

// migrations 按顺序执行，PRAGMA user_version 记录已经执行到第几条；只追加，不改旧条目。
var migrations = []string{`
CREATE TABLE buckets (
  name        TEXT PRIMARY KEY,
  public_read INTEGER NOT NULL DEFAULT 0,
  created_at  TEXT NOT NULL,
  updated_at  TEXT NOT NULL
);
CREATE TABLE objects (
  bucket        TEXT NOT NULL,
  key           TEXT NOT NULL,
  id            TEXT NOT NULL,
  size          INTEGER NOT NULL,
  etag          TEXT NOT NULL,
  content_type  TEXT NOT NULL DEFAULT '',
  meta          TEXT NOT NULL DEFAULT '{}',
  last_modified TEXT NOT NULL,
  PRIMARY KEY (bucket, key)
) WITHOUT ROWID;
CREATE TABLE uploads (
  id           TEXT PRIMARY KEY,
  bucket       TEXT NOT NULL,
  key          TEXT NOT NULL,
  content_type TEXT NOT NULL DEFAULT '',
  meta         TEXT NOT NULL DEFAULT '{}',
  initiated    TEXT NOT NULL
);
CREATE INDEX idx_uploads_bucket ON uploads(bucket, key);
CREATE TABLE parts (
  upload_id     TEXT NOT NULL,
  part_number   INTEGER NOT NULL,
  size          INTEGER NOT NULL,
  etag          TEXT NOT NULL,
  last_modified TEXT NOT NULL,
  PRIMARY KEY (upload_id, part_number)
) WITHOUT ROWID;
CREATE TABLE users (
  id              INTEGER PRIMARY KEY AUTOINCREMENT,
  user_name       TEXT NOT NULL UNIQUE,
  password_hash   TEXT NOT NULL,
  role            TEXT NOT NULL DEFAULT 'super_admin',
  grants          TEXT NOT NULL DEFAULT '[]',
  status          INTEGER NOT NULL DEFAULT 1,
  must_change_pwd INTEGER NOT NULL DEFAULT 0,
  token_version   INTEGER NOT NULL DEFAULT 1,
  created_at      TEXT NOT NULL,
  last_login_at   TEXT NOT NULL DEFAULT ''
);
CREATE TABLE sessions (
  id         TEXT PRIMARY KEY,
  admin_id   INTEGER NOT NULL,
  token_hash TEXT NOT NULL,
  ip         TEXT NOT NULL DEFAULT '',
  user_agent TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  expires_at TEXT NOT NULL
) WITHOUT ROWID;
CREATE INDEX idx_sessions_admin ON sessions(admin_id);
CREATE TABLE access_keys (
  access_key   TEXT PRIMARY KEY,
  secret_key   TEXT NOT NULL,
  name         TEXT NOT NULL,
  grants       TEXT NOT NULL DEFAULT '[]',
  enabled      INTEGER NOT NULL DEFAULT 1,
  expires_at   TEXT NOT NULL DEFAULT '',
  created_by   TEXT NOT NULL DEFAULT '',
  created_at   TEXT NOT NULL,
  last_used_at TEXT NOT NULL DEFAULT ''
) WITHOUT ROWID;
CREATE TABLE login_logs (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  admin_id   INTEGER NOT NULL DEFAULT 0,
  user_name  TEXT NOT NULL DEFAULT '',
  ip         TEXT NOT NULL DEFAULT '',
  browser    TEXT NOT NULL DEFAULT '',
  platform   TEXT NOT NULL DEFAULT '',
  status     INTEGER NOT NULL,
  error_msg  TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE INDEX idx_login_logs_admin ON login_logs(admin_id, id);
CREATE TABLE op_logs (
  id         INTEGER PRIMARY KEY AUTOINCREMENT,
  admin_id   INTEGER NOT NULL DEFAULT 0,
  user_name  TEXT NOT NULL DEFAULT '',
  action     TEXT NOT NULL,
  target     TEXT NOT NULL DEFAULT '',
  detail     TEXT NOT NULL DEFAULT '',
  ip         TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
CREATE TABLE settings (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) WITHOUT ROWID;
`, `
ALTER TABLE buckets ADD COLUMN quota_bytes INTEGER NOT NULL DEFAULT 0;
ALTER TABLE access_keys ADD COLUMN owner_id INTEGER NOT NULL DEFAULT 0;
CREATE TABLE user_groups (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  name        TEXT NOT NULL UNIQUE,
  description TEXT NOT NULL DEFAULT '',
  grants      TEXT NOT NULL DEFAULT '[]',
  created_at  TEXT NOT NULL
);
CREATE TABLE user_group_members (
  group_id INTEGER NOT NULL,
  user_id  INTEGER NOT NULL,
  PRIMARY KEY (group_id, user_id)
) WITHOUT ROWID;
CREATE INDEX idx_group_members_user ON user_group_members(user_id);
CREATE INDEX idx_op_logs_admin ON op_logs(admin_id, id);
`, `
CREATE TABLE traffic_stats (
  bucket_hour   TEXT PRIMARY KEY,
  ingress_bytes INTEGER NOT NULL DEFAULT 0,
  egress_bytes  INTEGER NOT NULL DEFAULT 0,
  requests      INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
`, `
ALTER TABLE user_groups ADD COLUMN restrictions TEXT NOT NULL DEFAULT '[]';
`}

func (m *sqliteMeta) migrate() error {
	ctx := context.Background()
	conn, err := m.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var version int
	if err := conn.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("读取数据库版本: %w", err)
	}
	for i := version; i < len(migrations); i++ {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("执行第 %d 条迁移: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// write 在一个立即加锁的写事务里执行 fn。
func (m *sqliteMeta) write(ctx context.Context, fn func(tx *sql.Tx) error) error {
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

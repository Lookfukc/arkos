package store

import (
	"context"
	"fmt"
)

// schemaVersion 记在 SQLite 的 user_version 里。
// 1–4 是旧版单机格式（对象整文件落盘），5 起是内容与数据块模型；旧格式的目录不迁移，拒绝启动。
const schemaVersion = 5

// ErrLegacyLayout 表示数据目录是旧版格式。用户已经决定不要旧数据（备份后删除重新启动），所以不提供导入。
var ErrLegacyLayout = fmt.Errorf("legacy data layout")

// schemaSQL 是全新的库要执行的全部建表语句。已经存在的库不会再跑它。
const schemaSQL = `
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
CREATE TABLE traffic_stats (
  bucket_hour   TEXT PRIMARY KEY,
  ingress_bytes INTEGER NOT NULL DEFAULT 0,
  egress_bytes  INTEGER NOT NULL DEFAULT 0,
  requests      INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
ALTER TABLE user_groups ADD COLUMN restrictions TEXT NOT NULL DEFAULT '[]';

-- v5：内容与数据块
ALTER TABLE parts ADD COLUMN content_id TEXT NOT NULL DEFAULT '';
CREATE TABLE contents (
  id   TEXT PRIMARY KEY,
  size INTEGER NOT NULL,
  refs INTEGER NOT NULL
);
-- 块不可变、按内容寻址：同一块数据可以出现在多个内容里（两份文件开头相同，或一个内容里有重复的块），
-- 所以块清单以「内容 + 序号」为主键；再按块编号建索引，删内容时用它查这一块还有没有别人在用
CREATE TABLE chunks (
  content TEXT NOT NULL,
  idx     INTEGER NOT NULL,
  id      TEXT NOT NULL,
  offset  INTEGER NOT NULL,
  size    INTEGER NOT NULL,
  PRIMARY KEY (content, idx)
) WITHOUT ROWID;
CREATE INDEX idx_chunks_id ON chunks(id);
CREATE TABLE chunk_nodes (
  chunk TEXT NOT NULL,
  node  TEXT NOT NULL,
  PRIMARY KEY (chunk, node)
) WITHOUT ROWID;
CREATE INDEX idx_chunk_nodes_node ON chunk_nodes(node, chunk);
CREATE TABLE nodes (
  id          TEXT PRIMARY KEY,
  addr        TEXT NOT NULL,
  hostname    TEXT NOT NULL DEFAULT '',
  version     TEXT NOT NULL DEFAULT '',
  started_at  TEXT NOT NULL,
  last_seen   TEXT NOT NULL,
  status      TEXT NOT NULL DEFAULT 'online',
  voter       INTEGER NOT NULL DEFAULT 0,
  disk_total  INTEGER NOT NULL DEFAULT 0,
  disk_free   INTEGER NOT NULL DEFAULT 0,
  chunk_bytes INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE raft_state (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`

// migrate 建表或核对版本。全新的库在一个事务里建完所有表并记下版本，中途断电不会留下半套表。
func (m *sqliteMeta) migrate() error {
	var v int
	if err := m.db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	switch {
	case v == schemaVersion:
		return nil
	case v < schemaVersion && v > 0:
		return fmt.Errorf("%w：数据目录是旧版单机格式（版本 %d，现在只认版本 %d）", ErrLegacyLayout, v, schemaVersion)
	case v > schemaVersion:
		return fmt.Errorf("数据目录是由更新的版本创建的（版本 %d，本程序只认到版本 %d）", v, schemaVersion)
	}
	ctx := context.Background()
	if _, err := m.db.ExecContext(ctx, `PRAGMA journal_mode = WAL`); err != nil {
		return err
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, schemaSQL); err != nil {
		tx.Rollback()
		return fmt.Errorf("建表失败: %w", err)
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

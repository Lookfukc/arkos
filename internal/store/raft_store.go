package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/hashicorp/raft"
)

// Raft 的日志和任期也放进 SQLite：一批日志一次事务、一次落盘，比逐条写文件快，
// 崩溃恢复也不用自己处理半截文件。Raft 只在自己的一个线程里调用它，所以整个库只用一个连接。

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
	db  *sql.DB
	ctx context.Context
}

func openRaftStore(path string) (*raftStore, error) {
	dsn := filepath.ToSlash(path) + "?_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"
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
	return &raftStore{db: db, ctx: context.Background()}, nil
}

func (s *raftStore) Close() error { return s.db.Close() }

func (s *raftStore) FirstIndex() (uint64, error) { return s.edge("MIN") }

func (s *raftStore) LastIndex() (uint64, error) { return s.edge("MAX") }

func (s *raftStore) edge(fn string) (uint64, error) {
	var v sql.NullInt64
	if err := s.db.QueryRowContext(s.ctx, `SELECT `+fn+`(idx) FROM logs`).Scan(&v); err != nil || !v.Valid {
		return 0, err
	}
	return uint64(v.Int64), nil
}

func (s *raftStore) GetLog(index uint64, log *raft.Log) error {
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

func (s *raftStore) StoreLogs(logs []*raft.Log) error {
	tx, err := s.db.BeginTx(s.ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, l := range logs {
		if _, err := tx.ExecContext(s.ctx, `INSERT OR REPLACE INTO logs (idx, term, type, data, appended_at, extensions) VALUES (?, ?, ?, ?, ?, ?)`,
			l.Index, l.Term, int(l.Type), l.Data, fmtTime(l.AppendedAt), l.Extensions); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *raftStore) DeleteRange(min, max uint64) error {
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

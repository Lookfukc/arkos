package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// isUniqueViolation 判断是否撞了唯一约束（重名）。
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// prefixRange 把前缀换成键的取值区间 [lo, hi)；hi 为空表示没有上界。
func prefixRange(prefix string) (lo, hi string) {
	return prefix, prefixEnd(prefix)
}

// prefixEnd 返回排在「所有以 prefix 开头的字符串」之后的最小字符串；不存在时返回空串。
func prefixEnd(prefix string) string {
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xFF {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}

// ---- 桶 ----

func (m *sqliteMeta) InsertBucket(ctx context.Context, b Bucket) error {
	if b.CreatedAt.IsZero() {
		b.CreatedAt = m.now()
	}
	created := fmtTime(b.CreatedAt)
	return m.write(ctx, func(tx *sql.Tx) error {
		var n int
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM buckets WHERE name = ?`, b.Name).Scan(&n)
		if err != nil {
			return err
		}
		if n > 0 {
			return ErrBucketAlreadyOwned
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO buckets (name, public_read, quota_bytes, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`,
			b.Name, boolInt(b.PublicRead), b.QuotaBytes, created, created)
		return err
	})
}

func (m *sqliteMeta) DeleteBucket(ctx context.Context, name string) error {
	res, err := m.q.ExecContext(ctx, `DELETE FROM buckets WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoSuchBucket
	}
	return nil
}

func (m *sqliteMeta) GetBucket(ctx context.Context, name string) (Bucket, error) {
	var b Bucket
	var pub int
	var at string
	err := m.q.QueryRowContext(ctx, `SELECT name, public_read, quota_bytes, created_at FROM buckets WHERE name = ?`, name).Scan(&b.Name, &pub, &b.QuotaBytes, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNoSuchBucket
	}
	if err != nil {
		return b, err
	}
	b.PublicRead = pub != 0
	b.CreatedAt = parseTime(at)
	return b, nil
}

func (m *sqliteMeta) ListBuckets(ctx context.Context) ([]Bucket, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT name, public_read, quota_bytes, created_at FROM buckets ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Bucket
	for rows.Next() {
		var b Bucket
		var pub int
		var at string
		if err := rows.Scan(&b.Name, &pub, &b.QuotaBytes, &at); err != nil {
			return nil, err
		}
		b.PublicRead = pub != 0
		b.CreatedAt = parseTime(at)
		out = append(out, b)
	}
	return asRows(out), rows.Err()
}

func (m *sqliteMeta) SetBucketPublic(ctx context.Context, name string, public bool) error {
	res, err := m.q.ExecContext(ctx, `UPDATE buckets SET public_read = ?, updated_at = ? WHERE name = ?`,
		boolInt(public), fmtTime(m.now()), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoSuchBucket
	}
	return nil
}

func (m *sqliteMeta) SetBucketQuota(ctx context.Context, name string, quotaBytes int64) error {
	res, err := m.q.ExecContext(ctx, `UPDATE buckets SET quota_bytes = ?, updated_at = ? WHERE name = ?`,
		quotaBytes, fmtTime(m.now()), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoSuchBucket
	}
	return nil
}

func (m *sqliteMeta) CountObjects(ctx context.Context, bucket, prefix string) (int64, error) {
	var n int64
	var err error
	if prefix == "" {
		err = m.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE bucket = ?`, bucket).Scan(&n)
		return n, err
	}
	lo, hi := prefixRange(prefix)
	err = m.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE bucket = ? AND key >= ? AND key < ?`, bucket, lo, hi).Scan(&n)
	return n, err
}

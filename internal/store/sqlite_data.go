package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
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
		b.CreatedAt = time.Now()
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
	res, err := m.db.ExecContext(ctx, `DELETE FROM buckets WHERE name = ?`, name)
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
	err := m.db.QueryRowContext(ctx, `SELECT name, public_read, quota_bytes, created_at FROM buckets WHERE name = ?`, name).Scan(&b.Name, &pub, &b.QuotaBytes, &at)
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
	rows, err := m.db.QueryContext(ctx, `SELECT name, public_read, quota_bytes, created_at FROM buckets ORDER BY name`)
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
	res, err := m.db.ExecContext(ctx, `UPDATE buckets SET public_read = ?, updated_at = ? WHERE name = ?`,
		boolInt(public), fmtTime(time.Now()), name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoSuchBucket
	}
	return nil
}

func (m *sqliteMeta) SetBucketQuota(ctx context.Context, name string, quotaBytes int64) error {
	res, err := m.db.ExecContext(ctx, `UPDATE buckets SET quota_bytes = ?, updated_at = ? WHERE name = ?`,
		quotaBytes, fmtTime(time.Now()), name)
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
		err = m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE bucket = ?`, bucket).Scan(&n)
		return n, err
	}
	lo, hi := prefixRange(prefix)
	err = m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE bucket = ? AND key >= ? AND key < ?`, bucket, lo, hi).Scan(&n)
	return n, err
}

// ---- 对象 ----

const upsertObjectSQL = `INSERT INTO objects (bucket, key, id, size, etag, content_type, meta, last_modified)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(bucket, key) DO UPDATE SET
  id = excluded.id, size = excluded.size, etag = excluded.etag, content_type = excluded.content_type,
  meta = excluded.meta, last_modified = excluded.last_modified`

// prevObjectInfo 取出同名旧对象的内容文件 id 与大小，没有则返回空串与 0。
func prevObjectInfo(ctx context.Context, tx *sql.Tx, bucket, key string) (string, int64, error) {
	var prev string
	var sz int64
	err := tx.QueryRowContext(ctx, `SELECT id, size FROM objects WHERE bucket = ? AND key = ?`, bucket, key).Scan(&prev, &sz)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	return prev, sz, err
}

// checkBucketQuota 在写入事务内检查桶容量配额（quota_bytes > 0 时生效）。
func checkBucketQuota(ctx context.Context, tx *sql.Tx, bucket string, oldSize, newSize int64) error {
	var quota int64
	if err := tx.QueryRowContext(ctx, `SELECT quota_bytes FROM buckets WHERE name = ?`, bucket).Scan(&quota); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNoSuchBucket
		}
		return err
	}
	if quota <= 0 {
		return nil
	}
	var used int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(SUM(size), 0) FROM objects WHERE bucket = ?`, bucket).Scan(&used); err != nil {
		return err
	}
	if used-oldSize+newSize > quota {
		return newQuotaError(used, quota, newSize-oldSize)
	}
	return nil
}

// PutObject 登记或覆盖对象元数据，返回被覆盖掉的旧内容文件 id（没有则为空）。
func (m *sqliteMeta) PutObject(ctx context.Context, o Object) (string, error) {
	meta, err := encodeMeta(o.Meta)
	if err != nil {
		return "", err
	}
	var prev string
	err = m.write(ctx, func(tx *sql.Tx) error {
		var oldSize int64
		var err error
		if prev, oldSize, err = prevObjectInfo(ctx, tx, o.Bucket, o.Key); err != nil {
			return err
		}
		if err := checkBucketQuota(ctx, tx, o.Bucket, oldSize, o.Size); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, upsertObjectSQL, o.Bucket, o.Key, o.ID, o.Size, o.ETag, o.ContentType, meta, fmtTime(o.LastModified))
		return err
	})
	return prev, err
}

func (m *sqliteMeta) GetObject(ctx context.Context, bucket, key string) (Object, error) {
	row := m.db.QueryRowContext(ctx, `SELECT `+objectCols+` FROM objects WHERE bucket = ? AND key = ?`, bucket, key)
	o, err := scanObject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNoSuchKey
	}
	return o, err
}

func (m *sqliteMeta) DeleteObject(ctx context.Context, bucket, key string) (string, bool, error) {
	var id string
	var ok bool
	err := m.write(ctx, func(tx *sql.Tx) error {
		var err error
		if id, _, err = prevObjectInfo(ctx, tx, bucket, key); err != nil || id == "" {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM objects WHERE bucket = ? AND key = ?`, bucket, key); err != nil {
			return err
		}
		ok = true
		return nil
	})
	return id, ok, err
}

func (m *sqliteMeta) ScanObjects(ctx context.Context, bucket, lo string, loIncl bool, hi string, limit int, fn func(Object) error) error {
	q := `SELECT ` + objectCols + ` FROM objects WHERE bucket = ? AND key `
	if loIncl {
		q += `>= ?`
	} else {
		q += `> ?`
	}
	args := []any{bucket, lo}
	if hi != "" {
		q += ` AND key < ?`
		args = append(args, hi)
	}
	q += ` ORDER BY key LIMIT ?`
	args = append(args, limit)

	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		o, err := scanObject(rows)
		if err != nil {
			return err
		}
		if err := fn(o); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (m *sqliteMeta) BucketUsage(ctx context.Context) (map[string]Usage, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT bucket, COUNT(*), COALESCE(SUM(size), 0) FROM objects GROUP BY bucket`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Usage{}
	for rows.Next() {
		var name string
		var u Usage
		if err := rows.Scan(&name, &u.Objects, &u.Size); err != nil {
			return nil, err
		}
		out[name] = u
	}
	return out, rows.Err()
}

// PrefixUsage 统计一个桶里落在任意一条前缀下的对象数和总大小。各条前缀用 OR 连在一个查询里，
// 所以前缀之间有重叠（a/ 和 a/b/）时同一个对象也只算一次。空的前缀会被跳过，一条都不剩就都是 0。
func (m *sqliteMeta) PrefixUsage(ctx context.Context, bucket string, prefixes []string) (Usage, error) {
	var u Usage
	var sb strings.Builder
	args := make([]any, 0, 1+2*len(prefixes))
	sb.WriteString(`SELECT COUNT(*), COALESCE(SUM(size), 0) FROM objects WHERE bucket = ? AND (`)
	args = append(args, bucket)
	for _, p := range prefixes {
		if p == "" {
			continue
		}
		if len(args) > 1 {
			sb.WriteString(" OR ")
		}
		// hi 为空表示这条前缀后面再没有更大的键，上界条件去掉就是「到结尾」。
		if lo, hi := prefixRange(p); hi != "" {
			sb.WriteString(`(key >= ? AND key < ?)`)
			args = append(args, lo, hi)
		} else {
			sb.WriteString(`key >= ?`)
			args = append(args, lo)
		}
	}
	// 没有可用的前缀时不带条件去查（那样会数出整个桶），直接返回 0。
	if len(args) == 1 {
		return u, nil
	}
	sb.WriteString(`)`)
	err := m.db.QueryRowContext(ctx, sb.String(), args...).Scan(&u.Objects, &u.Size)
	return u, err
}

// ---- 分片上传 ----

func (m *sqliteMeta) InsertUpload(ctx context.Context, u Upload) error {
	meta, err := encodeMeta(u.Meta)
	if err != nil {
		return err
	}
	if u.Initiated.IsZero() {
		u.Initiated = time.Now()
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO uploads (id, bucket, key, content_type, meta, initiated) VALUES (?, ?, ?, ?, ?, ?)`,
		u.ID, u.Bucket, u.Key, u.ContentType, meta, fmtTime(u.Initiated))
	return err
}

func (m *sqliteMeta) GetUpload(ctx context.Context, id string) (Upload, error) {
	row := m.db.QueryRowContext(ctx, `SELECT id, bucket, key, content_type, meta, initiated FROM uploads WHERE id = ?`, id)
	u, err := scanUpload(row)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNoSuchUpload
	}
	return u, err
}

func (m *sqliteMeta) ListUploadIDs(ctx context.Context) (map[string]bool, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id FROM uploads`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (m *sqliteMeta) ListUploads(ctx context.Context, bucket, prefix string) ([]Upload, error) {
	lo, hi := prefixRange(prefix)
	q := `SELECT id, bucket, key, content_type, meta, initiated FROM uploads WHERE bucket = ? AND key >= ?`
	args := []any{bucket, lo}
	if hi != "" {
		q += ` AND key < ?`
		args = append(args, hi)
	}
	q += ` ORDER BY key, id`
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Upload
	for rows.Next() {
		u, err := scanUpload(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return asRows(out), rows.Err()
}

func (m *sqliteMeta) PutPart(ctx context.Context, p Part) error {
	if p.LastModified.IsZero() {
		p.LastModified = time.Now()
	}
	_, err := m.db.ExecContext(ctx, `INSERT INTO parts (upload_id, part_number, size, etag, last_modified) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(upload_id, part_number) DO UPDATE SET size = excluded.size, etag = excluded.etag, last_modified = excluded.last_modified`,
		p.UploadID, p.PartNumber, p.Size, p.ETag, fmtTime(p.LastModified))
	return err
}

func (m *sqliteMeta) ListParts(ctx context.Context, uploadID string) ([]Part, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT part_number, size, etag, last_modified FROM parts WHERE upload_id = ? ORDER BY part_number`, uploadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		p, err := scanPart(rows)
		if err != nil {
			return nil, err
		}
		p.UploadID = uploadID
		out = append(out, p)
	}
	return asRows(out), rows.Err()
}

func (m *sqliteMeta) CommitUpload(ctx context.Context, uploadID string, o Object) (string, error) {
	meta, err := encodeMeta(o.Meta)
	if err != nil {
		return "", err
	}
	var prev string
	err = m.write(ctx, func(tx *sql.Tx) error {
		var oldSize int64
		var err error
		if prev, oldSize, err = prevObjectInfo(ctx, tx, o.Bucket, o.Key); err != nil {
			return err
		}
		if err := checkBucketQuota(ctx, tx, o.Bucket, oldSize, o.Size); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, upsertObjectSQL, o.Bucket, o.Key, o.ID, o.Size, o.ETag, o.ContentType, meta, fmtTime(o.LastModified)); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, uploadID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNoSuchUpload
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM parts WHERE upload_id = ?`, uploadID)
		return err
	})
	return prev, err
}

func (m *sqliteMeta) AbortUpload(ctx context.Context, uploadID string) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM parts WHERE upload_id = ?`, uploadID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, uploadID)
		return err
	})
}

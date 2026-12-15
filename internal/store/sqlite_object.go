package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"

	"arkos/internal/chunk"
)

// ---- 对象与内容 ----

var (
	// ErrContentMismatch 表示块清单和内容编号对不上，或者块清单本身首尾不相接。
	ErrContentMismatch = errors.New("content id does not match chunk list")
	// ErrContentMissing 表示内容在库里没有块清单（元数据损坏）。
	ErrContentMissing = errors.New("content has no chunk list")
)

const upsertObjectSQL = `INSERT INTO objects (bucket, key, id, size, etag, content_type, meta, last_modified)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(bucket, key) DO UPDATE SET
  id = excluded.id, size = excluded.size, etag = excluded.etag, content_type = excluded.content_type,
  meta = excluded.meta, last_modified = excluded.last_modified`

// prevObjectInfo 取出同名旧对象的内容编号与大小，没有则返回空串与 0。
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

// ContentID 由块清单算出内容编号：各块编号依次拼接后的 SHA-256。空内容的编号是空串的 SHA-256。
// 顺带核对清单本身首尾相接、除最后一块外每块都是满的。引擎写入前算一次，状态机应用时再算一次，两边必须一致。
func ContentID(chunks []ChunkSpec) (string, error) {
	ids := make([]string, len(chunks))
	for i, c := range chunks {
		if !chunk.ValidID(c.ID) {
			return "", fmt.Errorf("%w: chunk %d has an invalid id", ErrContentMismatch, i)
		}
		if c.Offset != int64(i)*chunk.MaxSize || c.Size <= 0 || (i < len(chunks)-1 && c.Size != chunk.MaxSize) {
			return "", fmt.Errorf("%w: chunk %d is out of place", ErrContentMismatch, i)
		}
		ids[i] = c.ID
	}
	return contentHash(ids), nil
}

// contentHash 是内容编号的算法：各块编号（十六进制文本）依次拼接后的 SHA-256。
// 分片上传合并出来的内容也用它算，那种清单里中间可以有不满的块（上一片的最后一块）。
func contentHash(ids []string) string {
	h := sha256.New()
	for _, id := range ids {
		_, _ = h.Write([]byte(id))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// touchContent 让一个内容的引用数变化 delta。内容还不存在时按 c 建档：写入内容行、块清单，
// 以及每一块已经写到的节点。内容已经存在就只动引用数，块清单以库里的为准；
// 不过这次要是又把块写到了别的节点上（原来那些副本所在的节点掉线了），把新的登记补上。
//
// c.Reuse 表示调用方查过、这份内容已经在库里，所以没有再写块。应用这条日志时它却不在了（多半是刚被删掉），
// 就回 ErrContentMismatch，调用方真写一遍再提交——绝不留下一个没有块清单的空内容。
func touchContent(ctx context.Context, tx *sql.Tx, id string, c NewContent, delta int) error {
	if id == "" {
		return ErrContentMismatch
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM contents WHERE id = ?`, id).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		if !c.Reuse && len(c.Nodes) > 0 {
			for _, ch := range c.Chunks {
				for _, node := range c.Nodes {
					if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chunk_nodes (chunk, node)
						SELECT id, ? FROM chunks WHERE id = ? AND content = ?`, node, ch.ID, id); err != nil {
						return err
					}
				}
			}
		}
		_, err := tx.ExecContext(ctx, `UPDATE contents SET refs = refs + ? WHERE id = ?`, delta, id)
		return err
	}
	if delta <= 0 {
		return nil
	}
	if c.Reuse {
		return ErrContentMismatch
	}
	want, err := ContentID(c.Chunks)
	if err != nil {
		return err
	}
	if want != id {
		return ErrContentMismatch
	}
	var size int64
	for _, ch := range c.Chunks {
		size += ch.Size
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO contents (id, size, refs) VALUES (?, ?, 0)`, id, size); err != nil {
		return err
	}
	for i, ch := range c.Chunks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO chunks (id, content, idx, offset, size) VALUES (?, ?, ?, ?, ?)`, ch.ID, id, i, ch.Offset, ch.Size); err != nil {
			return err
		}
		for _, node := range c.Nodes {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chunk_nodes (chunk, node) VALUES (?, ?)`, ch.ID, node); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE contents SET refs = refs + ? WHERE id = ?`, delta, id)
	return err
}

// releaseContent 把一个内容的引用数减一。减到 0 就删掉内容和它的块清单。
// 清单里已经没有任何内容引用的块记进 m.freed，连同它存放的节点，提交后各节点删掉自己磁盘上的那一份。
// 还被别的内容用着的块不动——它的副本登记也必须留着，否则那个内容会突然找不到数据。
func (m *sqliteMeta) releaseContent(ctx context.Context, tx *sql.Tx, id string) error {
	res, err := tx.ExecContext(ctx, `UPDATE contents SET refs = refs - 1 WHERE id = ?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	var refs int
	if err := tx.QueryRowContext(ctx, `SELECT refs FROM contents WHERE id = ?`, id).Scan(&refs); err != nil {
		return err
	}
	if refs > 0 {
		return nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, COALESCE((SELECT group_concat(node, ',') FROM chunk_nodes WHERE chunk = chunks.id), '')
		FROM chunks WHERE content = ? ORDER BY idx`, id)
	if err != nil {
		return err
	}
	type dead struct {
		id    string
		nodes string
	}
	var deads []dead
	for rows.Next() {
		var d dead
		if err := rows.Scan(&d.id, &d.nodes); err != nil {
			rows.Close()
			return err
		}
		deads = append(deads, d)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE content = ?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM contents WHERE id = ?`, id); err != nil {
		return err
	}
	// 同一块在一个内容里可能出现多次（内容里有重复的数据块），一块只处理一次
	done := map[string]bool{}
	for _, d := range deads {
		if done[d.id] {
			continue
		}
		done[d.id] = true
		var inUse int
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chunks WHERE id = ?)`, d.id).Scan(&inUse); err != nil {
			return err
		}
		if inUse != 0 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_nodes WHERE chunk = ?`, d.id); err != nil {
			return err
		}
		if d.nodes != "" {
			m.freed = append(m.freed, FreedChunk{ID: d.id, Nodes: strings.Split(d.nodes, ",")})
		}
	}
	return nil
}

// PutObject 登记或覆盖对象。o.ID 是内容编号，c 是它的块清单和已经写到的节点；
// 被覆盖掉的旧内容引用数减一。返回这次提交之后不再需要的块。
func (m *sqliteMeta) PutObject(ctx context.Context, o Object, c NewContent) ([]FreedChunk, error) {
	meta, err := encodeMeta(o.Meta)
	if err != nil {
		return nil, err
	}
	if o.LastModified.IsZero() {
		o.LastModified = m.now()
	}
	err = m.write(ctx, func(tx *sql.Tx) error {
		prev, oldSize, err := prevObjectInfo(ctx, tx, o.Bucket, o.Key)
		if err != nil {
			return err
		}
		if err := checkBucketQuota(ctx, tx, o.Bucket, oldSize, o.Size); err != nil {
			return err
		}
		if err := touchContent(ctx, tx, o.ID, c, 1); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, upsertObjectSQL, o.Bucket, o.Key, o.ID, o.Size, o.ETag, o.ContentType, meta, fmtTime(o.LastModified)); err != nil {
			return err
		}
		if prev != "" && prev != o.ID {
			return m.releaseContent(ctx, tx, prev)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m.freed, nil
}

func (m *sqliteMeta) GetObject(ctx context.Context, bucket, key string) (Object, error) {
	row := m.q.QueryRowContext(ctx, `SELECT `+objectCols+` FROM objects WHERE bucket = ? AND key = ?`, bucket, key)
	o, err := scanObject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return o, ErrNoSuchKey
	}
	return o, err
}

// DeleteObject 删掉对象并给它的内容减一个引用；对象不存在时 ok 为 false。
func (m *sqliteMeta) DeleteObject(ctx context.Context, bucket, key string) ([]FreedChunk, bool, error) {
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
		return m.releaseContent(ctx, tx, id)
	})
	if err != nil {
		return nil, false, err
	}
	return m.freed, ok, nil
}

// DeleteObjects 一次删掉一批对象，返回实际删掉的个数；不存在的跳过。整批一个事务：全部删掉，或者一个都不动。
func (m *sqliteMeta) DeleteObjects(ctx context.Context, bucket string, keys []string) (int, error) {
	n := 0
	err := m.write(ctx, func(tx *sql.Tx) error {
		for _, key := range keys {
			id, _, err := prevObjectInfo(ctx, tx, bucket, key)
			if err != nil || id == "" {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM objects WHERE bucket = ? AND key = ?`, bucket, key); err != nil {
				return err
			}
			n++
			if err := m.releaseContent(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// ListObjects 按对象名升序列出 (lo, hi) 或 [lo, hi) 内的对象，最多 limit 条。
func (m *sqliteMeta) ListObjects(ctx context.Context, bucket, lo string, loIncl bool, hi string, limit int) ([]Object, error) {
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

	rows, err := m.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Object
	for rows.Next() {
		o, err := scanObject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// ContentRef 给出读一个内容要用的块清单：编号、位置、长度和它存放的节点（self 排第一，其余按名字排）。
func (m *sqliteMeta) ContentRef(ctx context.Context, content, self string) ([]ContentRef, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT c.id, c.offset, c.size,
		COALESCE((SELECT group_concat(node, ',') FROM chunk_nodes WHERE chunk = c.id), '')
		FROM chunks c WHERE c.content = ? ORDER BY c.idx`, content)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ContentRef
	for rows.Next() {
		var r ContentRef
		var nodes string
		if err := rows.Scan(&r.ID, &r.Offset, &r.Size, &nodes); err != nil {
			return nil, err
		}
		if nodes != "" {
			r.Nodes = strings.Split(nodes, ",")
			sort.Strings(r.Nodes)
			if i := indexOf(r.Nodes, self); i > 0 {
				r.Nodes = append([]string{self}, append(r.Nodes[:i:i], r.Nodes[i+1:]...)...)
			}
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		// 空内容没有块，读出来就是空的
		var size int64
		if err := m.q.QueryRowContext(ctx, `SELECT size FROM contents WHERE id = ?`, content).Scan(&size); err == nil && size == 0 {
			return nil, nil
		}
		return nil, ErrContentMissing
	}
	return out, rows.Err()
}

// ContentExists 判断一份内容是否已经登记在库。
func (m *sqliteMeta) ContentExists(ctx context.Context, id string) (bool, error) {
	var n int
	err := m.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM contents WHERE id = ?`, id).Scan(&n)
	return n > 0, err
}

func indexOf(list []string, s string) int {
	for i, v := range list {
		if v == s {
			return i
		}
	}
	return -1
}

func (m *sqliteMeta) BucketUsage(ctx context.Context) (map[string]Usage, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT bucket, COUNT(*), COALESCE(SUM(size), 0) FROM objects GROUP BY bucket`)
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
	err := m.q.QueryRowContext(ctx, sb.String(), args...).Scan(&u.Objects, &u.Size)
	return u, err
}

// ---- 分片上传 ----

func (m *sqliteMeta) InsertUpload(ctx context.Context, u Upload) error {
	meta, err := encodeMeta(u.Meta)
	if err != nil {
		return err
	}
	if u.Initiated.IsZero() {
		u.Initiated = m.now()
	}
	return m.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO uploads (id, bucket, key, content_type, meta, initiated) VALUES (?, ?, ?, ?, ?, ?)`,
			u.ID, u.Bucket, u.Key, u.ContentType, meta, fmtTime(u.Initiated))
		return err
	})
}

func (m *sqliteMeta) GetUpload(ctx context.Context, id string) (Upload, error) {
	row := m.q.QueryRowContext(ctx, `SELECT id, bucket, key, content_type, meta, initiated FROM uploads WHERE id = ?`, id)
	u, err := scanUpload(row)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNoSuchUpload
	}
	return u, err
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
	rows, err := m.q.QueryContext(ctx, q, args...)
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
	return out, rows.Err()
}

// PutPart 登记一个分片。p.ContentID 是这个分片对应的内容编号，c 是它的块清单；同一个分片号重传就是覆盖。
func (m *sqliteMeta) PutPart(ctx context.Context, p Part, c NewContent) ([]FreedChunk, error) {
	if p.LastModified.IsZero() {
		p.LastModified = m.now()
	}
	err := m.write(ctx, func(tx *sql.Tx) error {
		var prev string
		err := tx.QueryRowContext(ctx, `SELECT content_id FROM parts WHERE upload_id = ? AND part_number = ?`, p.UploadID, p.PartNumber).Scan(&prev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if errors.Is(err, sql.ErrNoRows) {
			// 第一次见到这个分片号：上传必须存在，否则这份内容的引用永远没人来减
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM uploads WHERE id = ?`, p.UploadID).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return ErrNoSuchUpload
			}
		}
		if err := touchContent(ctx, tx, p.ContentID, c, 1); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO parts (upload_id, part_number, size, etag, last_modified, content_id) VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(upload_id, part_number) DO UPDATE SET size = excluded.size, etag = excluded.etag,
			last_modified = excluded.last_modified, content_id = excluded.content_id`,
			p.UploadID, p.PartNumber, p.Size, p.ETag, fmtTime(p.LastModified), p.ContentID); err != nil {
			return err
		}
		if prev != "" && prev != p.ContentID {
			return m.releaseContent(ctx, tx, prev)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m.freed, nil
}

func (m *sqliteMeta) ListParts(ctx context.Context, uploadID string) ([]Part, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT part_number, size, etag, last_modified, content_id FROM parts WHERE upload_id = ? ORDER BY part_number`, uploadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Part
	for rows.Next() {
		var p Part
		var at string
		if err := rows.Scan(&p.PartNumber, &p.Size, &p.ETag, &at, &p.ContentID); err != nil {
			return nil, err
		}
		p.LastModified = parseTime(at)
		p.UploadID = uploadID
		out = append(out, p)
	}
	return out, rows.Err()
}

// partChunks 按分片号、块序号列出一次上传的全部块：编号和长度。
func partChunks(ctx context.Context, tx *sql.Tx, uploadID string) (ids []string, sizes []int64, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.size FROM parts p JOIN chunks c ON c.content = p.content_id
		WHERE p.upload_id = ? ORDER BY p.part_number, c.idx`, uploadID)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			return nil, nil, err
		}
		ids = append(ids, id)
		sizes = append(sizes, size)
	}
	return ids, sizes, rows.Err()
}

// CommitUpload 把各分片的块清单按分片号拼成对象的内容（只是重新登记块清单，不搬数据），
// 登记对象，清掉这次上传和它的分片记录。块还是原来那些块，所以副本清单原样沿用。
func (m *sqliteMeta) CommitUpload(ctx context.Context, uploadID string, o Object) ([]FreedChunk, error) {
	meta, err := encodeMeta(o.Meta)
	if err != nil {
		return nil, err
	}
	if o.LastModified.IsZero() {
		o.LastModified = m.now()
	}
	err = m.write(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT bucket, key FROM uploads WHERE id = ?`, uploadID).Scan(&o.Bucket, &o.Key); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNoSuchUpload
			}
			return err
		}
		ids, sizes, err := partChunks(ctx, tx, uploadID)
		if err != nil {
			return err
		}
		if len(ids) == 0 {
			return ErrInvalidPart
		}
		total := sizes[len(sizes)-1]
		for _, s := range sizes[:len(sizes)-1] {
			total += s
		}
		if contentHash(ids) != o.ID || total != o.Size {
			return ErrContentMismatch
		}
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM contents WHERE id = ?`, o.ID).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO contents (id, size, refs) VALUES (?, ?, 0)`, o.ID, total); err != nil {
				return err
			}
			var off int64
			for i, id := range ids {
				if _, err := tx.ExecContext(ctx, `INSERT INTO chunks (id, content, idx, offset, size) VALUES (?, ?, ?, ?, ?)`, id, o.ID, i, off, sizes[i]); err != nil {
					return err
				}
				off += sizes[i]
			}
		}
		// 分片的内容行不再需要：块已经挂在合并后的内容上（或者本来就是同一份内容）。
		// 只有一片、或者后面几片是空的时候，合并后的内容和某个分片的内容是同一个编号，那一行要留下。
		if _, err := tx.ExecContext(ctx, `DELETE FROM chunks WHERE content IN (SELECT content_id FROM parts WHERE upload_id = ?) AND content <> ?`, uploadID, o.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM contents WHERE id IN (SELECT content_id FROM parts WHERE upload_id = ?) AND id <> ?`, uploadID, o.ID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM parts WHERE upload_id = ?`, uploadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, uploadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE contents SET refs = refs + 1 WHERE id = ?`, o.ID); err != nil {
			return err
		}
		prev, oldSize, err := prevObjectInfo(ctx, tx, o.Bucket, o.Key)
		if err != nil {
			return err
		}
		if err := checkBucketQuota(ctx, tx, o.Bucket, oldSize, o.Size); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, upsertObjectSQL, o.Bucket, o.Key, o.ID, o.Size, o.ETag, o.ContentType, meta, fmtTime(o.LastModified)); err != nil {
			return err
		}
		if prev != "" && prev != o.ID {
			return m.releaseContent(ctx, tx, prev)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m.freed, nil
}

// AbortUpload 放弃一次上传：每个分片的内容减一个引用。上传不存在时什么都不做。
func (m *sqliteMeta) AbortUpload(ctx context.Context, uploadID string) ([]FreedChunk, error) {
	err := m.write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT content_id FROM parts WHERE upload_id = ? AND content_id <> ''`, uploadID)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM parts WHERE upload_id = ?`, uploadID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM uploads WHERE id = ?`, uploadID); err != nil {
			return err
		}
		for _, id := range ids {
			if err := m.releaseContent(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m.freed, nil
}

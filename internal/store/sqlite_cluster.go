package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// ---- 节点名册 ----

const nodeCols = `id, addr, hostname, version, started_at, last_seen, status, voter, disk_total, disk_free, chunk_bytes`

func scanNode(row interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var voter int
	var started, seen string
	err := row.Scan(&n.ID, &n.Addr, &n.Hostname, &n.Version, &started, &seen, &n.Status, &voter, &n.DiskTotal, &n.DiskFree, &n.ChunkBytes)
	if err != nil {
		return n, err
	}
	n.Voter = voter != 0
	n.StartedAt = parseTime(started)
	n.LastSeen = parseTime(seen)
	return n, nil
}

// ValidNodeID 规定节点名只能用字母、数字、点、下划线和连字符：它会进副本清单、进 URL，不能带逗号和别的符号。
func ValidNodeID(id string) bool {
	if id == "" || len(id) > 63 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

func (m *sqliteMeta) UpsertNode(ctx context.Context, n Node) error {
	if n.LastSeen.IsZero() {
		n.LastSeen = m.now()
	}
	if n.StartedAt.IsZero() {
		n.StartedAt = n.LastSeen
	}
	return m.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO nodes (`+nodeCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET addr = excluded.addr, hostname = excluded.hostname, version = excluded.version,
			started_at = excluded.started_at, last_seen = excluded.last_seen, status = excluded.status, voter = excluded.voter,
			disk_total = excluded.disk_total, disk_free = excluded.disk_free, chunk_bytes = excluded.chunk_bytes`,
			n.ID, n.Addr, n.Hostname, n.Version, fmtTime(n.StartedAt), fmtTime(n.LastSeen), n.Status, boolInt(n.Voter),
			n.DiskTotal, n.DiskFree, n.ChunkBytes)
		return err
	})
}

func (m *sqliteMeta) GetNode(ctx context.Context, id string) (Node, error) {
	n, err := scanNode(m.q.QueryRowContext(ctx, `SELECT `+nodeCols+` FROM nodes WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return n, ErrNotFound
	}
	return n, err
}

func (m *sqliteMeta) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT `+nodeCols+` FROM nodes ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Heartbeat 是一个节点报平安：刷新它的心跳时间和磁盘、数据量。被移出中的节点保持「移出中」，不算上线。
func (m *sqliteMeta) Heartbeat(ctx context.Context, id string, diskTotal, diskFree, chunkBytes int64) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE nodes SET last_seen = ?, disk_total = ?, disk_free = ?, chunk_bytes = ?,
			status = CASE WHEN status = 'removing' THEN status ELSE 'online' END WHERE id = ?`,
			fmtTime(m.now()), diskTotal, diskFree, chunkBytes, id)
		return err
	})
}

func (m *sqliteMeta) SetNodeStatus(ctx context.Context, id, status string) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		return updateNode(ctx, tx, `UPDATE nodes SET status = ? WHERE id = ?`, status, id)
	})
}

func (m *sqliteMeta) SetNodeVoter(ctx context.Context, id string, voter bool) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		return updateNode(ctx, tx, `UPDATE nodes SET voter = ? WHERE id = ?`, boolInt(voter), id)
	})
}

func (m *sqliteMeta) DeleteNode(ctx context.Context, id string) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		return updateNode(ctx, tx, `DELETE FROM nodes WHERE id = ?`, id)
	})
}

func updateNode(ctx context.Context, tx *sql.Tx, q string, args ...any) error {
	res, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- 块的副本清单 ----

// PlaceChunk 登记一块数据的一个副本。已经有了就不重复。
// 这一块已经没有任何内容引用时不登记，回 ErrNotFound：控制器补副本的那一会儿对象正好被删了，
// 再登上去就是一条永远没人清的登记。
func (m *sqliteMeta) PlaceChunk(ctx context.Context, id, node string) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO chunk_nodes (chunk, node)
			SELECT ?, ? WHERE EXISTS (SELECT 1 FROM chunks WHERE id = ?)`, id, node, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var have int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunk_nodes WHERE chunk = ? AND node = ?`, id, node).Scan(&have); err != nil {
				return err
			}
			if have == 0 {
				return ErrNotFound
			}
		}
		return nil
	})
}

// UnplaceChunk 摘掉一块数据的一个副本登记（这个节点上的那份坏了，或者被删掉了）。
func (m *sqliteMeta) UnplaceChunk(ctx context.Context, id, node string) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM chunk_nodes WHERE chunk = ? AND node = ?`, id, node)
		return err
	})
}

func (m *sqliteMeta) UnplaceChunks(ctx context.Context, ids []string, node string) error {
	if len(ids) == 0 {
		return nil
	}
	return m.write(ctx, func(tx *sql.Tx) error {
		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, `DELETE FROM chunk_nodes WHERE chunk = ? AND node = ?`, id, node); err != nil {
				return err
			}
		}
		return nil
	})
}

func scanPlacements(rows *sql.Rows) ([]Placement, error) {
	defer rows.Close()
	var out []Placement
	for rows.Next() {
		var p Placement
		var nodes string
		if err := rows.Scan(&p.Chunk, &nodes); err != nil {
			return nil, err
		}
		if nodes != "" {
			p.Nodes = strings.Split(nodes, ",")
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// 在线节点上的副本数。离线节点上的登记不算：那台机器什么时候回来、回来时数据还在不在都不知道。
// 同一台机器重启前后地址可能变，登记按节点名算，所以节点换地址不影响。
const liveCopies = `(SELECT COUNT(*) FROM chunk_nodes cn JOIN nodes n ON n.id = cn.node WHERE cn.chunk = c.chunk AND n.status = 'online')`

// UnderReplicated 列出在线副本数少于 want 的块，按编号升序，从 after 之后起最多 limit 条。
func (m *sqliteMeta) UnderReplicated(ctx context.Context, want int, after string, limit int) ([]Placement, error) {
	return m.placementsWhere(ctx, `<`, want, after, limit)
}

// OverReplicated 列出在线副本数多于 want 的块，顺序和范围同上。
func (m *sqliteMeta) OverReplicated(ctx context.Context, want int, after string, limit int) ([]Placement, error) {
	return m.placementsWhere(ctx, `>`, want, after, limit)
}

// placementsWhere 找出在线副本数和 want 比较起来不合适的块，连同它们登记的全部副本（含离线节点上的）。
// 控制器一轮处理一批，把最后一个编号当游标带回来接着找，补不了的块不会挡住排在后面的。
//
// 以「还有人引用的块」为准来数，不以副本清单为准：一份副本登记都没剩的块在清单里根本不出现，
// 只看清单的话，这种最该补的块反而永远轮不到。
func (m *sqliteMeta) placementsWhere(ctx context.Context, cmp string, want int, after string, limit int) ([]Placement, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT c.chunk, COALESCE((SELECT group_concat(node, ',') FROM chunk_nodes WHERE chunk = c.chunk), '')
		FROM (SELECT DISTINCT id AS chunk FROM chunks) c
		WHERE c.chunk > ? AND `+liveCopies+` `+cmp+` ? ORDER BY c.chunk LIMIT ?`, after, want, limit)
	if err != nil {
		return nil, err
	}
	return scanPlacements(rows)
}

// ChunkSize 返回一块的长度。同一块可能被好几个内容共用，随便取一行——长度只有一个。
func (m *sqliteMeta) ChunkSize(ctx context.Context, id string) (int64, error) {
	var size int64
	err := m.q.QueryRowContext(ctx, `SELECT size FROM chunks WHERE id = ? LIMIT 1`, id).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return size, err
}

// ChunkNodes 按名册返回一块登记在哪些节点上，self 排第一。读数据时每换一块问一次：
// 上一块还在的副本，这一块可能刚被控制器挪走了。
func (m *sqliteMeta) ChunkNodes(ctx context.Context, id, self string) ([]string, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT node FROM chunk_nodes WHERE chunk = ? ORDER BY node = ? DESC, node`, id, self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// PlacedOn 判断名册里是否登记着「块 id 存放在 node 上」。
func (m *sqliteMeta) PlacedOn(ctx context.Context, id, node string) (bool, error) {
	var n int
	err := m.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM chunk_nodes WHERE chunk = ? AND node = ?`, id, node).Scan(&n)
	return n > 0, err
}

// UnplaceNode 摘掉一个节点上全部块的登记。节点被移出集群时用：它的文件不会再回来，缺的副本由控制器补。
func (m *sqliteMeta) UnplaceNode(ctx context.Context, node string) (int64, error) {
	var n int64
	err := m.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM chunk_nodes WHERE node = ?`, node)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return n, err
}

func (m *sqliteMeta) ChunksOnNode(ctx context.Context, node, after string, limit int) ([]string, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT chunk FROM chunk_nodes WHERE node = ? AND chunk > ? ORDER BY chunk LIMIT ?`, node, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (m *sqliteMeta) ClusterHealth(ctx context.Context, want int) (ClusterHealth, error) {
	var h ClusterHealth
	err := m.q.QueryRowContext(ctx, `
		WITH live AS (
			SELECT c.id AS chunk, COUNT(n.id) AS cnt
			FROM (SELECT DISTINCT id FROM chunks) c
			LEFT JOIN chunk_nodes cn ON cn.chunk = c.id
			LEFT JOIN nodes n ON n.id = cn.node AND n.status = ?
			GROUP BY c.id
		)
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN cnt > 0 AND cnt < ? THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cnt = 0 THEN 1 ELSE 0 END), 0)
		FROM live
	`, NodeOnline, want).Scan(&h.TotalChunks, &h.UnderReplicated, &h.Unavailable)
	return h, err
}

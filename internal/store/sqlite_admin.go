package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ---- 用户 ----

func (m *sqliteMeta) CountAdmins(ctx context.Context) (int64, error) {
	var n int64
	err := m.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// BootstrapPasswordKey 是设置表里存「随机生成的首个管理员的初始密码原文」用的键。
// 管理员一改密码就删掉；还没改的时候，每个节点每次启动都把它再打出来一遍，免得错过第一次就再也登不进去。
const BootstrapPasswordKey = "bootstrap_password"

// BootstrapAdmin 建首个管理员；库里已经有管理员时什么都不建，只把存下来的初始密码原文交回去。
// name、hash 是首个管理员的登录名和密码散列。initial 是随机生成的密码原文，密码来自配置时为空：
// 非空时和建管理员写在同一笔里存进设置表，不会出现管理员建好了、密码却没存下的情况。
// 返回的 password 是现在存着的初始密码原文（没有则为空），created 说明这次调用有没有真的建了管理员。
func (m *sqliteMeta) BootstrapAdmin(ctx context.Context, name, hash, initial string) (string, bool, error) {
	n, err := m.CountAdmins(ctx)
	if err != nil {
		return "", false, err
	}
	if n > 0 {
		v, err := m.GetSetting(ctx, BootstrapPasswordKey)
		if errors.Is(err, ErrSettingNotFound) {
			return "", false, nil
		}
		return v, false, err
	}
	a := &Admin{UserName: name, PasswordHash: hash, Status: 1, MustChangePwd: initial != "", CreatedAt: m.now()}
	if err := m.InsertAdmin(ctx, a); err != nil {
		return "", false, err
	}
	if initial != "" {
		if err := m.SetSetting(ctx, BootstrapPasswordKey, initial); err != nil {
			return "", false, err
		}
	}
	return initial, true, nil
}

func (m *sqliteMeta) InsertAdmin(ctx context.Context, a *Admin) error {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = m.now()
	}
	if a.Role == "" {
		a.Role = RoleSuperAdmin
	}
	grants, err := encodeGrants(a.Grants)
	if err != nil {
		return err
	}
	res, err := m.q.ExecContext(ctx, `INSERT INTO users
		(user_name, password_hash, role, grants, status, must_change_pwd, token_version, created_at, last_login_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '')`,
		a.UserName, a.PasswordHash, a.Role, grants, a.Status, boolInt(a.MustChangePwd), 1, fmtTime(a.CreatedAt))
	if isUniqueViolation(err) {
		return ErrNameTaken
	}
	if err != nil {
		return err
	}
	a.ID, _ = res.LastInsertId()
	return nil
}

func (m *sqliteMeta) getAdminWhere(ctx context.Context, where string, arg any) (Admin, error) {
	row := m.q.QueryRowContext(ctx, `SELECT `+adminCols+` FROM users WHERE `+where, arg)
	a, err := scanAdmin(row)
	if errors.Is(err, sql.ErrNoRows) {
		return a, ErrNotFound
	}
	return a, err
}

func (m *sqliteMeta) GetAdmin(ctx context.Context, id int64) (Admin, error) {
	return m.getAdminWhere(ctx, `id = ?`, id)
}

func (m *sqliteMeta) GetAdminByName(ctx context.Context, name string) (Admin, error) {
	return m.getAdminWhere(ctx, `user_name = ?`, name)
}

func (m *sqliteMeta) ListAdmins(ctx context.Context) ([]Admin, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT `+adminCols+` FROM users ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Admin
	for rows.Next() {
		a, err := scanAdmin(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return asRows(out), rows.Err()
}

func (m *sqliteMeta) UpdateAdminRoleGrants(ctx context.Context, id int64, role string, grants []Grant) error {
	if role == "" {
		role = RoleUser
	}
	enc, err := encodeGrants(grants)
	if err != nil {
		return err
	}
	res, err := m.q.ExecContext(ctx, `UPDATE users SET role = ?, grants = ? WHERE id = ?`, role, enc, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *sqliteMeta) UpdateAdminStatus(ctx context.Context, id int64, status int) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET status = ? WHERE id = ?`, status, id); err != nil {
			return err
		}
		if status == 0 {
			_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ?`, id)
			return err
		}
		return nil
	})
}

func (m *sqliteMeta) UpdateAdminPassword(ctx context.Context, id int64, hash string, mustChange bool) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		// token_version 加一，此前签发的 access/refresh token 全部作废。
		if _, err := tx.ExecContext(ctx, `UPDATE users SET password_hash = ?, must_change_pwd = ?, token_version = token_version + 1 WHERE id = ?`,
			hash, boolInt(mustChange), id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ?`, id)
		return err
	})
}

func (m *sqliteMeta) SetAdminLastLogin(ctx context.Context, id int64, t time.Time) error {
	_, err := m.q.ExecContext(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, fmtTime(t), id)
	return err
}

func (m *sqliteMeta) DeleteAdmin(ctx context.Context, id int64) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_group_members WHERE user_id = ?`, id); err != nil {
			return err
		}
		// 用户名下的访问密钥一并删除，不留还能用的孤儿密钥。
		if _, err := tx.ExecContext(ctx, `DELETE FROM access_keys WHERE owner_id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ?`, id)
		return err
	})
}

// ---- 会话 ----

func (m *sqliteMeta) InsertSession(ctx context.Context, s Session) error {
	_, err := m.q.ExecContext(ctx, `INSERT INTO sessions (id, admin_id, token_hash, ip, user_agent, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		s.ID, s.AdminID, s.TokenHash, s.IP, s.UserAgent, fmtTime(s.CreatedAt), fmtTime(s.ExpiresAt))
	return err
}

func (m *sqliteMeta) GetSession(ctx context.Context, id string) (Session, error) {
	row := m.q.QueryRowContext(ctx, `SELECT id, admin_id, token_hash, ip, user_agent, created_at, expires_at FROM sessions WHERE id = ?`, id)
	s, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

func (m *sqliteMeta) RotateSession(ctx context.Context, id, tokenHash string, expiresAt time.Time) error {
	_, err := m.q.ExecContext(ctx, `UPDATE sessions SET token_hash = ?, expires_at = ? WHERE id = ?`, tokenHash, fmtTime(expiresAt), id)
	return err
}

func (m *sqliteMeta) DeleteSession(ctx context.Context, id string) error {
	_, err := m.q.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

func (m *sqliteMeta) DeleteAdminSessions(ctx context.Context, adminID int64, except string) error {
	if except == "" {
		_, err := m.q.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ?`, adminID)
		return err
	}
	_, err := m.q.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ? AND id <> ?`, adminID, except)
	return err
}

func (m *sqliteMeta) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := m.q.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, fmtTime(now))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ---- S3 访问密钥 ----

func (m *sqliteMeta) InsertKey(ctx context.Context, k *AccessKey) error {
	grants, err := encodeGrants(k.Grants)
	if err != nil {
		return err
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = m.now()
	}
	_, err = m.q.ExecContext(ctx, `INSERT INTO access_keys (access_key, secret_key, name, grants, enabled, expires_at, owner_id, created_by, created_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
		k.AccessKey, k.SecretKey, k.Name, grants, boolInt(k.Enabled), fmtOpt(k.ExpiresAt), k.OwnerID, k.CreatedBy, fmtTime(k.CreatedAt))
	return err
}

func (m *sqliteMeta) GetKey(ctx context.Context, accessKey string) (AccessKey, error) {
	row := m.q.QueryRowContext(ctx, `SELECT `+keyCols+` FROM access_keys WHERE access_key = ?`, accessKey)
	k, err := scanKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return k, ErrNotFound
	}
	return k, err
}

func (m *sqliteMeta) ListKeys(ctx context.Context) ([]AccessKey, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT `+keyCols+` FROM access_keys ORDER BY created_at DESC, access_key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AccessKey
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return asRows(out), rows.Err()
}

func (m *sqliteMeta) UpdateKey(ctx context.Context, k *AccessKey) error {
	grants, err := encodeGrants(k.Grants)
	if err != nil {
		return err
	}
	res, err := m.q.ExecContext(ctx, `UPDATE access_keys SET name = ?, grants = ?, enabled = ?, expires_at = ? WHERE access_key = ?`,
		k.Name, grants, boolInt(k.Enabled), fmtOpt(k.ExpiresAt), k.AccessKey)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *sqliteMeta) DeleteKey(ctx context.Context, accessKey string) error {
	res, err := m.q.ExecContext(ctx, `DELETE FROM access_keys WHERE access_key = ?`, accessKey)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *sqliteMeta) DisableKeysByOwner(ctx context.Context, ownerID int64) (int64, error) {
	if ownerID <= 0 {
		return 0, nil
	}
	res, err := m.q.ExecContext(ctx, `UPDATE access_keys SET enabled = 0 WHERE owner_id = ? AND enabled = 1`, ownerID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (m *sqliteMeta) TouchKey(ctx context.Context, accessKey string, t time.Time) error {
	_, err := m.q.ExecContext(ctx, `UPDATE access_keys SET last_used_at = ? WHERE access_key = ?`, fmtTime(t), accessKey)
	return err
}

// ---- 日志与设置 ----

func (m *sqliteMeta) InsertLoginLog(ctx context.Context, l LoginLog) error {
	if l.CreatedAt.IsZero() {
		l.CreatedAt = m.now()
	}
	_, err := m.q.ExecContext(ctx, `INSERT INTO login_logs (admin_id, user_name, ip, browser, platform, status, error_msg, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		l.AdminID, l.UserName, l.IP, l.Browser, l.Platform, l.Status, l.ErrorMsg, fmtTime(l.CreatedAt))
	return err
}

func (m *sqliteMeta) ListLoginLogs(ctx context.Context, adminID int64, page, pageSize int) (Page[LoginLog], error) {
	where, args := ``, []any{}
	if adminID > 0 {
		where, args = ` WHERE admin_id = ?`, []any{adminID}
	}
	var p Page[LoginLog]
	if err := m.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM login_logs`+where, args...).Scan(&p.Total); err != nil {
		return p, err
	}
	rows, err := m.q.QueryContext(ctx, fmt.Sprintf(`SELECT id, admin_id, user_name, ip, browser, platform, status, error_msg, created_at FROM login_logs%s ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`, where, pageSize, (page-1)*pageSize), args...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		l, err := scanLoginLog(rows)
		if err != nil {
			return p, err
		}
		p.Rows = append(p.Rows, l)
	}
	p.Pages = (p.Total + int64(pageSize) - 1) / int64(pageSize)
	return p, rows.Err()
}

func (m *sqliteMeta) InsertOpLog(ctx context.Context, l OpLog) error {
	if l.CreatedAt.IsZero() {
		l.CreatedAt = m.now()
	}
	_, err := m.q.ExecContext(ctx, `INSERT INTO op_logs (admin_id, user_name, action, target, detail, ip, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		l.AdminID, l.UserName, l.Action, l.Target, l.Detail, l.IP, fmtTime(l.CreatedAt))
	return err
}

func (m *sqliteMeta) ListOpLogs(ctx context.Context, page, pageSize int) (Page[OpLog], error) {
	return m.ListOpLogsByAdmin(ctx, 0, page, pageSize)
}

func (m *sqliteMeta) ListOpLogsByAdmin(ctx context.Context, adminID int64, page, pageSize int) (Page[OpLog], error) {
	where, args := ``, []any{}
	if adminID > 0 {
		where, args = ` WHERE admin_id = ?`, []any{adminID}
	}
	var p Page[OpLog]
	if err := m.q.QueryRowContext(ctx, `SELECT COUNT(*) FROM op_logs`+where, args...).Scan(&p.Total); err != nil {
		return p, err
	}
	rows, err := m.q.QueryContext(ctx, fmt.Sprintf(`SELECT id, admin_id, user_name, action, target, detail, ip, created_at FROM op_logs%s ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`, where, pageSize, (page-1)*pageSize), args...)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	for rows.Next() {
		l, err := scanOpLog(rows)
		if err != nil {
			return p, err
		}
		p.Rows = append(p.Rows, l)
	}
	p.Pages = (p.Total + int64(pageSize) - 1) / int64(pageSize)
	return p, rows.Err()
}

// ---- 用户组 ----

func (m *sqliteMeta) loadGroupMembers(ctx context.Context, groupID int64) ([]int64, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT user_id FROM user_group_members WHERE group_id = ? ORDER BY user_id`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var uid int64
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		ids = append(ids, uid)
	}
	return asRows(ids), rows.Err()
}

func (m *sqliteMeta) InsertGroup(ctx context.Context, g *UserGroup) error {
	if g.CreatedAt.IsZero() {
		g.CreatedAt = m.now()
	}
	enc, err := encodeGrants(g.Grants)
	if err != nil {
		return err
	}
	return m.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `INSERT INTO user_groups (name, description, grants, restrictions, created_at) VALUES (?, ?, ?, ?, ?)`,
			g.Name, g.Description, enc, encodeList(g.Restrictions), fmtTime(g.CreatedAt))
		if isUniqueViolation(err) {
			return ErrNameTaken
		}
		if err != nil {
			return err
		}
		g.ID, _ = res.LastInsertId()
		for _, uid := range g.MemberIDs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO user_group_members (group_id, user_id) VALUES (?, ?)`, g.ID, uid); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *sqliteMeta) GetGroup(ctx context.Context, id int64) (UserGroup, error) {
	var g UserGroup
	var grants, restrictions, at string
	err := m.q.QueryRowContext(ctx, `SELECT id, name, description, grants, restrictions, created_at FROM user_groups WHERE id = ?`, id).
		Scan(&g.ID, &g.Name, &g.Description, &grants, &restrictions, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return g, ErrNotFound
	}
	if err != nil {
		return g, err
	}
	g.Grants = decodeGrants(grants)
	g.Restrictions = decodeList(restrictions)
	g.CreatedAt = parseTime(at)
	g.MemberIDs, err = m.loadGroupMembers(ctx, g.ID)
	return g, err
}

func (m *sqliteMeta) ListGroups(ctx context.Context) ([]UserGroup, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT id, name, description, grants, restrictions, created_at FROM user_groups ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserGroup
	for rows.Next() {
		var g UserGroup
		var grants, restrictions, at string
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &grants, &restrictions, &at); err != nil {
			return nil, err
		}
		g.Grants = decodeGrants(grants)
		g.Restrictions = decodeList(restrictions)
		g.CreatedAt = parseTime(at)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if out[i].MemberIDs, err = m.loadGroupMembers(ctx, out[i].ID); err != nil {
			return nil, err
		}
	}
	return asRows(out), nil
}

// UpdateGroup 改用户组的名称、说明、授权和界面限制；g.MemberIDs 不为 nil 时连成员一起整体替换。
// g.Restrictions 为 nil 表示界面限制不改（传空列表才是清空）。
// 全部写在同一个事务里，不会出现授权改了、成员没改的半截状态。
func (m *sqliteMeta) UpdateGroup(ctx context.Context, g *UserGroup) error {
	enc, err := encodeGrants(g.Grants)
	if err != nil {
		return err
	}
	// 限制传 nil 时用 COALESCE 留着库里原来的值。
	var restrictions any
	if g.Restrictions != nil {
		restrictions = encodeList(g.Restrictions)
	}
	return m.write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE user_groups SET name = ?, description = ?, grants = ?, restrictions = COALESCE(?, restrictions) WHERE id = ?`,
			g.Name, g.Description, enc, restrictions, g.ID)
		if isUniqueViolation(err) {
			return ErrNameTaken
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		if g.MemberIDs == nil {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_group_members WHERE group_id = ?`, g.ID); err != nil {
			return err
		}
		for _, uid := range g.MemberIDs {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO user_group_members (group_id, user_id) VALUES (?, ?)`, g.ID, uid); err != nil {
				return err
			}
		}
		return nil
	})
}

func (m *sqliteMeta) DeleteGroup(ctx context.Context, id int64) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM user_group_members WHERE group_id = ?`, id); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM user_groups WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}
		return nil
	})
}

func (m *sqliteMeta) ListUserGroups(ctx context.Context, userID int64) ([]UserGroup, error) {
	rows, err := m.q.QueryContext(ctx, `SELECT g.id, g.name, g.description, g.grants, g.restrictions, g.created_at
		FROM user_groups g JOIN user_group_members m ON g.id = m.group_id
		WHERE m.user_id = ? ORDER BY g.id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UserGroup
	for rows.Next() {
		var g UserGroup
		var grants, restrictions, at string
		if err := rows.Scan(&g.ID, &g.Name, &g.Description, &grants, &restrictions, &at); err != nil {
			return nil, err
		}
		g.Grants = decodeGrants(grants)
		g.Restrictions = decodeList(restrictions)
		g.CreatedAt = parseTime(at)
		out = append(out, g)
	}
	return asRows(out), rows.Err()
}

func (m *sqliteMeta) PruneLogs(ctx context.Context, before time.Time) (int64, error) {
	cut := fmtTime(before)
	var total int64
	err := m.write(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"login_logs", "op_logs"} {
			res, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE created_at < ?`, cut)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				total += int64(n)
			}
		}
		return nil
	})
	return total, err
}

func (m *sqliteMeta) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := m.q.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSettingNotFound
	}
	return v, err
}

func (m *sqliteMeta) SetSetting(ctx context.Context, key, value string) error {
	_, err := m.q.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (m *sqliteMeta) DeleteSetting(ctx context.Context, key string) error {
	_, err := m.q.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key)
	return err
}

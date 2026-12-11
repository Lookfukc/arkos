package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ---- 管理员 ----

func (m *sqliteMeta) CountAdmins(ctx context.Context) (int64, error) {
	var n int64
	err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM admins`).Scan(&n)
	return n, err
}

func (m *sqliteMeta) InsertAdmin(ctx context.Context, a *Admin) error {
	if a.CreatedAt.IsZero() {
		a.CreatedAt = time.Now()
	}
	res, err := m.db.ExecContext(ctx, `INSERT INTO admins
		(user_name, password_hash, nick_name, real_name, avatar, status, must_change_pwd, token_version, created_at, last_login_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '')`,
		a.UserName, a.PasswordHash, a.NickName, a.RealName, a.Avatar, a.Status, boolInt(a.MustChangePwd), 1, fmtTime(a.CreatedAt))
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
	row := m.db.QueryRowContext(ctx, `SELECT `+adminCols+` FROM admins WHERE `+where, arg)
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
	rows, err := m.db.QueryContext(ctx, `SELECT `+adminCols+` FROM admins ORDER BY id`)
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

func (m *sqliteMeta) UpdateAdminProfile(ctx context.Context, id int64, nickName, realName, avatar string) error {
	_, err := m.db.ExecContext(ctx, `UPDATE admins SET nick_name = ?, real_name = ?, avatar = ? WHERE id = ?`, nickName, realName, avatar, id)
	return err
}

func (m *sqliteMeta) UpdateAdminStatus(ctx context.Context, id int64, status int) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE admins SET status = ? WHERE id = ?`, status, id); err != nil {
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
		if _, err := tx.ExecContext(ctx, `UPDATE admins SET password_hash = ?, must_change_pwd = ?, token_version = token_version + 1 WHERE id = ?`,
			hash, boolInt(mustChange), id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ?`, id)
		return err
	})
}

func (m *sqliteMeta) SetAdminLastLogin(ctx context.Context, id int64, t time.Time) error {
	_, err := m.db.ExecContext(ctx, `UPDATE admins SET last_login_at = ? WHERE id = ?`, fmtTime(t), id)
	return err
}

func (m *sqliteMeta) DeleteAdmin(ctx context.Context, id int64) error {
	return m.write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM admins WHERE id = ?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ?`, id)
		return err
	})
}

// ---- 会话 ----

func (m *sqliteMeta) InsertSession(ctx context.Context, s Session) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO sessions (id, admin_id, token_hash, ip, user_agent, created_at, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		s.ID, s.AdminID, s.TokenHash, s.IP, s.UserAgent, fmtTime(s.CreatedAt), fmtTime(s.ExpiresAt))
	return err
}

func (m *sqliteMeta) GetSession(ctx context.Context, id string) (Session, error) {
	row := m.db.QueryRowContext(ctx, `SELECT id, admin_id, token_hash, ip, user_agent, created_at, expires_at FROM sessions WHERE id = ?`, id)
	s, err := scanSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

func (m *sqliteMeta) RotateSession(ctx context.Context, id, tokenHash string, expiresAt time.Time) error {
	_, err := m.db.ExecContext(ctx, `UPDATE sessions SET token_hash = ?, expires_at = ? WHERE id = ?`, tokenHash, fmtTime(expiresAt), id)
	return err
}

func (m *sqliteMeta) DeleteSession(ctx context.Context, id string) error {
	_, err := m.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

func (m *sqliteMeta) DeleteAdminSessions(ctx context.Context, adminID int64, except string) error {
	if except == "" {
		_, err := m.db.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ?`, adminID)
		return err
	}
	_, err := m.db.ExecContext(ctx, `DELETE FROM sessions WHERE admin_id = ? AND id <> ?`, adminID, except)
	return err
}

func (m *sqliteMeta) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	res, err := m.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, fmtTime(now))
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
		k.CreatedAt = time.Now()
	}
	_, err = m.db.ExecContext(ctx, `INSERT INTO access_keys (access_key, secret_key, name, grants, enabled, expires_at, created_by, created_at, last_used_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, '')`,
		k.AccessKey, k.SecretKey, k.Name, grants, boolInt(k.Enabled), fmtOpt(k.ExpiresAt), k.CreatedBy, fmtTime(k.CreatedAt))
	return err
}

func (m *sqliteMeta) GetKey(ctx context.Context, accessKey string) (AccessKey, error) {
	row := m.db.QueryRowContext(ctx, `SELECT `+keyCols+` FROM access_keys WHERE access_key = ?`, accessKey)
	k, err := scanKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return k, ErrNotFound
	}
	return k, err
}

func (m *sqliteMeta) ListKeys(ctx context.Context) ([]AccessKey, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT `+keyCols+` FROM access_keys ORDER BY created_at DESC, access_key`)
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
	res, err := m.db.ExecContext(ctx, `UPDATE access_keys SET name = ?, grants = ?, enabled = ?, expires_at = ? WHERE access_key = ?`,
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
	res, err := m.db.ExecContext(ctx, `DELETE FROM access_keys WHERE access_key = ?`, accessKey)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *sqliteMeta) TouchKey(ctx context.Context, accessKey string, t time.Time) error {
	_, err := m.db.ExecContext(ctx, `UPDATE access_keys SET last_used_at = ? WHERE access_key = ?`, fmtTime(t), accessKey)
	return err
}

// ---- 日志与设置 ----

func (m *sqliteMeta) InsertLoginLog(ctx context.Context, l LoginLog) error {
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now()
	}
	_, err := m.db.ExecContext(ctx, `INSERT INTO login_logs (admin_id, user_name, ip, browser, platform, status, error_msg, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		l.AdminID, l.UserName, l.IP, l.Browser, l.Platform, l.Status, l.ErrorMsg, fmtTime(l.CreatedAt))
	return err
}

func (m *sqliteMeta) ListLoginLogs(ctx context.Context, adminID int64, page, pageSize int) (Page[LoginLog], error) {
	where, args := ``, []any{}
	if adminID > 0 {
		where, args = ` WHERE admin_id = ?`, []any{adminID}
	}
	var p Page[LoginLog]
	if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM login_logs`+where, args...).Scan(&p.Total); err != nil {
		return p, err
	}
	rows, err := m.db.QueryContext(ctx, fmt.Sprintf(`SELECT id, admin_id, user_name, ip, browser, platform, status, error_msg, created_at FROM login_logs%s ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`, where, pageSize, (page-1)*pageSize), args...)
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
		l.CreatedAt = time.Now()
	}
	_, err := m.db.ExecContext(ctx, `INSERT INTO op_logs (admin_id, user_name, action, target, detail, ip, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		l.AdminID, l.UserName, l.Action, l.Target, l.Detail, l.IP, fmtTime(l.CreatedAt))
	return err
}

func (m *sqliteMeta) ListOpLogs(ctx context.Context, page, pageSize int) (Page[OpLog], error) {
	var p Page[OpLog]
	if err := m.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM op_logs`).Scan(&p.Total); err != nil {
		return p, err
	}
	rows, err := m.db.QueryContext(ctx, fmt.Sprintf(`SELECT id, admin_id, user_name, action, target, detail, ip, created_at FROM op_logs ORDER BY created_at DESC, id DESC LIMIT %d OFFSET %d`, pageSize, (page-1)*pageSize))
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
	err := m.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrSettingNotFound
	}
	return v, err
}

func (m *sqliteMeta) SetSetting(ctx context.Context, key, value string) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

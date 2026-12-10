package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

// ---------- audit ----------

func (m *MySQL) ListAudit(ctx context.Context, f AuditFilter) ([]AuditEntry, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		where = append(where, cond)
		args = append(args, v)
	}
	if f.BeforeID > 0 {
		add("id < ?", f.BeforeID)
	}
	if f.Actor != "" {
		add("actor = ?", f.Actor)
	}
	if f.Action != "" {
		add("action = ?", f.Action)
	}
	if f.Target != "" {
		add("target = ?", f.Target)
	}
	if f.Env != "" {
		add("env = ?", f.Env)
	}
	if !f.Since.IsZero() {
		add("ts >= ?", ut(f.Since))
	}
	if !f.Until.IsZero() {
		add("ts < ?", ut(f.Until))
	}
	q := "SELECT id, ts, actor, action, target, env, params FROM audit_log"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY id DESC LIMIT ?"
	args = append(args, auditLimit(f.Limit))
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AuditEntry{}
	for rows.Next() {
		var e AuditEntry
		var params []byte
		if err := rows.Scan(&e.ID, &e.Time, &e.Actor, &e.Action, &e.Target, &e.Env, &params); err != nil {
			return nil, err
		}
		if len(params) > 0 {
			e.Params = json.RawMessage(params)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------- web users ----------

const webUserCols = "`user`, password_hash, must_change_password, totp_key_id, totp_wrapped, totp_cipher, " +
	"totp_last_step, failed_count, locked_until, disabled, created_by, created_at, updated_at, last_login_at"

func scanWebUser(s scanner) (WebUser, error) {
	var u WebUser
	var locked, last sql.NullTime
	err := s.Scan(&u.User, &u.PasswordHash, &u.MustChangePassword, &u.TOTPKeyID, &u.TOTPWrapped, &u.TOTPCipher,
		&u.TOTPLastStep, &u.FailedCount, &locked, &u.Disabled, &u.CreatedBy, &u.CreatedAt, &u.UpdatedAt, &last)
	u.LockedUntil, u.LastLoginAt = ptrTime(locked), ptrTime(last)
	if len(u.TOTPCipher) == 0 {
		u.TOTPCipher, u.TOTPWrapped = nil, nil
	}
	return u, mapErr(err)
}

func (m *MySQL) CreateWebUser(ctx context.Context, u WebUser) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO web_users ("+webUserCols+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
		u.User, u.PasswordHash, u.MustChangePassword, u.TOTPKeyID, u.TOTPWrapped, u.TOTPCipher, u.TOTPLastStep,
		u.FailedCount, nullTime(u.LockedUntil), u.Disabled, u.CreatedBy, ut(u.CreatedAt), ut(u.UpdatedAt), nullTime(u.LastLoginAt))
	return mapErr(err)
}

func (m *MySQL) GetWebUser(ctx context.Context, user string) (WebUser, error) {
	return scanWebUser(m.db.QueryRowContext(ctx, "SELECT "+webUserCols+" FROM web_users WHERE `user`=?", user))
}

func (m *MySQL) ListWebUsers(ctx context.Context) ([]WebUser, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+webUserCols+" FROM web_users ORDER BY `user`")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WebUser{}
	for rows.Next() {
		u, err := scanWebUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// execOne runs an UPDATE of one user; ErrNotFound if there is no such user.
func (m *MySQL) execOne(ctx context.Context, q string, args ...any) error {
	res, err := m.db.ExecContext(ctx, q, args...)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 { // the DSN sets clientFoundRows: 0 means no such user
		return ErrNotFound
	}
	return nil
}

func (m *MySQL) SetWebPassword(ctx context.Context, user, hash string, mustChange bool, at time.Time) error {
	return m.execOne(ctx, "UPDATE web_users SET password_hash=?, must_change_password=?, failed_count=0, locked_until=NULL, updated_at=? WHERE `user`=?",
		hash, mustChange, ut(at), user)
}

func (m *MySQL) SetWebTOTP(ctx context.Context, user, keyID string, wrapped, cipher []byte, at time.Time) error {
	if cipher == nil {
		keyID, wrapped = "", nil
	}
	return m.execOne(ctx, "UPDATE web_users SET totp_key_id=?, totp_wrapped=?, totp_cipher=?, totp_last_step=0, updated_at=? WHERE `user`=?",
		keyID, wrapped, cipher, ut(at), user)
}

func (m *MySQL) SetWebUserDisabled(ctx context.Context, user string, disabled bool, at time.Time) error {
	return m.execOne(ctx, "UPDATE web_users SET disabled=?, updated_at=? WHERE `user`=?", disabled, ut(at), user)
}

func (m *MySQL) WebLoginFailed(ctx context.Context, user string, at time.Time, max int, lockFor time.Duration) (WebUser, error) {
	var out WebUser
	err := m.tx(ctx, func(tx *sql.Tx) error {
		u, err := scanWebUser(tx.QueryRowContext(ctx, "SELECT "+webUserCols+" FROM web_users WHERE `user`=? FOR UPDATE", user))
		if err != nil {
			return err
		}
		u.FailedCount++
		if u.FailedCount >= max {
			until := ut(at.Add(lockFor))
			u.LockedUntil, u.FailedCount = &until, 0
		}
		if _, err := tx.ExecContext(ctx, "UPDATE web_users SET failed_count=?, locked_until=? WHERE `user`=?",
			u.FailedCount, nullTime(u.LockedUntil), user); err != nil {
			return err
		}
		out = u
		return nil
	})
	return out, err
}

func (m *MySQL) WebLoginSucceeded(ctx context.Context, user string, step int64, at time.Time) error {
	if step <= 0 {
		return m.execOne(ctx, "UPDATE web_users SET failed_count=0, last_login_at=? WHERE `user`=?", ut(at), user)
	}
	res, err := m.db.ExecContext(ctx, "UPDATE web_users SET totp_last_step=?, failed_count=0, last_login_at=? WHERE `user`=? AND totp_last_step < ?",
		step, ut(at), user, step)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := m.GetWebUser(ctx, user); err != nil {
			return err
		}
		return ErrConflict
	}
	return nil
}

// ---------- web sessions ----------

const webSessCols = "id_hash, `user`, stage, csrf, created_at, last_seen, expires_at, ip, user_agent"

func (m *MySQL) CreateWebSession(ctx context.Context, s WebSession) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO web_sessions ("+webSessCols+") VALUES (?,?,?,?,?,?,?,?,?)",
		s.IDHash, s.User, s.Stage, s.CSRF, ut(s.CreatedAt), ut(s.LastSeen), ut(s.ExpiresAt), s.IP, truncate(s.UserAgent, 255))
	return mapErr(err)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func (m *MySQL) GetWebSession(ctx context.Context, idHash string) (WebSession, error) {
	var s WebSession
	err := m.db.QueryRowContext(ctx, "SELECT "+webSessCols+" FROM web_sessions WHERE id_hash=?", idHash).
		Scan(&s.IDHash, &s.User, &s.Stage, &s.CSRF, &s.CreatedAt, &s.LastSeen, &s.ExpiresAt, &s.IP, &s.UserAgent)
	return s, mapErr(err)
}

func (m *MySQL) TouchWebSession(ctx context.Context, idHash string, at time.Time) error {
	res, err := m.db.ExecContext(ctx, "UPDATE web_sessions SET last_seen=? WHERE id_hash=?", ut(at), idHash)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *MySQL) DeleteWebSession(ctx context.Context, idHash string) error {
	_, err := m.db.ExecContext(ctx, "DELETE FROM web_sessions WHERE id_hash=?", idHash)
	return mapErr(err)
}

func (m *MySQL) DeleteWebSessions(ctx context.Context, user string) (int, error) {
	res, err := m.db.ExecContext(ctx, "DELETE FROM web_sessions WHERE `user`=?", user)
	if err != nil {
		return 0, mapErr(err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (m *MySQL) DeleteExpiredWebSessions(ctx context.Context, now, idleCutoff time.Time) (int, error) {
	res, err := m.db.ExecContext(ctx, "DELETE FROM web_sessions WHERE expires_at <= ? OR last_seen < ?", ut(now), ut(idleCutoff))
	if err != nil {
		return 0, mapErr(err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (m *MySQL) CountWebSessions(ctx context.Context, now time.Time) (map[string]int, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT `user`, COUNT(*) FROM web_sessions WHERE expires_at > ? AND stage=? GROUP BY `user`", ut(now), SessionFull)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var u string
		var n int
		if err := rows.Scan(&u, &n); err != nil {
			return nil, err
		}
		out[u] = n
	}
	return out, rows.Err()
}

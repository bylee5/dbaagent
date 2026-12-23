package store

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- alert log (DESIGN 9.6) ----------

func (m *MySQL) AddAlert(ctx context.Context, a api.AlertRecord) (int64, error) {
	res, err := m.db.ExecContext(ctx, `INSERT INTO alert_log (created_at, env, severity, text, status, channel, attempts, error, done_at)
		VALUES (?,?,?,?,?,?,?,?,?)`, ut(a.At), string(a.Env), a.Severity, alertText(a.Text, 4000), a.Status, a.Channel, a.Attempts,
		alertText(a.Error, 500), nullTime(a.DoneAt))
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

func (m *MySQL) FinishAlert(ctx context.Context, id int64, status, channel string, attempts int, errText string, at time.Time) error {
	res, err := m.db.ExecContext(ctx, "UPDATE alert_log SET status=?, channel=?, attempts=?, error=?, done_at=? WHERE id=?",
		status, channel, attempts, alertText(errText, 500), ut(at), id)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var one int
		if err := m.db.QueryRowContext(ctx, "SELECT 1 FROM alert_log WHERE id=?", id).Scan(&one); err != nil {
			return ErrNotFound
		}
	}
	return nil
}

func (m *MySQL) ListAlerts(ctx context.Context, f AlertFilter) ([]api.AlertRecord, error) {
	var where []string
	var args []any
	add := func(cond string, v any) {
		where = append(where, cond)
		args = append(args, v)
	}
	if f.BeforeID > 0 {
		add("id < ?", f.BeforeID)
	}
	if f.Env != "" {
		add("env = ?", string(f.Env))
	}
	if f.Global {
		add("env = ?", "")
	}
	if f.Severity != "" {
		add("severity = ?", f.Severity)
	}
	if f.Status != "" {
		add("status = ?", f.Status)
	}
	if f.Text != "" {
		add("LOCATE(?, text) > 0", f.Text)
	}
	if !f.Since.IsZero() {
		add("created_at >= ?", ut(f.Since))
	}
	if !f.Until.IsZero() {
		add("created_at < ?", ut(f.Until))
	}
	q := "SELECT id, created_at, env, severity, text, status, channel, attempts, error, done_at FROM alert_log"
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
	out := []api.AlertRecord{}
	for rows.Next() {
		var a api.AlertRecord
		var done sql.NullTime
		if err := rows.Scan(&a.ID, &a.At, &a.Env, &a.Severity, &a.Text, &a.Status, &a.Channel, &a.Attempts, &a.Error, &done); err != nil {
			return nil, err
		}
		a.At, a.DoneAt = a.At.UTC(), ptrTime(done)
		if a.DoneAt != nil {
			t := a.DoneAt.UTC()
			a.DoneAt = &t
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

func (m *MySQL) PurgeAlerts(ctx context.Context, before time.Time) (int, error) {
	res, err := m.db.ExecContext(ctx, "DELETE FROM alert_log WHERE created_at < ? LIMIT 10000", ut(before))
	if err != nil {
		return 0, mapErr(err)
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

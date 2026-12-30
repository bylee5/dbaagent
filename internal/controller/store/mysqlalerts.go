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
	res, err := m.db.ExecContext(ctx, `INSERT INTO alert_log (created_at, env, host, kind, severity, text, status, channel, attempts, error, done_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, ut(a.At), string(a.Env), a.Host, a.Kind, a.Severity, alertText(a.Text, 4000), a.Status, a.Channel, a.Attempts,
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
	q := "SELECT " + alertCols + " FROM alert_log"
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
		a, err := scanAlert(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const alertCols = "id, created_at, env, host, kind, severity, text, status, channel, attempts, error, done_at, slack_channel, slack_ts"

func scanAlert(r interface{ Scan(...any) error }) (api.AlertRecord, error) {
	var a api.AlertRecord
	var done sql.NullTime
	if err := r.Scan(&a.ID, &a.At, &a.Env, &a.Host, &a.Kind, &a.Severity, &a.Text, &a.Status, &a.Channel, &a.Attempts, &a.Error, &done,
		&a.SlackChannel, &a.SlackTS); err != nil {
		return a, err
	}
	a.At, a.DoneAt = a.At.UTC(), ptrTime(done)
	if a.DoneAt != nil {
		t := a.DoneAt.UTC()
		a.DoneAt = &t
	}
	return a, nil
}

func (m *MySQL) GetAlert(ctx context.Context, id int64) (api.AlertRecord, error) {
	a, err := scanAlert(m.db.QueryRowContext(ctx, "SELECT "+alertCols+" FROM alert_log WHERE id=?", id))
	if err != nil {
		return a, mapErr(err)
	}
	return a, nil
}

func (m *MySQL) SetAlertThread(ctx context.Context, id int64, channel, ts string) error {
	res, err := m.db.ExecContext(ctx, "UPDATE alert_log SET slack_channel=?, slack_ts=? WHERE id=?", channel, ts, id)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := m.GetAlert(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

func (m *MySQL) AddAlertSummary(ctx context.Context, s api.AlertSummary) (int64, error) {
	res, err := m.db.ExecContext(ctx, `INSERT INTO alert_summary (alert_id, created_at, env, host, status, model, prompt, response)
		VALUES (?,?,?,?,?,?,'','')`, s.AlertID, ut(s.At), string(s.Env), s.Host, s.Status, s.Model)
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

func (m *MySQL) FinishAlertSummary(ctx context.Context, s api.AlertSummary) error {
	res, err := m.db.ExecContext(ctx, `UPDATE alert_summary SET status=?, model=?, prompt=?, response=?, error=?, input_bytes=?,
		input_tokens=?, output_tokens=?, posted=?, done_at=? WHERE id=?`, s.Status, s.Model, s.Prompt, alertText(s.Response, 60000),
		alertText(s.Error, 500), s.InputBytes, s.InputTokens, s.OutputTokens, s.Posted, nullTime(s.DoneAt), s.ID)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var one int
		if err := m.db.QueryRowContext(ctx, "SELECT 1 FROM alert_summary WHERE id=?", s.ID).Scan(&one); err != nil {
			return ErrNotFound
		}
	}
	return nil
}

func (m *MySQL) ListAlertSummaries(ctx context.Context, alertID int64) ([]api.AlertSummary, error) {
	rows, err := m.db.QueryContext(ctx, `SELECT id, alert_id, created_at, env, host, status, model, prompt, response, error,
		input_bytes, input_tokens, output_tokens, posted, done_at FROM alert_summary WHERE alert_id=? ORDER BY id`, alertID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.AlertSummary{}
	for rows.Next() {
		var s api.AlertSummary
		var done sql.NullTime
		if err := rows.Scan(&s.ID, &s.AlertID, &s.At, &s.Env, &s.Host, &s.Status, &s.Model, &s.Prompt, &s.Response, &s.Error,
			&s.InputBytes, &s.InputTokens, &s.OutputTokens, &s.Posted, &done); err != nil {
			return nil, err
		}
		s.At, s.DoneAt = s.At.UTC(), ptrTime(done)
		if s.DoneAt != nil {
			t := s.DoneAt.UTC()
			s.DoneAt = &t
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (m *MySQL) PurgeAlerts(ctx context.Context, before time.Time) (int, error) {
	res, err := m.db.ExecContext(ctx, "DELETE FROM alert_log WHERE created_at < ? LIMIT 10000", ut(before))
	if err != nil {
		return 0, mapErr(err)
	}
	n, _ := res.RowsAffected()
	if _, err := m.db.ExecContext(ctx, "DELETE FROM alert_summary WHERE created_at < ? LIMIT 10000", ut(before)); err != nil {
		return int(n), mapErr(err)
	}
	return int(n), nil
}

// ---------- alert rules (DESIGN 9.7) ----------

func (m *MySQL) ListAlertRules(ctx context.Context) ([]api.AlertRule, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT env, kind, enabled, repeat_sec, min_severity, updated_by, updated_at FROM alert_rule ORDER BY env, kind")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.AlertRule{}
	for rows.Next() {
		var r api.AlertRule
		var rep sql.NullInt64
		if err := rows.Scan(&r.Env, &r.Kind, &r.Enabled, &rep, &r.MinSeverity, &r.UpdatedBy, &r.UpdatedAt); err != nil {
			return nil, err
		}
		if rep.Valid {
			v := int(rep.Int64)
			r.RepeatSec = &v
		}
		r.UpdatedAt = r.UpdatedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}

func (m *MySQL) PutAlertRule(ctx context.Context, r api.AlertRule) error {
	var rep any
	if r.RepeatSec != nil {
		rep = *r.RepeatSec
	}
	_, err := m.db.ExecContext(ctx, `INSERT INTO alert_rule (env, kind, enabled, repeat_sec, min_severity, updated_by, updated_at) VALUES (?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), repeat_sec=VALUES(repeat_sec), min_severity=VALUES(min_severity),
		updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		r.Env, r.Kind, r.Enabled, rep, r.MinSeverity, r.UpdatedBy, ut(r.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) DeleteAlertRule(ctx context.Context, env, kind string) error {
	res, err := m.db.ExecContext(ctx, "DELETE FROM alert_rule WHERE env=? AND kind=?", env, kind)
	if err != nil {
		return mapErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

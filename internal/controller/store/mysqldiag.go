package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- diagnostic capture (docs/diag.md 7.1) ----------

const diagPolicyCols = "env, hostname, engine, enabled, interval_sec, run_time_sec, cooldown_sec, max_per_hour, keep_days, notify, triggers, options, updated_by, updated_at"

func scanDiagPolicy(sc scanner) (api.DiagPolicy, error) {
	var p api.DiagPolicy
	var trig, opt sql.NullString
	err := sc.Scan(&p.Env, &p.Hostname, &p.Engine, &p.Enabled, &p.IntervalSec, &p.RunTimeSec, &p.CooldownSec, &p.MaxPerHour,
		&p.KeepDays, &p.Notify, &trig, &opt, &p.UpdatedBy, &p.UpdatedAt)
	p.UpdatedAt = p.UpdatedAt.UTC()
	if trig.Valid && trig.String != "" {
		_ = json.Unmarshal([]byte(trig.String), &p.Triggers)
	}
	if len(p.Triggers) == 0 {
		p.Triggers = nil
	}
	if opt.Valid && opt.String != "" {
		_ = json.Unmarshal([]byte(opt.String), &p.Options)
	}
	return p, err
}

// jsonOrNull keeps v as JSON; an empty slice or map is NULL.
func jsonOrNull(v any, empty bool) any {
	if empty {
		return nil
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func (m *MySQL) PutDiagPolicy(ctx context.Context, p api.DiagPolicy) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO diag_policies ("+diagPolicyCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), interval_sec=VALUES(interval_sec), run_time_sec=VALUES(run_time_sec),
		cooldown_sec=VALUES(cooldown_sec), max_per_hour=VALUES(max_per_hour), keep_days=VALUES(keep_days), notify=VALUES(notify),
		triggers=VALUES(triggers), options=VALUES(options), updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		string(p.Env), p.Hostname, p.Engine, p.Enabled, p.IntervalSec, p.RunTimeSec, p.CooldownSec, p.MaxPerHour, p.KeepDays, p.Notify,
		jsonOrNull(p.Triggers, len(p.Triggers) == 0), jsonOrNull(p.Options, false), p.UpdatedBy, ut(p.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetDiagPolicy(ctx context.Context, env api.Env, hostname, engine string) (api.DiagPolicy, error) {
	p, err := scanDiagPolicy(m.db.QueryRowContext(ctx, "SELECT "+diagPolicyCols+" FROM diag_policies WHERE env=? AND hostname=? AND engine=?",
		string(env), hostname, engine))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (m *MySQL) ListDiagPolicies(ctx context.Context) ([]api.DiagPolicy, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+diagPolicyCols+" FROM diag_policies ORDER BY env, hostname, engine")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.DiagPolicy
	for rows.Next() {
		p, err := scanDiagPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const diagCaptureCols = "id, agent_id, hostname, env, engine, trigger_name, trigger_values, job_id, status, message, size, sha256, files, dropped, errors, stopped, note, started_at, finished_at, recorded_at, deleted_at"

func scanDiagCapture(sc scanner) (api.DiagCapture, error) {
	var d api.DiagCapture
	var vals, files, dropped, errs sql.NullString
	var del sql.NullTime
	err := sc.Scan(&d.ID, &d.AgentID, &d.Hostname, &d.Env, &d.Engine, &d.Trigger, &vals, &d.JobID, &d.Status, &d.Message,
		&d.Size, &d.SHA256, &files, &dropped, &errs, &d.Stopped, &d.Note, &d.StartedAt, &d.FinishedAt, &d.RecordedAt, &del)
	if err != nil {
		return d, err
	}
	d.StartedAt, d.FinishedAt, d.RecordedAt = d.StartedAt.UTC(), d.FinishedAt.UTC(), d.RecordedAt.UTC()
	if del.Valid {
		t := del.Time.UTC()
		d.DeletedAt = &t
	}
	for _, x := range []struct {
		s sql.NullString
		v any
	}{{vals, &d.Values}, {files, &d.Files}, {dropped, &d.Dropped}, {errs, &d.Errors}} {
		if x.s.Valid && x.s.String != "" {
			_ = json.Unmarshal([]byte(x.s.String), x.v)
		}
	}
	if len(d.Values) == 0 {
		d.Values = nil
	}
	if len(d.Files) == 0 {
		d.Files = nil
	}
	if len(d.Dropped) == 0 {
		d.Dropped = nil
	}
	if len(d.Errors) == 0 {
		d.Errors = nil
	}
	return d, nil
}

func (m *MySQL) CreateDiagCapture(ctx context.Context, d api.DiagCapture, data []byte) error {
	return m.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO diag_captures ("+diagCaptureCols+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
			d.ID, d.AgentID, d.Hostname, string(d.Env), d.Engine, d.Trigger, jsonOrNull(d.Values, len(d.Values) == 0), d.JobID,
			d.Status, d.Message, d.Size, d.SHA256, jsonOrNull(d.Files, len(d.Files) == 0), jsonOrNull(d.Dropped, len(d.Dropped) == 0),
			jsonOrNull(d.Errors, len(d.Errors) == 0), d.Stopped, d.Note, ut(d.StartedAt), ut(d.FinishedAt), ut(d.RecordedAt),
			nullTime(d.DeletedAt))
		if err != nil {
			return mapErr(err)
		}
		if data != nil {
			if _, err := tx.ExecContext(ctx, "INSERT INTO diag_blobs (capture_id, data) VALUES (?,?)", d.ID, data); err != nil {
				return mapErr(err)
			}
		}
		return nil
	})
}

func (m *MySQL) GetDiagCapture(ctx context.Context, id string) (api.DiagCapture, error) {
	d, err := scanDiagCapture(m.db.QueryRowContext(ctx, "SELECT "+diagCaptureCols+" FROM diag_captures WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrNotFound
	}
	return d, err
}

func (m *MySQL) ListDiagCaptures(ctx context.Context, f DiagFilter) ([]api.DiagCapture, error) {
	var where []string
	var args []any
	add := func(cond string, v any) { where, args = append(where, cond), append(args, v) }
	if f.Env != "" {
		add("env=?", string(f.Env))
	}
	if f.Hostname != "" {
		add("hostname=?", f.Hostname)
	}
	if f.Engine != "" {
		add("engine=?", f.Engine)
	}
	if f.Trigger != "" {
		add("trigger_name=?", f.Trigger)
	}
	if f.Status != "" {
		add("status=?", f.Status)
	}
	if !f.Since.IsZero() {
		add("started_at>=?", ut(f.Since))
	}
	if !f.Until.IsZero() {
		add("started_at<?", ut(f.Until))
	}
	q := "SELECT " + diagCaptureCols + " FROM diag_captures"
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	order := "DESC"
	if f.Oldest {
		order = "ASC"
	}
	q += fmt.Sprintf(" ORDER BY started_at %s, id %s LIMIT %d", order, order, limitOf(f.Limit))
	rows, err := m.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.DiagCapture
	for rows.Next() {
		d, err := scanDiagCapture(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (m *MySQL) GetDiagBlob(ctx context.Context, id string) ([]byte, error) {
	var b []byte
	err := m.db.QueryRowContext(ctx, "SELECT data FROM diag_blobs WHERE capture_id=?", id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

func (m *MySQL) DeleteDiagBlob(ctx context.Context, id, message string, at time.Time) error {
	return m.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, "UPDATE diag_captures SET status=?, message=?, deleted_at=? WHERE id=? AND status=?",
			api.DiagDeleted, message, ut(at), id, api.DiagOK)
		if err != nil {
			return mapErr(err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			var one int
			if err := tx.QueryRowContext(ctx, "SELECT 1 FROM diag_captures WHERE id=?", id).Scan(&one); errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return fmt.Errorf("%w: capture %s has no bundle", ErrConflict, id)
		}
		_, err = tx.ExecContext(ctx, "DELETE FROM diag_blobs WHERE capture_id=?", id)
		return mapErr(err)
	})
}

func (m *MySQL) DeleteDiagCapture(ctx context.Context, id string) error {
	return m.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "DELETE FROM diag_blobs WHERE capture_id=?", id); err != nil {
			return mapErr(err)
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM diag_captures WHERE id=?", id)
		return mapErr(err)
	})
}

// DiagBlobBytes sums the recorded sizes: reading LENGTH(data) would read every bundle.
func (m *MySQL) DiagBlobBytes(ctx context.Context) (int64, error) {
	var n sql.NullInt64
	err := m.db.QueryRowContext(ctx, "SELECT SUM(size) FROM diag_captures WHERE status=?", api.DiagOK).Scan(&n)
	return n.Int64, err
}

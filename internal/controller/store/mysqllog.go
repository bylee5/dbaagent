package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- log analysis (docs/log-collection.md 5.2) ----------

const logPolicyCols = "env, hostname, enabled, sources, backfill_hours, max_lines_per_sec, updated_by, updated_at"

func scanLogPolicy(sc scanner) (api.LogPolicy, error) {
	var p api.LogPolicy
	var src sql.NullString
	err := sc.Scan(&p.Env, &p.Hostname, &p.Enabled, &src, &p.BackfillHours, &p.MaxLinesPerSec, &p.UpdatedBy, &p.UpdatedAt)
	p.UpdatedAt = p.UpdatedAt.UTC()
	if src.Valid && src.String != "" {
		_ = json.Unmarshal([]byte(src.String), &p.Sources)
	}
	if len(p.Sources) == 0 {
		p.Sources = nil
	}
	return p, err
}

func (m *MySQL) PutLogPolicy(ctx context.Context, p api.LogPolicy) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO log_policies ("+logPolicyCols+`) VALUES (?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE enabled=VALUES(enabled), sources=VALUES(sources), backfill_hours=VALUES(backfill_hours),
		max_lines_per_sec=VALUES(max_lines_per_sec), updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		string(p.Env), p.Hostname, p.Enabled, jsonOrNull(p.Sources, len(p.Sources) == 0), p.BackfillHours, p.MaxLinesPerSec,
		p.UpdatedBy, ut(p.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetLogPolicy(ctx context.Context, env api.Env, hostname string) (api.LogPolicy, error) {
	p, err := scanLogPolicy(m.db.QueryRowContext(ctx, "SELECT "+logPolicyCols+" FROM log_policies WHERE env=? AND hostname=?",
		string(env), hostname))
	if errors.Is(err, sql.ErrNoRows) {
		return p, ErrNotFound
	}
	return p, err
}

func (m *MySQL) ListLogPolicies(ctx context.Context) ([]api.LogPolicy, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+logPolicyCols+" FROM log_policies ORDER BY env, hostname")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.LogPolicy
	for rows.Next() {
		p, err := scanLogPolicy(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

const logStatusCols = "agent_id, source, env, hostname, state, file, lag_sec, last_sent_at, `lines`, gaps, error, cursor_pos, updated_at"

func (m *MySQL) PutLogStatus(ctx context.Context, sts []api.LogStatus, agentID string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM log_status WHERE agent_id=?", agentID); err != nil {
		return err
	}
	for _, s := range sts {
		var last any
		if s.LastSentAt != nil {
			last = ut(*s.LastSentAt)
		}
		var cur any
		if len(s.Cursor) > 0 {
			cur = string(s.Cursor)
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO log_status ("+logStatusCols+") VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)",
			agentID, s.Source, string(s.Env), s.Hostname, s.State, s.File, s.LagSec, last, s.Lines, s.Gaps, s.Error, cur,
			ut(s.UpdatedAt)); err != nil {
			return mapErr(err)
		}
	}
	return tx.Commit()
}

func (m *MySQL) ListLogStatus(ctx context.Context, hostname string) ([]api.LogStatus, error) {
	q, args := "SELECT "+logStatusCols+" FROM log_status", []any{}
	if hostname != "" {
		q, args = q+" WHERE hostname=?", append(args, hostname)
	}
	rows, err := m.db.QueryContext(ctx, q+" ORDER BY env, hostname, source, agent_id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.LogStatus
	for rows.Next() {
		var s api.LogStatus
		var last sql.NullTime
		var cur sql.NullString
		if err := rows.Scan(&s.AgentID, &s.Source, &s.Env, &s.Hostname, &s.State, &s.File, &s.LagSec, &last, &s.Lines,
			&s.Gaps, &s.Error, &cur, &s.UpdatedAt); err != nil {
			return nil, err
		}
		if last.Valid {
			t := last.Time.UTC()
			s.LastSentAt = &t
		}
		if cur.Valid && cur.String != "" {
			s.Cursor = json.RawMessage(cur.String)
		}
		s.UpdatedAt = s.UpdatedAt.UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

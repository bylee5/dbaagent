package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- diagnostic policies (docs/diag.md 7.1; captures are in ClickHouse since D6) ----------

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

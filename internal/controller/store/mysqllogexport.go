package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- controller event export and auth exceptions (docs/log-collection.md 8, 11.4) ----------

func (m *MySQL) ListLogExport(ctx context.Context, kind, pos string, limit int) ([]api.LogEvent, error) {
	limit = exportLimit(limit)
	var out []api.LogEvent
	switch kind {
	case api.LogEventJob:
		after, err := parseIDPos(pos)
		if err != nil {
			return nil, err
		}
		rows, err := m.db.QueryContext(ctx, `SELECT e.id, e.ts, e.state, e.message, e.progress, j.id, j.type, j.hostname, j.env,
			j.created_by, j.change_id FROM job_events e JOIN jobs j ON j.id = e.job_id WHERE e.id > ? ORDER BY e.id LIMIT ?`, after, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var e api.JobEvent
			var j api.Job
			var msg, change sql.NullString
			if err := rows.Scan(&id, &e.Time, &e.State, &msg, &e.Progress, &j.ID, &j.Type, &j.Hostname, &j.Env, &j.CreatedBy, &change); err != nil {
				return nil, err
			}
			e.Message, j.ChangeID = msg.String, change.String
			out = append(out, jobEvent(j, id, e))
		}
		return out, rows.Err()
	case api.LogEventAudit:
		after, err := parseIDPos(pos)
		if err != nil {
			return nil, err
		}
		rows, err := m.db.QueryContext(ctx, `SELECT id, ts, actor, action, target, env, params FROM audit_log WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var e AuditEntry
			var params []byte
			if err := rows.Scan(&e.ID, &e.Time, &e.Actor, &e.Action, &e.Target, &e.Env, &params); err != nil {
				return nil, err
			}
			e.Params = json.RawMessage(params)
			out = append(out, auditEvent(e))
		}
		return out, rows.Err()
	case api.LogEventAlert:
		after, err := parseIDPos(pos)
		if err != nil {
			return nil, err
		}
		rows, err := m.db.QueryContext(ctx, `SELECT id, created_at, env, severity, text, status FROM alert_log WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var a api.AlertRecord
			if err := rows.Scan(&a.ID, &a.At, &a.Env, &a.Severity, &a.Text, &a.Status); err != nil {
				return nil, err
			}
			out = append(out, alertEvent(a))
		}
		return out, rows.Err()
	case api.LogEventConfChange:
		at, key, err := ParseLogExportTimePos(pos)
		if err != nil {
			return nil, err
		}
		rows, err := m.db.QueryContext(ctx, "SELECT "+confCopyCols+` FROM conf_copies WHERE change_kind <> ''
			AND (detected_at > ? OR (detected_at = ? AND object_key > ?)) ORDER BY detected_at, object_key LIMIT ?`, ut(at), ut(at), key, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			c, err := scanConfCopy(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, confEvent(c))
		}
		return out, rows.Err()
	case api.LogEventDiag:
		at, key, err := ParseLogExportTimePos(pos)
		if err != nil {
			return nil, err
		}
		rows, err := m.db.QueryContext(ctx, "SELECT "+diagCaptureCols+` FROM diag_captures
			WHERE recorded_at > ? OR (recorded_at = ? AND id > ?) ORDER BY recorded_at, id LIMIT ?`, ut(at), ut(at), key, limit)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		for rows.Next() {
			d, err := scanDiagCapture(rows)
			if err != nil {
				return nil, err
			}
			out = append(out, diagEvent(d))
		}
		return out, rows.Err()
	}
	return nil, ErrNotFound
}

func (m *MySQL) GetLogExportCursor(ctx context.Context, kind string) (string, error) {
	var p string
	err := m.db.QueryRowContext(ctx, "SELECT position FROM log_export_cursor WHERE kind=?", kind).Scan(&p)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return p, err
}

func (m *MySQL) PutLogExportCursor(ctx context.Context, kind, pos string, at time.Time) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO log_export_cursor (kind, position, updated_at) VALUES (?,?,?)
		ON DUPLICATE KEY UPDATE position=VALUES(position), updated_at=VALUES(updated_at)`, kind, pos, ut(at))
	return mapErr(err)
}

// ClaimLogExport takes the lease row in one statement: the insert wins when there is none, the
// update when owner already holds it or the holder's lease ran out.
func (m *MySQL) ClaimLogExport(ctx context.Context, owner string, now time.Time, ttl time.Duration) (bool, error) {
	if _, err := m.db.ExecContext(ctx, `INSERT IGNORE INTO log_export_cursor (kind, position, updated_at) VALUES (?,?,?)`,
		logExportLease, owner, ut(now)); err != nil {
		return false, mapErr(err)
	}
	if _, err := m.db.ExecContext(ctx, `UPDATE log_export_cursor SET position=?, updated_at=? WHERE kind=? AND (position=? OR updated_at < ?)`,
		owner, ut(now), logExportLease, owner, ut(now.Add(-ttl))); err != nil {
		return false, mapErr(err)
	}
	var holder string
	if err := m.db.QueryRowContext(ctx, "SELECT position FROM log_export_cursor WHERE kind=?", logExportLease).Scan(&holder); err != nil {
		return false, err
	}
	return holder == owner, nil
}

const logAuthCols = "id, env, host, user, client, note, expires_at, updated_by, updated_at"

func (m *MySQL) AddLogAuthException(ctx context.Context, e api.LogAuthException) (int64, error) {
	res, err := m.db.ExecContext(ctx, `INSERT INTO log_auth_exceptions (env, host, user, client, note, expires_at, updated_by, updated_at)
		VALUES (?,?,?,?,?,?,?,?)`, string(e.Env), e.Host, e.User, e.Client, e.Note, ut(e.ExpiresAt), e.UpdatedBy, ut(e.UpdatedAt))
	if err != nil {
		return 0, mapErr(err)
	}
	return res.LastInsertId()
}

func scanLogAuth(sc scanner) (api.LogAuthException, error) {
	var e api.LogAuthException
	err := sc.Scan(&e.ID, &e.Env, &e.Host, &e.User, &e.Client, &e.Note, &e.ExpiresAt, &e.UpdatedBy, &e.UpdatedAt)
	e.ExpiresAt, e.UpdatedAt = e.ExpiresAt.UTC(), e.UpdatedAt.UTC()
	return e, err
}

func (m *MySQL) ListLogAuthExceptions(ctx context.Context) ([]api.LogAuthException, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+logAuthCols+" FROM log_auth_exceptions ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []api.LogAuthException{}
	for rows.Next() {
		e, err := scanLogAuth(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (m *MySQL) DeleteLogAuthException(ctx context.Context, id int64) (api.LogAuthException, error) {
	e, err := scanLogAuth(m.db.QueryRowContext(ctx, "SELECT "+logAuthCols+" FROM log_auth_exceptions WHERE id=?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return e, ErrNotFound
	} else if err != nil {
		return e, err
	}
	_, err = m.db.ExecContext(ctx, "DELETE FROM log_auth_exceptions WHERE id=?", id)
	return e, mapErr(err)
}

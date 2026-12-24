package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
)

// ---------- remote log sources (docs/log-collection.md 5.2, L2) ----------

const logSourceCols = "name, env, kind, location, format, variant, encoding, host_from, skip_managed, collector_agent_id, " +
	"start_at, enabled, note, updated_by, updated_at"

func scanLogSource(sc scanner) (api.LogSource, error) {
	var s api.LogSource
	var loc string
	var start sql.NullTime
	err := sc.Scan(&s.Name, &s.Env, &s.Kind, &loc, &s.Format, &s.Variant, &s.Encoding, &s.HostFrom, &s.SkipManaged,
		&s.CollectorID, &start, &s.Enabled, &s.Note, &s.UpdatedBy, &s.UpdatedAt)
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal([]byte(loc), &s.Location); err != nil {
		return s, err
	}
	if start.Valid {
		t := start.Time.UTC()
		s.StartAt = &t
	}
	s.UpdatedAt = s.UpdatedAt.UTC()
	return s, nil
}

func (m *MySQL) PutLogSource(ctx context.Context, s api.LogSource) error {
	loc, err := json.Marshal(s.Location)
	if err != nil {
		return err
	}
	var start any
	if s.StartAt != nil {
		start = ut(*s.StartAt)
	}
	_, err = m.db.ExecContext(ctx, "INSERT INTO log_sources ("+logSourceCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE env=VALUES(env), kind=VALUES(kind), location=VALUES(location), format=VALUES(format),
		variant=VALUES(variant), encoding=VALUES(encoding), host_from=VALUES(host_from), skip_managed=VALUES(skip_managed),
		collector_agent_id=VALUES(collector_agent_id), start_at=VALUES(start_at), enabled=VALUES(enabled), note=VALUES(note),
		updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		s.Name, string(s.Env), s.Kind, string(loc), s.Format, s.Variant, s.Encoding, s.HostFrom, s.SkipManaged, s.CollectorID,
		start, s.Enabled, s.Note, s.UpdatedBy, ut(s.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetLogSource(ctx context.Context, name string) (api.LogSource, error) {
	s, err := scanLogSource(m.db.QueryRowContext(ctx, "SELECT "+logSourceCols+" FROM log_sources WHERE name=?", name))
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	return s, err
}

func (m *MySQL) ListLogSources(ctx context.Context) ([]api.LogSource, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+logSourceCols+" FROM log_sources ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.LogSource
	for rows.Next() {
		s, err := scanLogSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func (m *MySQL) deleteOne(ctx context.Context, q string, args ...any) error {
	res, err := m.db.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (m *MySQL) DeleteLogSource(ctx context.Context, name string) error {
	return m.deleteOne(ctx, "DELETE FROM log_sources WHERE name=?", name)
}

const logHostMapCols = "hostname, env, engine, pg_prefix, encoding, updated_by, updated_at"

func scanLogHostMap(sc scanner) (api.LogHostMap, error) {
	var h api.LogHostMap
	err := sc.Scan(&h.Hostname, &h.Env, &h.Engine, &h.PGPrefix, &h.Encoding, &h.UpdatedBy, &h.UpdatedAt)
	h.UpdatedAt = h.UpdatedAt.UTC()
	return h, err
}

func (m *MySQL) PutLogHostMap(ctx context.Context, h api.LogHostMap) error {
	_, err := m.db.ExecContext(ctx, "INSERT INTO log_host_map ("+logHostMapCols+`) VALUES (?,?,?,?,?,?,?)
		ON DUPLICATE KEY UPDATE env=VALUES(env), engine=VALUES(engine), pg_prefix=VALUES(pg_prefix), encoding=VALUES(encoding),
		updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		h.Hostname, string(h.Env), h.Engine, h.PGPrefix, h.Encoding, h.UpdatedBy, ut(h.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) GetLogHostMap(ctx context.Context, hostname string) (api.LogHostMap, error) {
	h, err := scanLogHostMap(m.db.QueryRowContext(ctx, "SELECT "+logHostMapCols+" FROM log_host_map WHERE hostname=?", hostname))
	if errors.Is(err, sql.ErrNoRows) {
		return h, ErrNotFound
	}
	return h, err
}

func (m *MySQL) ListLogHostMap(ctx context.Context) ([]api.LogHostMap, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+logHostMapCols+" FROM log_host_map ORDER BY hostname")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.LogHostMap
	for rows.Next() {
		h, err := scanLogHostMap(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (m *MySQL) DeleteLogHostMap(ctx context.Context, hostname string) error {
	return m.deleteOne(ctx, "DELETE FROM log_host_map WHERE hostname=?", hostname)
}

func (m *MySQL) PutLogCollector(ctx context.Context, c api.LogCollector) error {
	_, err := m.db.ExecContext(ctx, `INSERT INTO log_collectors (agent_id, hostname, updated_by, updated_at) VALUES (?,?,?,?)
		ON DUPLICATE KEY UPDATE hostname=VALUES(hostname), updated_by=VALUES(updated_by), updated_at=VALUES(updated_at)`,
		c.AgentID, c.Hostname, c.UpdatedBy, ut(c.UpdatedAt))
	return mapErr(err)
}

func (m *MySQL) ListLogCollectors(ctx context.Context) ([]api.LogCollector, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT agent_id, hostname, updated_by, updated_at FROM log_collectors ORDER BY hostname")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.LogCollector
	for rows.Next() {
		var c api.LogCollector
		if err := rows.Scan(&c.AgentID, &c.Hostname, &c.UpdatedBy, &c.UpdatedAt); err != nil {
			return nil, err
		}
		c.UpdatedAt = c.UpdatedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

func (m *MySQL) DeleteLogCollector(ctx context.Context, agentID string) error {
	return m.deleteOne(ctx, "DELETE FROM log_collectors WHERE agent_id=?", agentID)
}

func (m *MySQL) PutLogCursors(ctx context.Context, cs []api.LogCursor) error {
	if len(cs) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("INSERT INTO log_cursors (source, agent_id, cursor_pos, updated_at) VALUES ")
	args := make([]any, 0, 4*len(cs))
	for i, c := range cs {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("(?,?,?,?)")
		args = append(args, c.Source, c.AgentID, string(c.Cursor), ut(c.UpdatedAt))
	}
	b.WriteString(" ON DUPLICATE KEY UPDATE agent_id=VALUES(agent_id), cursor_pos=VALUES(cursor_pos), updated_at=VALUES(updated_at)")
	_, err := m.db.ExecContext(ctx, b.String(), args...)
	return mapErr(err)
}

// likePrefix escapes a LIKE prefix.
func likePrefix(p string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(p) + "%"
}

func (m *MySQL) ListLogCursors(ctx context.Context, prefix string) ([]api.LogCursor, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT source, agent_id, cursor_pos, updated_at FROM log_cursors WHERE source LIKE ? ORDER BY source",
		likePrefix(prefix))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.LogCursor
	for rows.Next() {
		var c api.LogCursor
		var cur string
		if err := rows.Scan(&c.Source, &c.AgentID, &cur, &c.UpdatedAt); err != nil {
			return nil, err
		}
		c.Cursor, c.UpdatedAt = json.RawMessage(cur), c.UpdatedAt.UTC()
		out = append(out, c)
	}
	return out, rows.Err()
}

func (m *MySQL) DeleteLogCursors(ctx context.Context, prefix string) error {
	_, err := m.db.ExecContext(ctx, "DELETE FROM log_cursors WHERE source LIKE ?", likePrefix(prefix))
	return err
}

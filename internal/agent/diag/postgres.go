package diag

import (
	"context"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// Postgres collects a PostgreSQL server through psql as dba_agent (docs/postgresql.md 13): the
// agent has no PostgreSQL driver, so every query is one psql run.
type Postgres struct {
	Rows func(ctx context.Context, sql string) ([]string, [][]*string, error)
}

// Connect checks that psql answers.
func (p Postgres) Connect(ctx context.Context) (Conn, error) {
	c := &pgConn{rows: p.Rows}
	if _, _, err := c.query(ctx, "SELECT 1"); err != nil {
		return nil, err
	}
	return c, nil
}

type pgConn struct {
	rows func(ctx context.Context, sql string) ([]string, [][]*string, error)
}

func (c *pgConn) Close() {}

func (c *pgConn) query(ctx context.Context, q string) ([]string, [][]*string, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	return c.rows(ctx, q)
}

// pgStatSQL reads every pg_stat trigger value in one row (api.DiagPGStatVars).
const pgStatSQL = `SELECT
  (SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend') AS connections,
  (SELECT count(*) FROM pg_stat_activity WHERE backend_type = 'client backend' AND state = 'active') AS active,
  (SELECT count(*) FROM pg_stat_activity WHERE state LIKE 'idle in transaction%') AS idle_in_xact,
  (SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock') AS lock_waits,
  (SELECT coalesce(max(extract(epoch FROM now() - xact_start)), 0) FROM pg_stat_activity WHERE backend_type = 'client backend') AS longest_xact,
  (SELECT sum(xact_commit) FROM pg_stat_database) AS xact_commit,
  (SELECT sum(xact_rollback) FROM pg_stat_database) AS xact_rollback,
  (SELECT sum(deadlocks) FROM pg_stat_database) AS deadlocks,
  (SELECT sum(temp_bytes) FROM pg_stat_database) AS temp_bytes,
  (SELECT sum(tup_returned) FROM pg_stat_database) AS tup_returned,
  CASE WHEN NOT pg_is_in_recovery() THEN NULL
       WHEN pg_last_wal_receive_lsn() = pg_last_wal_replay_lsn() THEN 0
       ELSE extract(epoch FROM now() - pg_last_xact_replay_timestamp()) END AS replica_lag`

func (c *pgConn) stats(ctx context.Context) ([]string, map[string]string, error) {
	cols, rows, err := c.query(ctx, pgStatSQL)
	if err != nil || len(rows) == 0 {
		return nil, nil, err
	}
	vals := map[string]string{}
	for i, col := range cols {
		if rows[0][i] != nil {
			vals[col] = *rows[0][i]
		}
	}
	return cols, vals, nil
}

// Values reads the pg_stat triggers and the standby's replay lag.
func (c *pgConn) Values(ctx context.Context, triggers []api.DiagTrigger) (map[string]float64, error) {
	_, vals, err := c.stats(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	for _, t := range triggers {
		key := t.Var
		if t.Source == api.DiagSourceReplicaLag {
			key = "replica_lag"
		} else if t.Source != api.DiagSourcePGStat {
			continue
		}
		if v, err := strconv.ParseFloat(vals[key], 64); err == nil {
			out[t.Name] = v
		}
	}
	return out, nil
}

const pgActivity = `SELECT pid, usename, client_addr, application_name, datname, backend_type, state, wait_event_type, wait_event,
  extract(epoch FROM now() - query_start)::int AS query_sec, extract(epoch FROM now() - xact_start)::int AS xact_sec,
  backend_xid, backend_xmin, left(query, 65536) AS query
FROM pg_stat_activity WHERE pid <> pg_backend_pid() ORDER BY query_start NULLS LAST LIMIT 2000`

// pgLockWaits lists who waits for whom (pg_blocking_pids).
const pgLockWaits = `SELECT w.pid AS waiting_pid, w.datname AS waiting_db, w.usename AS waiting_user,
  extract(epoch FROM now() - w.query_start)::int AS wait_sec, w.wait_event_type, w.wait_event,
  left(w.query, 65536) AS waiting_query, b.pid AS blocking_pid, b.usename AS blocking_user, b.state AS blocking_state,
  left(b.query, 65536) AS blocking_query
FROM pg_stat_activity w JOIN LATERAL unnest(pg_blocking_pids(w.pid)) AS bp(pid) ON true
JOIN pg_stat_activity b ON b.pid = bp.pid ORDER BY wait_sec DESC NULLS LAST LIMIT 1000`

func (c *pgConn) vertical(ctx context.Context, w *Writer, kind, q string, at time.Time, page bool) {
	cols, rows, err := c.query(ctx, q)
	if err != nil {
		w.Fail(kind, err)
		return
	}
	if page {
		w.Page(kind, at, Vertical(cols, rows))
	} else {
		w.Append(kind, Vertical(cols, rows))
	}
}

func (c *pgConn) tabbed(ctx context.Context, w *Writer, kind, q string) {
	cols, rows, err := c.query(ctx, q)
	if err != nil {
		w.Fail(kind, err)
		return
	}
	w.Append(kind, Tabbed(cols, rows))
}

const pgReplication = `SELECT pg_is_in_recovery() AS in_recovery, r.* FROM (SELECT 1) one
LEFT JOIN pg_stat_replication r ON true`

func (c *pgConn) edge(ctx context.Context, w *Writer, n int, at time.Time) {
	if n == 1 {
		c.tabbed(ctx, w, "pg-settings", "SELECT name, setting, unit, source FROM pg_settings ORDER BY name")
	}
	c.tabbed(ctx, w, "pg-stat-database"+strconv.Itoa(n), "SELECT * FROM pg_stat_database ORDER BY datname NULLS FIRST")
	c.vertical(ctx, w, "pg-replication"+strconv.Itoa(n), pgReplication, at, false)
}

func (c *pgConn) Start(ctx context.Context, w *Writer, at time.Time) { c.edge(ctx, w, 1, at) }
func (c *pgConn) End(ctx context.Context, w *Writer, at time.Time)   { c.edge(ctx, w, 2, at) }

// Tick collects the files taken every second: the counters (pgstat, like mysqladmin), the
// sessions and the lock waits.
func (c *pgConn) Tick(ctx context.Context, w *Writer, at time.Time) {
	if names, vals, err := c.stats(ctx); err != nil {
		w.Fail("pgstat", err)
	} else {
		w.Page("pgstat", at, StatusTable(names, vals))
	}
	c.vertical(ctx, w, "pg-activity", pgActivity, at, true)
	c.vertical(ctx, w, "pg-lock-waits", pgLockWaits, at, true)
}

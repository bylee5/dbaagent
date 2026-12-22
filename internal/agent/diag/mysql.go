package diag

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// queryTimeout bounds every query of the trigger loop and the collectors.
const queryTimeout = 5 * time.Second

// maxInfo is the longest processlist Info a capture keeps (docs/diag.md 5.3).
const maxInfo = 64 << 10

// MySQL opens the trigger and collector connections of a MySQL server as dba_agent.
type MySQL struct {
	Open func() (*sql.DB, error)
}

// Connect opens one connection pool of a single connection.
func (m MySQL) Connect(ctx context.Context) (Conn, error) {
	db, err := m.Open()
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(5 * time.Minute)
	c, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	if err := db.PingContext(c); err != nil {
		db.Close()
		return nil, err
	}
	return &mysqlConn{db: db}, nil
}

type mysqlConn struct {
	db *sql.DB
}

func (c *mysqlConn) Close() { c.db.Close() }

// query runs q and returns its columns and rows; NULL is nil.
func (c *mysqlConn) query(ctx context.Context, q string, args ...any) ([]string, [][]*string, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	rows, err := c.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	var out [][]*string
	for rows.Next() {
		raw := make([]sql.RawBytes, len(cols))
		ptrs := make([]any, len(cols))
		for i := range raw {
			ptrs[i] = &raw[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, err
		}
		r := make([]*string, len(cols))
		for i, v := range raw {
			if v != nil {
				s := string(v)
				r[i] = &s
			}
		}
		out = append(out, r)
	}
	return cols, out, rows.Err()
}

// Values reads the MySQL triggers: status variables in one query, and the replica lag.
func (c *mysqlConn) Values(ctx context.Context, triggers []api.DiagTrigger) (map[string]float64, error) {
	out := map[string]float64{}
	byVar := map[string][]string{} // lower-case variable -> trigger names
	var args []any
	lag := false
	for _, t := range triggers {
		switch t.Source {
		case api.DiagSourceStatus:
			k := strings.ToLower(t.Var)
			if _, ok := byVar[k]; !ok {
				args = append(args, t.Var)
			}
			byVar[k] = append(byVar[k], t.Name)
		case api.DiagSourceReplicaLag:
			lag = true
		}
	}
	if len(args) > 0 {
		q := "SELECT VARIABLE_NAME, VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME IN (?" +
			strings.Repeat(",?", len(args)-1) + ")"
		_, rows, err := c.query(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			if r[0] == nil || r[1] == nil {
				continue
			}
			v, err := strconv.ParseFloat(*r[1], 64)
			if err != nil {
				continue
			}
			for _, name := range byVar[strings.ToLower(*r[0])] {
				out[name] = v
			}
		}
	}
	if lag {
		cols, rows, err := c.query(ctx, "SHOW REPLICA STATUS")
		if err != nil {
			return nil, err
		}
		if v, ok := column(cols, rows, "Seconds_Behind_Source"); ok {
			for _, t := range triggers {
				if t.Source == api.DiagSourceReplicaLag {
					out[t.Name] = v
				}
			}
		}
	}
	return out, nil
}

// column reads a number from the first row; NULL or no row is no value.
func column(cols []string, rows [][]*string, name string) (float64, bool) {
	if len(rows) == 0 {
		return 0, false
	}
	for i, c := range cols {
		if strings.EqualFold(c, name) && rows[0][i] != nil {
			v, err := strconv.ParseFloat(*rows[0][i], 64)
			return v, err == nil
		}
	}
	return 0, false
}

// lockWaits lists who waits for whom (performance_schema since 8.0; RainGauge used
// INFORMATION_SCHEMA.INNODB_LOCK_WAITS, which 8.0 removed).
const lockWaits = `SELECT
  w.REQUESTING_ENGINE_TRANSACTION_ID AS waiting_trx_id,
  rt.trx_mysql_thread_id AS waiting_thread,
  TIMESTAMPDIFF(SECOND, rt.trx_wait_started, NOW()) AS wait_time,
  rl.OBJECT_SCHEMA AS waiting_schema,
  rl.OBJECT_NAME AS waiting_table,
  rl.INDEX_NAME AS waiting_index,
  rl.LOCK_TYPE AS waiting_lock_type,
  rl.LOCK_MODE AS waiting_lock_mode,
  rt.trx_query AS waiting_query,
  w.BLOCKING_ENGINE_TRANSACTION_ID AS blocking_trx_id,
  bt.trx_mysql_thread_id AS blocking_thread,
  bl.LOCK_MODE AS blocking_lock_mode,
  p.USER AS blocking_user,
  p.HOST AS blocking_host,
  IF(p.COMMAND = 'Sleep', p.TIME, 0) AS idle_in_trx,
  bt.trx_query AS blocking_query
FROM performance_schema.data_lock_waits w
JOIN information_schema.INNODB_TRX rt ON rt.trx_id = w.REQUESTING_ENGINE_TRANSACTION_ID
JOIN information_schema.INNODB_TRX bt ON bt.trx_id = w.BLOCKING_ENGINE_TRANSACTION_ID
JOIN performance_schema.data_locks rl ON rl.ENGINE_LOCK_ID = w.REQUESTING_ENGINE_LOCK_ID
JOIN performance_schema.data_locks bl ON bl.ENGINE_LOCK_ID = w.BLOCKING_ENGINE_LOCK_ID
LEFT JOIN performance_schema.processlist p ON p.ID = bt.trx_mysql_thread_id
ORDER BY wait_time DESC
LIMIT 1000`

// vertical writes a query as \G rows; page adds a TS line first (files collected every second).
func (c *mysqlConn) vertical(ctx context.Context, w *Writer, kind, q string, at time.Time, page bool) {
	cols, rows, err := c.query(ctx, q)
	if err != nil {
		w.Fail(kind, err)
		return
	}
	if kind == "processlist" {
		for _, r := range rows {
			for i, col := range cols {
				if col == "Info" && r[i] != nil && len(*r[i]) > maxInfo {
					s := (*r[i])[:maxInfo] + fmt.Sprintf("...(%d바이트 잘림)", len(*r[i])-maxInfo)
					r[i] = &s
				}
			}
		}
	}
	if page {
		w.Page(kind, at, Vertical(cols, rows))
	} else {
		w.Append(kind, Vertical(cols, rows))
	}
}

func (c *mysqlConn) tabbed(ctx context.Context, w *Writer, kind, q string) {
	cols, rows, err := c.query(ctx, q)
	if err != nil {
		w.Fail(kind, err)
		return
	}
	w.Append(kind, Tabbed(cols, rows))
}

// edge collects the files taken at the start (n=1) and the end (n=2).
func (c *mysqlConn) edge(ctx context.Context, w *Writer, n int, at time.Time) {
	if n == 1 {
		c.tabbed(ctx, w, "variables", "SHOW GLOBAL VARIABLES")
	}
	c.vertical(ctx, w, fmt.Sprintf("innodbstatus%d", n), "SHOW ENGINE INNODB STATUS", at, false)
	c.tabbed(ctx, w, fmt.Sprintf("mutex-status%d", n), "SHOW ENGINE INNODB MUTEX")
	// SHOW OPEN TABLES only while the list is short, as pt-stalk did
	_, rows, err := c.query(ctx, "SELECT VARIABLE_VALUE FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Open_tables'")
	if err == nil && len(rows) == 1 && rows[0][0] != nil {
		if open, _ := strconv.Atoi(*rows[0][0]); open < 1000 {
			c.tabbed(ctx, w, fmt.Sprintf("opentables%d", n), "SHOW OPEN TABLES")
		}
	}
	cols, rows, err := c.query(ctx, "SHOW REPLICA STATUS")
	switch {
	case err != nil:
		w.Fail("replica-status", err)
	case len(rows) > 0:
		w.Page("replica-status", at, Vertical(cols, rows))
	}
}

func (c *mysqlConn) Start(ctx context.Context, w *Writer, at time.Time) { c.edge(ctx, w, 1, at) }
func (c *mysqlConn) End(ctx context.Context, w *Writer, at time.Time)   { c.edge(ctx, w, 2, at) }

// Tick collects the files taken every second.
func (c *mysqlConn) Tick(ctx context.Context, w *Writer, at time.Time) {
	_, rows, err := c.query(ctx, "SHOW GLOBAL STATUS")
	if err != nil {
		w.Fail("mysqladmin", err)
	} else {
		var names []string
		vals := map[string]string{}
		for _, r := range rows {
			if r[0] == nil {
				continue
			}
			v := ""
			if r[1] != nil {
				v = *r[1]
			}
			names = append(names, *r[0])
			vals[*r[0]] = v
		}
		w.Page("mysqladmin", at, StatusTable(names, vals))
	}
	c.vertical(ctx, w, "processlist", "SHOW FULL PROCESSLIST", at, true)
	c.vertical(ctx, w, "lock-waits", lockWaits, at, true)
	c.vertical(ctx, w, "innodb-trx", "SELECT * FROM information_schema.INNODB_TRX", at, true)
}

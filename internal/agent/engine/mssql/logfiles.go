package mssql

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"time"
)

// ErrRemote: the instance runs on another machine (agent.yaml mssql.server), so its files
// cannot be read here.
var ErrRemote = errors.New("the SQL Server instance is not on this host")

// logConn is the connection the log sources share (docs/windows-mssql.md 7).
type logConn struct {
	mu sync.Mutex
	db *sql.DB
}

var logConns sync.Map // *Engine → *logConn

// LogDB returns one long-lived dba_agent connection for the log sources: the XE and audit
// readers poll every few seconds and must not reconnect each time.
func (e *Engine) LogDB(ctx context.Context) (*sql.DB, error) {
	v, _ := logConns.LoadOrStore(e, &logConn{})
	c := v.(*logConn)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db != nil {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := c.db.PingContext(pctx)
		cancel()
		if err == nil {
			return c.db, nil
		}
		c.db.Close()
		c.db = nil
	}
	db, err := e.Open(ctx, "")
	if err != nil {
		return nil, err
	}
	c.db = db
	return db, nil
}

// ErrorLogs returns the paths of ERRORLOG and of SQL Server Agent's log (SQLAGENT.OUT); the
// agent log is "" on editions without SQL Server Agent (Express).
func (e *Engine) ErrorLogs(ctx context.Context) (errorlog, agentlog string, err error) {
	if e.Server != "" {
		return "", "", ErrRemote
	}
	db, err := e.LogDB(ctx)
	if err != nil {
		return "", "", err
	}
	var el sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('ErrorLogFileName') AS nvarchar(4000))`).Scan(&el); err != nil {
		return "", "", err
	}
	if !el.Valid || el.String == "" {
		return "", "", errors.New("SERVERPROPERTY('ErrorLogFileName') is empty")
	}
	errorlog = el.String
	var edition string
	_ = db.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('Edition') AS nvarchar(128))`).Scan(&edition)
	if strings.HasPrefix(edition, "Express") {
		return errorlog, "", nil
	}
	// msdb keeps where SQL Server Agent writes; its default sits beside ERRORLOG
	var al sql.NullString
	rows, qerr := db.QueryContext(ctx, `EXEC msdb.dbo.sp_get_sqlagent_properties`)
	if qerr == nil {
		cols, _ := rows.Columns()
		if rows.Next() {
			vals := make([]any, len(cols))
			for i := range vals {
				vals[i] = new(any)
			}
			if rows.Scan(vals...) == nil {
				for i, c := range cols {
					if strings.EqualFold(c, "errorlog_file") {
						if s, ok := (*vals[i].(*any)).(string); ok {
							al = sql.NullString{String: s, Valid: s != ""}
						}
					}
				}
			}
		}
		rows.Close()
	}
	if al.Valid {
		return errorlog, al.String, nil
	}
	dir, name := errorlog[:strings.LastIndexAny(errorlog, `\/`)+1], "SQLAGENT.OUT"
	if !strings.Contains(errorlog, `\`) {
		name = "sqlagent.out" // SQL Server on Linux
	}
	return errorlog, dir + name, nil
}

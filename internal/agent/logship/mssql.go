package logship

import (
	"context"
	"database/sql"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// SQL Server sources read through the agent's dba_agent login (docs/windows-mssql.md 7.2, 7.3).

// XESession is the Extended Events session the agent makes for slow statements.
const XESession = "dba_agent_slow"

// SlowThreshold is the shortest statement the XE session keeps (7.2: 1 second).
const SlowThreshold = time.Second

// fileCursor is where an XE or audit file reader stopped: the file and the offset in it.
type fileCursor struct {
	File string `json:"file"`
	Off  int64  `json:"off"`
}

func xeCreate(threshold time.Duration) string {
	us := strconv.FormatInt(threshold.Microseconds(), 10)
	actions := "ACTION(sqlserver.username, sqlserver.client_hostname, sqlserver.client_app_name, sqlserver.database_name)"
	return "CREATE EVENT SESSION " + bracket(XESession) + " ON SERVER" +
		" ADD EVENT sqlserver.sql_batch_completed(" + actions + " WHERE duration >= " + us + ")," +
		" ADD EVENT sqlserver.rpc_completed(" + actions + " WHERE duration >= " + us + ")" +
		" ADD TARGET package0.event_file(SET filename = N'" + XESession + ".xel', max_file_size = 50, max_rollover_files = 4)" +
		" WITH (STARTUP_STATE = ON, MAX_DISPATCH_LATENCY = 5 SECONDS, EVENT_RETENTION_MODE = ALLOW_SINGLE_EVENT_LOSS)"
}

func bracket(s string) string { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" }

// EnsureXESession makes and starts the slow session; it returns the event file pattern.
func EnsureXESession(ctx context.Context, db *sql.DB) (string, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.server_event_sessions WHERE name = @p1`, XESession).Scan(&n); err != nil {
		return "", err
	}
	if n == 0 {
		if _, err := db.ExecContext(ctx, xeCreate(SlowThreshold)); err != nil {
			return "", fmt.Errorf("creating the XE session %s: %w", XESession, err)
		}
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.dm_xe_sessions WHERE name = @p1`, XESession).Scan(&n); err != nil {
		return "", err
	}
	if n == 0 {
		if _, err := db.ExecContext(ctx, "ALTER EVENT SESSION "+bracket(XESession)+" ON SERVER STATE = START"); err != nil {
			return "", fmt.Errorf("starting the XE session %s: %w", XESession, err)
		}
	}
	var file sql.NullString
	err := db.QueryRowContext(ctx, `SELECT CAST(t.target_data AS xml).value('(EventFileTarget/File/@name)[1]', 'nvarchar(4000)')
		FROM sys.dm_xe_session_targets t JOIN sys.dm_xe_sessions s ON s.address = t.event_session_address
		WHERE s.name = @p1 AND t.target_name = 'event_file'`, XESession).Scan(&file)
	if err != nil {
		return "", err
	}
	if !file.Valid || file.String == "" {
		return "", fmt.Errorf("the XE session %s has no event file yet", XESession)
	}
	return dirOf(file.String) + XESession + "*.xel", nil
}

// DropXESession removes the slow session (the policy turned mssql_slow off).
func DropXESession(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, "IF EXISTS (SELECT 1 FROM sys.server_event_sessions WHERE name = "+
		"N'"+XESession+"') DROP EVENT SESSION "+bracket(XESession)+" ON SERVER")
	return err
}

// dirOf is the directory of a SQL Server path with its separator (\ on Windows, / on Linux).
func dirOf(p string) string {
	if i := strings.LastIndexAny(p, `\/`); i >= 0 {
		return p[:i+1]
	}
	return ""
}

// xeEvent is the event_data XML of one XE event.
type xeEvent struct {
	Name      string `xml:"name,attr"`
	Timestamp string `xml:"timestamp,attr"`
	Data      []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value"`
	} `xml:"data"`
	Action []struct {
		Name  string `xml:"name,attr"`
		Value string `xml:"value"`
	} `xml:"action"`
}

// SlowEvent turns one event_data XML into the parser's JSON (logparse.MSSQLSlowEvent).
func SlowEvent(eventXML string) (logparse.MSSQLSlowEvent, error) {
	var x xeEvent
	if err := xml.Unmarshal([]byte(eventXML), &x); err != nil {
		return logparse.MSSQLSlowEvent{}, err
	}
	ts, err := time.Parse(time.RFC3339Nano, x.Timestamp)
	if err != nil {
		return logparse.MSSQLSlowEvent{}, fmt.Errorf("timestamp %q: %w", x.Timestamp, err)
	}
	e := logparse.MSSQLSlowEvent{TS: ts.UTC(), Event: x.Name}
	num := func(s string) int64 { n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64); return n }
	for _, d := range x.Data {
		switch d.Name {
		case "duration":
			e.DurationUS = num(d.Value)
		case "cpu_time":
			e.CPUUS = num(d.Value)
		case "logical_reads":
			e.LogicalReads = uint64(num(d.Value))
		case "row_count":
			e.RowCount = uint64(num(d.Value))
		case "batch_text", "statement":
			if e.Statement == "" {
				e.Statement = d.Value
			}
		}
	}
	for _, a := range x.Action {
		switch a.Name {
		case "username":
			e.User = a.Value
		case "client_hostname":
			e.Client = a.Value
		case "database_name":
			e.DB = a.Value
		}
	}
	return e, nil
}

// mssqlFileSource reads an XE event file (mssql_slow) or a SQL Server Audit file
// (mssql_audit) with SQL Server's file functions, every poll, from where it stopped.
type mssqlFileSource struct {
	*shipper
	store    *posStore
	db       func(ctx context.Context) (*sql.DB, error)
	audit    bool
	backfill time.Duration
	poll     time.Duration
	retry    time.Duration
}

func (s *mssqlFileSource) run(ctx context.Context) {
	if s.backfill > 0 {
		s.cutoff = s.now().Add(-s.backfill)
	} else if _, have := s.store.get(s.name); !have {
		s.cutoff = s.now() // a first start reads from now (the files may hold days)
	}
	for ctx.Err() == nil {
		err := s.pass(ctx)
		if err != nil {
			if w, ok := err.(waitErr); ok {
				s.setState(api.LogStateWaiting, string(w))
			} else {
				s.setState(api.LogStateFailing, err.Error())
			}
			sleep(ctx, s.retry)
			continue
		}
		if st := s.status(); st.State != api.LogStateOK {
			s.setState(api.LogStateOK, "")
		}
		sleep(ctx, s.poll)
	}
}

// waitErr is a state the source waits out (no audit file target).
type waitErr string

func (w waitErr) Error() string { return string(w) }

func (s *mssqlFileSource) pass(ctx context.Context) error {
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	var pattern string
	if s.audit {
		pattern, err = auditPattern(ctx, db)
	} else {
		pattern, err = EnsureXESession(ctx, db)
	}
	if err != nil {
		return err
	}
	s.setFile(pattern)
	var cur fileCursor
	if p, ok := s.store.get(s.name); ok && p.Cursor != "" {
		_ = json.Unmarshal([]byte(p.Cursor), &cur)
	}
	var file, off any // NULL: from the oldest file
	if cur.File != "" {
		file, off = cur.File, cur.Off
	}
	q := `SELECT file_name, file_offset, CAST(event_data AS nvarchar(max)) FROM sys.fn_xe_file_target_read_file(@p1, NULL, @p2, @p3)`
	if s.audit {
		q = `SELECT file_name, audit_file_offset, CONVERT(varchar(27), event_time, 121), action_id, succeeded, session_id,
			server_principal_name, database_name, object_name, statement, client_ip, application_name
			FROM sys.fn_get_audit_file(@p1, @p2, @p3)`
	}
	rows, err := db.QueryContext(ctx, q, pattern, file, off)
	if err != nil && cur.File != "" && strings.Contains(err.Error(), "not found") {
		// the file rolled over and is gone: read from the oldest one left, count a gap
		s.addGap()
		rows, err = db.QueryContext(ctx, q, pattern, nil, nil)
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	n := 0
	last := cur
	for rows.Next() {
		var rec logparse.Record
		var fname string
		var foff int64
		if s.audit {
			var a struct {
				ActionID, Principal, DB, Object, Statement, Client, App sql.NullString
				Session                                                 sql.NullInt64
				Succeeded                                               bool
				Time                                                    string
			}
			if err := rows.Scan(&fname, &foff, &a.Time, &a.ActionID, &a.Succeeded, &a.Session, &a.Principal, &a.DB, &a.Object,
				&a.Statement, &a.Client, &a.App); err != nil {
				return err
			}
			b, _ := json.Marshal(map[string]any{"event_time": a.Time, "action_id": a.ActionID.String, "succeeded": a.Succeeded,
				"session_id": a.Session.Int64, "server_principal_name": a.Principal.String, "database_name": a.DB.String,
				"object_name": a.Object.String, "statement": a.Statement.String, "client_ip": a.Client.String,
				"application_name": a.App.String})
			rec.Text = string(b)
		} else {
			var data string
			if err := rows.Scan(&fname, &foff, &data); err != nil {
				return err
			}
			e, err := SlowEvent(data)
			if err != nil {
				s.met.lines.WithLabelValues(s.name, "parse_failed").Inc()
				continue
			}
			b, _ := json.Marshal(e)
			rec.Text = string(b)
		}
		if fname == last.File && foff == last.Off {
			n++ // events of one buffer share its offset
		} else {
			n = 0
		}
		rec.Key = fname + ":" + strconv.FormatInt(foff, 10) + ":" + strconv.Itoa(n)
		rec.Time = s.now()
		last = fileCursor{File: fname, Off: foff}
		if s.add(ctx, rec) {
			if err := s.flushAt(ctx, last); err != nil {
				return err
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := s.flushAt(ctx, last); err != nil {
		return err
	}
	s.caughtUp()
	return nil
}

// flushAt sends the open batches and then saves the position: a crash re-reads, never skips.
func (s *mssqlFileSource) flushAt(ctx context.Context, c fileCursor) error {
	if s.pending() {
		if err := s.flush(ctx); err != nil {
			return err
		}
	}
	if c.File == "" {
		return nil
	}
	b, _ := json.Marshal(c)
	return s.store.put(s.name, pos{Cursor: string(b)})
}

// auditPattern finds the running SQL Server Audit with a file target (the agent never turns
// audit on, 7.3): its files' pattern.
func auditPattern(ctx context.Context, db *sql.DB) (string, error) {
	var name, path string
	err := db.QueryRowContext(ctx, `SELECT TOP 1 a.name, a.log_file_path FROM sys.server_file_audits a
		JOIN sys.dm_server_audit_status s ON s.audit_id = a.audit_id WHERE s.status_desc = 'STARTED' ORDER BY a.audit_id`).Scan(&name, &path)
	if err == sql.ErrNoRows {
		return "", waitErr("no running SQL Server Audit with a file target (the agent does not turn audit on)")
	}
	if err != nil {
		return "", err
	}
	if !strings.HasSuffix(path, `\`) && !strings.HasSuffix(path, "/") {
		path += `\`
	}
	return path + name + "_*.sqlaudit", nil
}

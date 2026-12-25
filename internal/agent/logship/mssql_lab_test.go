package logship

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/microsoft/go-mssqldb"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// labMSSQL connects to the test SQL Server as sa (docs/windows-mssql.md 10), or skips.
func labMSSQL(t *testing.T) *sql.DB {
	t.Helper()
	addr, pw := os.Getenv("DBA_TEST_MSSQL_ADDR"), os.Getenv("DBA_TEST_MSSQL_SA_PASSWORD")
	if addr == "" || pw == "" {
		t.Skip("DBA_TEST_MSSQL_ADDR and DBA_TEST_MSSQL_SA_PASSWORD not set")
	}
	host, port, _ := strings.Cut(addr, ",")
	u := url.URL{Scheme: "sqlserver", User: url.UserPassword("sa", pw), Host: host + ":" + port, RawQuery: "TrustServerCertificate=true&encrypt=true"}
	db, err := sql.Open("sqlserver", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestLabXESlow: the slow source makes the XE session, reads a statement over a second from
// its event file, keeps its place, and the session goes when the policy turns slow off.
func TestLabXESlow(t *testing.T) {
	db := labMSSQL(t)
	ctx := context.Background()
	_ = DropXESession(ctx, db)
	st, err := openPosStore(filepath.Join(t.TempDir(), "logship.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.close()
	src := logparse.Source{Env: "dev", Host: "win1", Engine: "mssql", Name: api.LogSrcMSSQLSlow, Format: logparse.FormatMSSQLSlow, Managed: true}
	p, _ := logparse.NewParser(src)
	sink := &fakeSink{}
	sh := newShipper(src.Name, p, func() Sink { return sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0)
	x := &mssqlFileSource{shipper: sh, store: st, db: func(context.Context) (*sql.DB, error) { return db, nil },
		poll: 500 * time.Millisecond, retry: time.Second}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); x.run(rctx) }()
	defer func() { cancel(); <-done }()
	waitState := time.Now().Add(20 * time.Second)
	for sh.status().State != api.LogStateOK && time.Now().Before(waitState) {
		time.Sleep(200 * time.Millisecond)
	}
	if s := sh.status(); s.State != api.LogStateOK {
		t.Fatalf("state %+v", s)
	}
	mark := fmt.Sprintf("dba_slow_mark_%d", time.Now().UnixNano())
	if _, err := db.ExecContext(ctx, "WAITFOR DELAY '00:00:01.300'; SELECT '"+mark+"' AS m"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "SELECT 'fast "+mark+"'"); err != nil { // under a second: not kept
		t.Fatal(err)
	}
	var slow map[string]any
	deadline := time.Now().Add(30 * time.Second)
	for slow == nil && time.Now().Before(deadline) {
		sink.mu.Lock()
		for _, r := range sink.rows {
			if r["_table"] == logparse.TableSlow && strings.Contains(fmt.Sprint(r["query"]), mark) {
				if strings.Contains(fmt.Sprint(r["query"]), "fast ") {
					t.Errorf("a fast statement was kept: %v", r)
				}
				slow = r
			}
		}
		sink.mu.Unlock()
		time.Sleep(300 * time.Millisecond)
	}
	if slow == nil {
		t.Fatalf("slow statement not read; state %+v", sh.status())
	}
	if d, _ := slow["duration_ms"].(float64); d < 1000 || slow["user"] != "sa" || slow["fingerprint"] == "" {
		t.Fatalf("slow row %v", slow)
	}
	if pp, ok := st.get(api.LogSrcMSSQLSlow); !ok || !strings.Contains(pp.Cursor, XESession) {
		t.Fatalf("position %+v", pp)
	}
	cancel()
	<-done
	done = make(chan struct{})
	close(done) // the deferred cleanup waits on a closed channel
	if err := DropXESession(ctx, db); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.server_event_sessions WHERE name = @p1`, XESession).Scan(&n)
	if n != 0 {
		t.Fatal("session still there")
	}
}

// TestLabAuditWaits: without a SQL Server Audit the audit source waits and says why.
func TestLabAuditWaits(t *testing.T) {
	db := labMSSQL(t)
	if _, err := auditPattern(context.Background(), db); err == nil {
		t.Skip("the test server runs an audit")
	} else if _, ok := err.(waitErr); !ok {
		t.Fatalf("not a wait: %v", err)
	}
}

// TestLabAuditRead: with a running file audit (made here, dropped after), a failed login is
// read as FAILED_CONNECT.
func TestLabAuditRead(t *testing.T) {
	db := labMSSQL(t)
	ctx := context.Background()
	var dir string
	if err := db.QueryRowContext(ctx, `SELECT LEFT(CAST(SERVERPROPERTY('ErrorLogFileName') AS nvarchar(4000)),
		LEN(CAST(SERVERPROPERTY('ErrorLogFileName') AS nvarchar(4000))) - CHARINDEX('/', REVERSE(REPLACE(CAST(SERVERPROPERTY('ErrorLogFileName') AS nvarchar(4000)), '\', '/'))) + 1)`).Scan(&dir); err != nil {
		t.Fatal(err)
	}
	drop := func() {
		for _, q := range []string{
			"IF EXISTS (SELECT 1 FROM sys.server_audit_specifications WHERE name = 'dba_test_spec') BEGIN ALTER SERVER AUDIT SPECIFICATION dba_test_spec WITH (STATE = OFF); DROP SERVER AUDIT SPECIFICATION dba_test_spec END",
			"IF EXISTS (SELECT 1 FROM sys.server_audits WHERE name = 'dba_test_audit') BEGIN ALTER SERVER AUDIT dba_test_audit WITH (STATE = OFF); DROP SERVER AUDIT dba_test_audit END",
		} {
			if _, err := db.ExecContext(ctx, q); err != nil {
				t.Log(err)
			}
		}
	}
	drop()
	t.Cleanup(drop)
	for _, q := range []string{
		"CREATE SERVER AUDIT dba_test_audit TO FILE (FILEPATH = N'" + dir + "')",
		"ALTER SERVER AUDIT dba_test_audit WITH (STATE = ON)",
		"CREATE SERVER AUDIT SPECIFICATION dba_test_spec FOR SERVER AUDIT dba_test_audit ADD (FAILED_LOGIN_GROUP) WITH (STATE = ON)",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	st, _ := openPosStore(filepath.Join(t.TempDir(), "logship.db"))
	defer st.close()
	src := logparse.Source{Env: "dev", Host: "win1", Engine: "mssql", Name: api.LogSrcMSSQLAudit, Format: logparse.FormatMSSQLAudit, Managed: true}
	p, _ := logparse.NewParser(src)
	sink := &fakeSink{}
	sh := newShipper(src.Name, p, func() Sink { return sink }, newMetrics(), slog.New(slog.NewTextHandler(io.Discard, nil)), time.Now, 0)
	x := &mssqlFileSource{shipper: sh, store: st, db: func(context.Context) (*sql.DB, error) { return db, nil }, audit: true,
		backfill: time.Hour, poll: 500 * time.Millisecond, retry: time.Second}
	// a failed login
	addr := os.Getenv("DBA_TEST_MSSQL_ADDR")
	host, port, _ := strings.Cut(addr, ",")
	bad := url.URL{Scheme: "sqlserver", User: url.UserPassword("dba_no_such_user", "wrong"), Host: host + ":" + port, RawQuery: "TrustServerCertificate=true"}
	if b, err := sql.Open("sqlserver", bad.String()); err == nil {
		_ = b.PingContext(ctx)
		b.Close()
	}
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); x.run(rctx) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		sink.mu.Lock()
		for _, r := range sink.rows {
			if r["_table"] == logparse.TableQuery && r["op"] == logparse.OpFailedConnect && r["user"] == "dba_no_such_user" {
				sink.mu.Unlock()
				return
			}
		}
		sink.mu.Unlock()
		time.Sleep(300 * time.Millisecond)
	}
	t.Fatalf("failed login not read; state %+v rows %v", sh.status(), sink.rows)
}

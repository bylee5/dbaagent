package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/clickhouse"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// chEnv is a log server on the ClickHouse of DBA_TEST_CLICKHOUSE_URL (schema applied), with
// throwaway reader and events accounts so the shared accounts' passwords stay as they are.
type chEnv struct {
	*logEnv
	admin *clickhouse.Client
	host  string // a host name of this run only
}

func newCHEnv(t *testing.T) *chEnv {
	raw := os.Getenv("DBA_TEST_CLICKHOUSE_URL")
	if raw == "" {
		t.Skip("DBA_TEST_CLICKHOUSE_URL not set")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := u.User.Password()
	user := u.User.Username()
	u.User = nil
	admin, err := clickhouse.New(u.String(), user, pw, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if b, err := admin.Query(ctx, "EXISTS TABLE dba_logs_prod.events", nil); err != nil || strings.TrimSpace(string(b)) != "1" {
		t.Skipf("schema not applied: %s %v", b, err)
	}
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e9)
	reader, events := "t_reader_"+suffix, "t_events_"+suffix
	exec := func(sql string) {
		t.Helper()
		if _, err := admin.Exec(ctx, sql); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	exec("CREATE USER " + reader + " IDENTIFIED WITH sha256_password BY 'reader-pw-1'")
	exec("CREATE USER " + events + " IDENTIFIED WITH sha256_password BY 'events-pw-1'")
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP USER IF EXISTS "+reader)
		_, _ = admin.Exec(context.Background(), "DROP USER IF EXISTS "+events)
	})
	for _, db := range []string{"dba_logs_prod", "dba_logs_stg", "dba_logs_dev", "dba_logs_global"} {
		exec("GRANT SELECT ON " + db + ".* TO " + reader)
		exec("GRANT INSERT ON " + db + ".events TO " + events)
	}
	oldR, oldE := chUserReader, chUserEvents
	chUserReader, chUserEvents = reader, events
	t.Cleanup(func() { chUserReader, chUserEvents = oldR, oldE })

	e := &chEnv{logEnv: newLogEnv(t), admin: admin, host: "l4t-" + suffix}
	// two days back: a controller reading the same ClickHouse (the lab) looks at the last minutes
	// only, so these rows never reach its login-failure check
	e.clock = time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	t.Cleanup(func() {
		ctx := context.Background()

		for _, db := range []string{"dba_logs_prod", "dba_logs_stg", "dba_logs_dev"} {
			for _, tb := range []string{"logs", "slow_queries", "query_events", "change_events"} {
				_, _ = admin.Exec(ctx, "ALTER TABLE "+db+"."+tb+" DELETE WHERE host = '"+e.host+"' SETTINGS mutations_sync = 1")
			}
		}
		for _, db := range []string{"dba_logs_prod", "dba_logs_stg", "dba_logs_dev", "dba_logs_global"} {
			_, _ = admin.Exec(ctx, "ALTER TABLE "+db+".events DELETE WHERE host = '"+e.host+"' OR position(text, '"+e.host+"') > 0 OR position(ref, '"+e.host+
				"') > 0 OR attrs['host'] = '"+e.host+"' SETTINGS mutations_sync = 1")
		}

	})
	e.s.cfg.Log.ClickHouseURL = u.String()
	for name, v := range map[string]string{logSecretReader: "reader-pw-1", logSecretEvents: "events-pw-1"} {
		if w := e.as("root", "PUT", "/v1/log/secrets/"+name, api.PutSecretRequest{Value: v}); w.Code != http.StatusOK {
			t.Fatalf("secret %s: %d %s", name, w.Code, w.Body)
		}
	}
	return e
}

// insert puts JSON rows into db.table as the admin.
func (e *chEnv) insert(db, table string, rows ...map[string]any) {
	e.t.Helper()
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	for _, r := range rows {
		j, _ := json.Marshal(r)
		zw.Write(j)
		zw.Write([]byte("\n"))
	}
	zw.Close()
	if err := e.admin.Insert(context.Background(), db, table, b.Bytes()); err != nil {
		e.t.Fatalf("insert %s.%s: %v", db, table, err)
	}
}

func (e *chEnv) row(env api.Env, ago time.Duration, id int, extra map[string]any) map[string]any {
	m := map[string]any{"ts": e.clock.Add(-ago).Format("2006-01-02 15:04:05.000000"), "env": string(env), "host": e.host,
		"managed": true, "engine": "mysql", "source": "mysql_error", "row_id": id}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestLogSearchAPI(t *testing.T) {
	e := newCHEnv(t)
	ctx := context.Background()
	_ = e.st.SetUserRole(ctx, api.UserRole{User: "pview", Env: api.EnvProd, Role: api.RoleViewer})
	_ = e.st.SetUserRole(ctx, api.UserRole{User: "pop", Env: api.EnvProd, Role: api.RoleOperator})

	e.insert("dba_logs_prod", "logs",
		e.row(api.EnvProd, 10*time.Minute, 1, map[string]any{"level": "error", "component": "Server", "code": "MY-010926", "message": "Access denied for user 'bob'"}),
		e.row(api.EnvProd, 9*time.Minute, 2, map[string]any{"level": "info", "message": "ready for connections"}),
		e.row(api.EnvProd, 3*time.Hour, 3, map[string]any{"level": "error", "message": "old error"}))
	e.insert("dba_logs_dev", "logs", e.row(api.EnvDev, 5*time.Minute, 4, map[string]any{"level": "warning", "message": "dev warning"}))
	e.insert("dba_logs_prod", "slow_queries",
		e.row(api.EnvProd, 8*time.Minute, 5, map[string]any{"source": "mysql_slow", "fingerprint": uint64(18446744073709551000), "fp_text": "select * from t where id = ?",
			"query": "SELECT * FROM t WHERE id = 42", "duration_ms": 1500.0, "user": "app", "db": "shop"}),
		e.row(api.EnvProd, 7*time.Minute, 6, map[string]any{"source": "mysql_slow", "fingerprint": uint64(18446744073709551000), "fp_text": "select * from t where id = ?",
			"query": "SELECT * FROM t WHERE id = 7", "duration_ms": 500.0, "user": "app", "db": "shop"}))
	var fails []map[string]any
	for i := range 25 {
		fails = append(fails, e.row(api.EnvProd, time.Minute, 100+i, map[string]any{"source": "mysql_audit", "kind": "audit", "op": "FAILED_CONNECT",
			"user": fmt.Sprintf("u%d", i%6), "client": "10.9.9.9", "retcode": 1045}))
	}
	fails = append(fails, e.row(api.EnvProd, 2*time.Minute, 200, map[string]any{"source": "mysql_general", "kind": "general", "op": "Query",
		"user": "app", "query": "SELECT secret FROM t"}))
	e.insert("dba_logs_prod", "query_events", fails...)
	e.insert("dba_logs_prod", "change_events",
		e.row(api.EnvProd, 6*time.Minute, 300, map[string]any{"source": "mysql_binlog", "kind": "summary", "db": "shop", "object": "orders", "op": "insert", "rows": 120, "events": 3}),
		e.row(api.EnvProd, 6*time.Minute, 301, map[string]any{"source": "mysql_binlog", "kind": "summary", "db": "shop", "object": "items", "op": "update", "rows": 5, "events": 1}),
		e.row(api.EnvProd, 5*time.Minute, 302, map[string]any{"source": "mysql_binlog", "kind": "security", "category": "dcl", "op": "ddl",
			"statement": "CREATE USER 'x'@'%' IDENTIFIED BY '***'", "conn_id": 77}))

	h := "&host=" + e.host
	got := okDecode[api.LogQueryResult](t, e.as("root", "GET", "/v1/logs/search?since=-1h"+h, nil))
	if len(got.Logs) != 3 || got.Logs[0].Message != "dev warning" {
		t.Fatalf("search %+v", got.Logs)
	}
	got = okDecode[api.LogQueryResult](t, e.as("root", "GET", "/v1/logs/search?env=prod&level=error&q=ACCESS"+h, nil))
	if len(got.Logs) != 1 || got.Logs[0].Code != "MY-010926" {
		t.Fatalf("level and q: %+v", got.Logs)
	}
	if w := e.as("devop", "GET", "/v1/logs/search?env=prod"+h, nil); w.Code != http.StatusForbidden {
		t.Fatalf("devop on prod: %d", w.Code)
	}
	if got = okDecode[api.LogQueryResult](t, e.as("devop", "GET", "/v1/logs/search?since=-1h"+h, nil)); len(got.Logs) != 1 {
		t.Fatalf("devop sees dev only: %+v", got.Logs)
	}

	got = okDecode[api.LogQueryResult](t, e.as("pview", "GET", "/v1/logs/slow?since=-1h"+h, nil))
	if len(got.Slow) != 1 || got.Slow[0].Count != 2 || got.Slow[0].TotalMS != 2000 || got.Slow[0].Fingerprint != "18446744073709551000" ||
		got.Slow[0].Text == "" {
		t.Fatalf("slow groups %+v", got.Slow)
	}
	got = okDecode[api.LogQueryResult](t, e.as("pview", "GET", "/v1/logs/slow?fingerprint=18446744073709551000"+h, nil))
	if len(got.SlowRow) != 2 || got.SlowRow[0].Query != "" || !got.Hidden {
		t.Fatalf("viewer slow rows %+v", got)
	}
	got = okDecode[api.LogQueryResult](t, e.as("pop", "GET", "/v1/logs/slow?fingerprint=18446744073709551000"+h, nil))
	if len(got.SlowRow) != 2 || got.SlowRow[0].Query != "SELECT * FROM t WHERE id = 7" || got.Hidden {
		t.Fatalf("operator slow rows %+v", got)
	}
	_ = e.as("pop", "GET", "/v1/logs/changes?kind=security"+h, nil)
	views, _ := e.st.ListAudit(ctx, store.AuditFilter{Action: "log.view"})
	if len(views) != 1 || views[0].Actor != "pop" || views[0].Target != e.host {
		t.Fatalf("log.view once a day: %+v", views)
	}

	got = okDecode[api.LogQueryResult](t, e.as("pview", "GET", "/v1/logs/queries?op=FAILED_CONNECT&group=client"+h, nil))
	if len(got.Groups) != 1 || got.Groups[0].Key != "10.9.9.9" || got.Groups[0].Count != 25 || got.Groups[0].Users != 6 {
		t.Fatalf("groups %+v", got.Groups)
	}
	got = okDecode[api.LogQueryResult](t, e.as("pview", "GET", "/v1/logs/queries?kind=general"+h, nil))
	if len(got.Queries) != 1 || got.Queries[0].Query != "" || !got.Hidden {
		t.Fatalf("viewer general %+v", got)
	}
	got = okDecode[api.LogQueryResult](t, e.as("pview", "GET", "/v1/logs/changes?view=graph"+h, nil))
	if len(got.Changes) != 2 || got.Changes[0].Rows+got.Changes[1].Rows != 125 {
		t.Fatalf("graph %+v", got.Changes)
	}
	got = okDecode[api.LogQueryResult](t, e.as("pview", "GET", "/v1/logs/changes?kind=security"+h, nil))
	if len(got.Changes) != 1 || got.Changes[0].Statement != "" || got.Changes[0].ConnID != 77 || !got.Hidden {
		t.Fatalf("viewer security %+v", got)
	}
	if w := e.as("root", "GET", "/v1/logs/search?since=yesterday", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("bad since: %d", w.Code)
	}

	// the 로그 pages, through the web as the API's callers
	hd, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	cookies := map[string]*http.Cookie{}
	for _, u := range []string{"pview", "pop"} {
		if err := e.st.CreateWebUser(ctx, store.WebUser{User: u, PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
			t.Fatal(err)
		}
		cookies[u], _ = e.s.testSessionFor(t, u, "full")
	}
	page := func(user, path string, want ...string) string {
		t.Helper()
		w := call(hd, "GET", path, cookies[user], nil)
		body := w.Body.String()
		if w.Code != 200 {
			t.Fatalf("%s %s: %d %.500s", user, path, w.Code, body)
		}
		if i := strings.Index(body, `<p class="err">`); i >= 0 {
			t.Fatalf("%s %s: error shown: %.300s", user, path, body[i:])
		}
		for _, s := range want {
			if !strings.Contains(body, s) {
				t.Fatalf("%s %s: no %q", user, path, s)
			}
		}
		return body
	}
	hq := "&host=" + e.host
	page("pview", "/logs?tab=search"+hq, `href="/logs"`, "Access denied for user", "ready for connections")
	page("pview", "/logs?tab=slow&period=-1h"+hq, "select * from t where id = ?")
	b := page("pview", "/logs?tab=slow&fingerprint=18446744073709551000"+hq, "(원문 숨김)", "prod operator 이상만")
	if strings.Contains(b, "id = 42") {
		t.Fatal("a prod viewer sees a slow query body")
	}
	page("pop", "/logs?tab=slow&fingerprint=18446744073709551000"+hq, "SELECT * FROM t WHERE id = 42")
	page("pview", "/logs?tab=queries&op=FAILED_CONNECT&group=client"+hq, "10.9.9.9", "접속 주소")
	page("pview", "/logs?tab=changes"+hq, `class="chart tall"`, "shop.orders", "dcl")
	page("pop", "/logs?tab=changes&kind=security"+hq, "CREATE USER")

	// login-failure surge: 25 failures in prod (warning → critical in prod), six users from one address
	e.s.cfg.Log.AuthFail.Window = 5 * 60 * 1e9
	if err := e.s.authFailPass(ctx); err != nil {
		t.Fatal(err)
	}
	alerts := e.rec.events()
	var mine []notify.Event
	for _, a := range alerts {
		if strings.Contains(a.Text, e.host) {
			mine = append(mine, a)
		}
	}
	if len(mine) != 1 || mine[0].Severity != notify.Critical || !strings.Contains(mine[0].Text, "25 failures") ||
		!strings.Contains(mine[0].Text, "10.9.9.9 25") {
		t.Fatalf("auth alert %+v", mine)
	}
	if err := e.s.authFailPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countHost(e.rec.events(), e.host); n != 1 {
		t.Fatalf("repeat within 30m: %d alerts", n)
	}
	// an exception for the address leaves nothing to alert on
	w := e.as("pop", "POST", "/v1/log-auth-exceptions", api.LogAuthExceptionRequest{Env: api.EnvProd, Host: e.host, Client: "10.9.9.9", Expires: "7d"})
	if w.Code != http.StatusCreated {
		t.Fatalf("exception: %d %s", w.Code, w.Body)
	}
	if w := e.as("pview", "POST", "/v1/log-auth-exceptions", api.LogAuthExceptionRequest{Env: api.EnvProd, User: "x", Expires: "7d"}); w.Code != http.StatusForbidden {
		t.Fatalf("viewer adds exception: %d", w.Code)
	}
	if w := e.as("pop", "POST", "/v1/log-auth-exceptions", api.LogAuthExceptionRequest{Env: api.EnvProd, User: "x", Expires: "365d"}); w.Code != http.StatusBadRequest {
		t.Fatalf("too long: %d", w.Code)
	}
	if w := e.as("pop", "POST", "/v1/log-auth-exceptions", api.LogAuthExceptionRequest{Env: api.EnvProd, Expires: "1d"}); w.Code != http.StatusBadRequest {
		t.Fatalf("no user or client: %d", w.Code)
	}
	e.s.authFail.alerted = nil
	if err := e.s.authFailPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countHost(e.rec.events(), e.host); n != 1 {
		t.Fatalf("excepted failures alerted: %d", n)
	}
	list := okDecode[[]api.LogAuthException](t, e.as("pview", "GET", "/v1/log-auth-exceptions", nil))
	if len(list) != 1 || list[0].Client != "10.9.9.9" {
		t.Fatalf("list %+v", list)
	}
	if w := e.as("pop", "DELETE", fmt.Sprintf("/v1/log-auth-exceptions/%d", list[0].ID), nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete %d", w.Code)
	}
	if aud, _ := e.st.ListAudit(ctx, store.AuditFilter{Action: "log.auth_exception"}); len(aud) != 2 {
		t.Fatalf("audit %+v", aud)
	}
}

func okDecode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	return decode[T](t, w)
}

func countHost(evs []notify.Event, host string) int {
	n := 0
	for _, a := range evs {
		if strings.Contains(a.Text, host) {
			n++
		}
	}
	return n
}

func TestLogExport(t *testing.T) {
	e := newCHEnv(t)
	ctx := context.Background()
	jobID := "j-" + e.host
	if err := e.st.CreateJob(ctx, api.Job{ID: jobID, Type: "backup", AgentID: e.prod.ID, Hostname: e.host, Env: api.EnvProd,
		State: api.JobPending, CreatedBy: "alice", CreatedAt: e.clock}); err != nil {
		t.Fatal(err)
	}
	_ = e.st.AppendJobEvent(ctx, jobID, api.JobEvent{State: api.JobRunning, Time: e.clock})
	_ = e.st.AppendJobEvent(ctx, jobID, api.JobEvent{State: api.JobSucceeded, Message: "done", Time: e.clock.Add(time.Second)})
	_ = e.st.AppendAudit(ctx, store.AuditEntry{Time: e.clock, Actor: "alice", Action: "job.create", Target: e.host, Env: api.EnvProd})
	e.s.log = slog.New(controllerLogHandler{Handler: e.s.log.Handler(), s: e.s})
	e.s.alert("", notify.Info, "global note %s", e.host)
	e.s.log.Warn("export test warning", "host", e.host)

	if err := e.s.logExportPass(ctx); err != nil {
		t.Fatal(err)
	}
	count := func(db, cond string) string {
		b, err := e.admin.Query(ctx, "SELECT count() FROM "+db+".events FINAL WHERE "+cond, map[string]string{"h": e.host, "j": jobID})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	if n := count("dba_logs_prod", "kind = 'job' AND ref = {j:String}"); n != "2" {
		t.Fatalf("job events %s", n)
	}
	if n := count("dba_logs_prod", "kind = 'audit' AND ref = {h:String} AND actor = 'alice'"); n != "1" {
		t.Fatalf("audit %s", n)
	}
	if n := count("dba_logs_global", "kind = 'alert' AND positionCaseInsensitive(text, {h:String}) > 0"); n != "1" {
		t.Fatalf("global alert %s", n)
	}
	if n := count("dba_logs_global", "kind = 'controller_log' AND attrs['host'] = {h:String}"); n != "1" {
		t.Fatalf("controller log %s", n)
	}
	// a second pass sends only what is new; the overlap of time kinds merges by row_id
	pos, _ := e.st.GetLogExportCursor(ctx, api.LogEventJob)
	_ = e.st.AppendJobEvent(ctx, jobID, api.JobEvent{State: api.JobSucceeded, Message: "again", Time: e.clock.Add(2 * time.Second)})
	if err := e.s.logExportPass(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count("dba_logs_prod", "kind = 'job' AND ref = {j:String}"); n != "3" {
		t.Fatalf("job events after a second pass %s (cursor was %s)", n, pos)
	}
	// another controller does not export while the lease is held
	ok, _ := e.st.ClaimLogExport(ctx, "other", e.clock, exportLease)
	if ok {
		t.Fatal("lease taken by another controller")
	}
}

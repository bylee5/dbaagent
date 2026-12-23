package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/logparse"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
)

func remoteBatch(t *testing.T, env api.Env, host, src string) []byte {
	t.Helper()
	b := logparse.NewBatch(logparse.TableLogs)
	_ = b.Add(&logparse.LogRow{Meta: logparse.Meta{TS: logparse.Time{Time: time.Now()}, Env: string(env), Host: host,
		Engine: "mysql", Source: src, RowID: 1}, Message: "m"})
	return b.Bytes()
}

func TestLogRemoteSources(t *testing.T) {
	e := newLogEnv(t)
	ctx := context.Background()
	coll := api.Agent{ID: "a-coll", Hostname: "ctl-01", Env: api.EnvProd, EnrolledAt: e.clock}
	_ = e.st.UpsertAgent(ctx, coll)

	// a collector is named by a prod admin
	if w := e.as("op", "PUT", "/v1/log-collector", api.LogCollector{Hostname: "ctl-01"}); w.Code != http.StatusForbidden {
		t.Fatalf("op sets collector: %d", w.Code)
	}
	if w := e.as("admin", "PUT", "/v1/log-collector", api.LogCollector{Hostname: "nope"}); w.Code != http.StatusNotFound {
		t.Fatalf("unknown collector: %d", w.Code)
	}
	if w := e.as("admin", "PUT", "/v1/log-collector", api.LogCollector{Hostname: "ctl-01"}); w.Code != http.StatusOK {
		t.Fatalf("set collector: %d %s", w.Code, w.Body)
	}

	rds := api.LogSource{Env: api.EnvProd, Kind: api.LogKindRDS, Location: api.LogLocation{Region: "ap-northeast-2",
		MSSQLAuditUser: "audit_ro"}, SkipManaged: true, Enabled: true}
	if w := e.as("admin", "PUT", "/v1/log-sources/rds-prod", rds); w.Code != http.StatusForbidden {
		t.Fatalf("rds needs admin of every env: %d", w.Code)
	}
	got := decode[api.LogSource](t, e.as("root", "PUT", "/v1/log-sources/rds-prod", rds))
	if got.CollectorID != "a-coll" || got.Collector != "ctl-01" || got.UpdatedBy != "root" {
		t.Fatalf("rds %+v", got)
	}
	cw := api.LogSource{Env: api.EnvDev, Kind: api.LogKindCloudWatch, Location: api.LogLocation{Region: "r", Groups: []string{"/x"}},
		Format: "text", HostFrom: `^(?P<host>.*)$`, Enabled: true, Collector: "ctl-01"}
	if w := e.as("devop", "PUT", "/v1/log-sources/cw-dev", cw); w.Code != http.StatusForbidden {
		t.Fatalf("operator: %d", w.Code)
	}
	if w := e.as("admin", "PUT", "/v1/log-sources/cw-dev", cw); w.Code != http.StatusOK {
		t.Fatalf("cw: %d %s", w.Code, w.Body)
	}
	bad := cw
	bad.HostFrom = "no-group"
	if w := e.as("admin", "PUT", "/v1/log-sources/cw-dev", bad); w.Code != http.StatusBadRequest {
		t.Fatalf("bad host_from: %d", w.Code)
	}
	if l := decode[[]api.LogSource](t, e.as("devop", "GET", "/v1/log-sources", nil)); len(l) != 1 || l[0].Name != "cw-dev" {
		t.Fatalf("devop sees %+v", l)
	}

	// log_source_check (7.4): the same roles as saving; a job on the collector, never in the generic route
	if w := e.as("admin", "POST", "/v1/log-sources/rds-prod/check", rds); w.Code != http.StatusForbidden {
		t.Fatalf("check by admin of one env: %d", w.Code)
	}
	j := decode[api.Job](t, e.as("root", "POST", "/v1/log-sources/rds-new/check", rds))
	if j.Type != api.JobLogSourceCheck || j.AgentID != "a-coll" {
		t.Fatalf("check job %+v", j)
	}
	var cp api.LogSourceCheckParams
	if err := json.Unmarshal(j.Params, &cp); err != nil || cp.Source.Name != "rds-new" || cp.Source.CollectorID != "a-coll" {
		t.Fatalf("check params %s %v", j.Params, err)
	}
	if w := e.as("root", "POST", "/v1/jobs", api.CreateJobRequest{Hostname: "ctl-01", Type: api.JobLogSourceCheck, Params: j.Params}); w.Code != http.StatusBadRequest {
		t.Fatalf("generic job route made a check: %d", w.Code)
	}

	// host map: operator; a server with dba-agent is refused
	if w := e.as("op", "PUT", "/v1/log-host-map/db-prod-01", api.LogHostMap{Env: api.EnvProd, Engine: "mysql"}); w.Code != http.StatusConflict {
		t.Fatalf("managed host: %d", w.Code)
	}
	if w := e.as("devop", "PUT", "/v1/log-host-map/win-db-01", api.LogHostMap{Env: api.EnvProd, Engine: "mssql"}); w.Code != http.StatusForbidden {
		t.Fatalf("devop maps prod: %d", w.Code)
	}
	if w := e.as("op", "PUT", "/v1/log-host-map/win-db-01", api.LogHostMap{Env: api.EnvProd, Engine: "mssql", Encoding: "utf-16le"}); w.Code != http.StatusOK {
		t.Fatalf("map: %d %s", w.Code, w.Body)
	}

	// secrets: the collector's ingest password and the MSSQL audit login
	_ = e.as("root", "PUT", "/v1/log/secrets/clickhouse.ingest.collector", api.PutSecretRequest{Value: "collector-pw"})
	if w := e.as("root", "PUT", "/v1/log/secrets/mssql.rds-prod", api.PutSecretRequest{Value: "mssql-audit-pw"}); w.Code != http.StatusOK {
		t.Fatalf("mssql secret: %d %s", w.Code, w.Body)
	}
	if w := e.as("root", "PUT", "/v1/log/secrets/mssql.cw-dev", api.PutSecretRequest{Value: "mssql-audit-pw"}); w.Code != http.StatusNotFound {
		t.Fatalf("mssql secret of a non-rds source: %d", w.Code)
	}

	// the collector's plan: its sources, positions, managed servers, host map, secrets
	_ = e.st.PutLogCursors(ctx, []api.LogCursor{{Source: "rds:rds-prod/shop-1/error", AgentID: "a-old", Cursor: json.RawMessage(`{"ts":5}`), UpdatedAt: e.clock}})
	plan := decode[api.LogPlan](t, e.asAgent(coll, "GET", "/v1/agents/a-coll/log-plan", nil))
	rp := plan.Remote
	if rp == nil || len(rp.Sources) != 2 || plan.Sink.Kind != api.LogSinkDirect || plan.Sink.User != "ingest_collector" ||
		plan.Sink.Password != "collector-pw" || rp.DatabasePrefix != "dba_logs" || rp.Secrets["rds-prod"] != "mssql-audit-pw" ||
		string(rp.Cursors["rds:rds-prod/shop-1/error"]) != `{"ts":5}` || len(rp.HostMap) != 1 || len(rp.Managed) != 3 {
		t.Fatalf("collector plan %+v %+v", plan, rp)
	}
	for _, m := range rp.Managed {
		if m.Hostname == "db-prod-01" && (len(m.Engines) != 1 || m.Engines[0] != "mysql") {
			t.Fatalf("managed %+v", m)
		}
	}
	if p := decode[api.LogPlan](t, e.asAgent(e.dev, "GET", "/v1/agents/a-dev/log-plan", nil)); p.Remote != nil {
		t.Fatal("a DB server got a remote plan")
	}

	// status: remote streams of its own sources are kept with their positions; others dropped
	rep := api.LogStatusReport{Sources: []api.LogSourceStatus{
		{Source: "rds:rds-prod/shop-1/error", State: api.LogStateOK, Cursor: json.RawMessage(`{"ts":9}`)},
		{Source: "rds:rds-prod/shop-1/audit", State: api.LogStateAbsent},
		{Source: "ec2:gone/h/error", State: api.LogStateOK, Cursor: json.RawMessage(`{"ts":1}`)},
	}}
	if w := e.asAgent(coll, "POST", "/v1/agents/a-coll/log-status", rep); w.Code != http.StatusNoContent {
		t.Fatalf("status %d %s", w.Code, w.Body)
	}
	cs, _ := e.st.ListLogCursors(ctx, "")
	if len(cs) != 1 || string(cs[0].Cursor) != `{"ts":9}` || cs[0].AgentID != "a-coll" {
		t.Fatalf("cursors %+v", cs)
	}
	if l, _ := e.st.ListLogStatus(ctx, "ctl-01"); len(l) != 2 {
		t.Fatalf("status rows %+v", l)
	}
	// another agent cannot write a position of rds-prod
	_ = e.asAgent(e.dev, "POST", "/v1/agents/a-dev/log-status", api.LogStatusReport{Sources: []api.LogSourceStatus{
		{Source: "rds:rds-prod/shop-1/error", State: api.LogStateOK, Cursor: json.RawMessage(`{"ts":0}`)}}})
	if cs, _ := e.st.ListLogCursors(ctx, ""); string(cs[0].Cursor) != `{"ts":9}` {
		t.Fatalf("cursor overwritten by another agent %+v", cs)
	}

	// relay: remote rows only from the collector; cw-dev rows must be dev; one env per batch
	_ = e.as("root", "PUT", "/v1/log/secrets/clickhouse.relay", api.PutSecretRequest{Value: "relay-pw-1"})
	if w := e.post(coll, "logs", remoteBatch(t, api.EnvStg, "shop-1", "rds:rds-prod/error")); w.Code != http.StatusOK {
		t.Fatalf("collector rds row: %d %s", w.Code, w.Body)
	}
	if q := e.ch.queries[len(e.ch.queries)-1]; !strings.Contains(q, "dba_logs_stg.logs") {
		t.Fatalf("insert %q", q)
	}
	for name, c := range map[string]struct {
		a    api.Agent
		body []byte
	}{
		"not collector": {e.dev, remoteBatch(t, api.EnvDev, "x", "rds:rds-prod/error")},
		"cw env":        {coll, remoteBatch(t, api.EnvProd, "x", "cw:cw-dev/x")},
		"unknown":       {coll, remoteBatch(t, api.EnvProd, "x", "s3:nope")},
	} {
		if w := e.post(c.a, "logs", c.body); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}

	// hand-over: the new collector gets the position
	coll2 := api.Agent{ID: "a-coll2", Hostname: "ctl-02", Env: api.EnvProd, EnrolledAt: e.clock}
	_ = e.st.UpsertAgent(ctx, coll2)
	_ = e.as("admin", "PUT", "/v1/log-collector", api.LogCollector{Hostname: "ctl-02"})
	rds.Collector = "ctl-02"
	if w := e.as("root", "PUT", "/v1/log-sources/rds-prod", rds); w.Code != http.StatusOK {
		t.Fatalf("hand over: %d %s", w.Code, w.Body)
	}
	p2 := decode[api.LogPlan](t, e.asAgent(coll2, "GET", "/v1/agents/a-coll2/log-plan", nil))
	if p2.Remote == nil || len(p2.Remote.Sources) != 1 || string(p2.Remote.Cursors["rds:rds-prod/shop-1/error"]) != `{"ts":9}` {
		t.Fatalf("new collector plan %+v", p2.Remote)
	}

	// delete drops the positions
	if w := e.as("root", "DELETE", "/v1/log-sources/rds-prod", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d", w.Code)
	}
	if cs, _ := e.st.ListLogCursors(ctx, ""); len(cs) != 0 {
		t.Fatalf("cursors left %+v", cs)
	}
	audits, _ := e.st.ListAudit(ctx, store.AuditFilter{})
	acts := map[string]bool{}
	for _, a := range audits {
		acts[a.Action] = true
	}
	for _, want := range []string{"log.collector", "log.source", "log.map", "log.source_delete"} {
		if !acts[want] {
			t.Errorf("no audit %s", want)
		}
	}
}

func TestLogObjectRetention(t *testing.T) {
	e := newLogEnv(t)
	ctx := context.Background()
	srv := s3test.New(t)
	e.s.SetBucket(srv.Store(t, "bk"))
	old, fresh := e.clock.Add(-40*24*time.Hour), e.clock.Add(-time.Hour)
	p := "backups/prod/h1/logs/mysql_slow/2026/"
	srv.Put("bk", p+"11/01/a.gz", []byte("x"), old)                                    // read, old: deleted
	srv.Put("bk", p+"11/02/b.gz", []byte("x"), old)                                    // read (in done), old: deleted
	srv.Put("bk", p+"12/20/c.gz", []byte("x"), old)                                    // after the position: kept
	srv.Put("bk", p+"11/01/z.gz", []byte("x"), fresh)                                  // new: kept
	srv.Put("bk", "backups/prod/h2/logs/mysql_slow/2026/11/01/a.gz", []byte("x"), old) // no source read it: kept
	srv.Put("bk", "backups/prod/h1/mysql/full/x", []byte("x"), old)                    // a backup: never touched
	_ = e.st.PutLogSource(ctx, api.LogSource{Name: "up", Env: api.EnvProd, Kind: api.LogKindUpload, UpdatedBy: "x", UpdatedAt: e.clock})
	_ = e.st.PutLogCursors(ctx, []api.LogCursor{{Source: "upload:up/prod/h1/mysql_slow", AgentID: "a", UpdatedAt: e.clock,
		Cursor: json.RawMessage(`{"last":"` + p + `11/01/z.gz","done":{"` + p + `11/02/b.gz":"e"}}`)}})
	n, err := e.s.LogObjectRetention(ctx)
	if err != nil || n != 2 {
		t.Fatalf("deleted %d %v", n, err)
	}
	if got := srv.Keys("bk", ""); len(got) != 4 {
		t.Fatalf("left %v", got)
	}
}

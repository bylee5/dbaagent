package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/vault"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// fakeCH stands in for ClickHouse: it records inserts and answers with status.
type fakeCH struct {
	mu      sync.Mutex
	status  int
	code    string
	queries []string
	users   []string
	rows    int
}

func (f *fakeCH) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, r.URL.Query().Get("query"))
	f.users = append(f.users, r.Header.Get("X-ClickHouse-User")+":"+r.Header.Get("X-ClickHouse-Key"))
	if f.status != 0 && f.status != http.StatusOK {
		w.Header().Set("X-ClickHouse-Exception-Code", f.code)
		http.Error(w, "Code: "+f.code+". DB::Exception: test", f.status)
		return
	}
	zr, err := gzip.NewReader(r.Body)
	if err != nil {
		http.Error(w, "not gzip", 400)
		return
	}
	b, _ := io.ReadAll(zr)
	f.rows += bytes.Count(b, []byte("\n"))
}

type logEnv struct {
	*diagEnv
	ch    *fakeCH
	chSrv *httptest.Server
}

func newLogEnv(t *testing.T) *logEnv {
	e := &logEnv{diagEnv: newDiagEnv(t), ch: &fakeCH{}}
	e.chSrv = httptest.NewServer(e.ch)
	t.Cleanup(e.chSrv.Close)
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	e.s.vault = v
	e.s.cfg.Log.ClickHouseURL = e.chSrv.URL
	_ = e.st.SetUserRole(context.Background(), api.UserRole{User: "root", Env: api.EnvStg, Role: api.RoleAdmin})
	for _, env := range []api.Env{api.EnvProd, api.EnvDev} {
		_ = e.st.SetUserRole(context.Background(), api.UserRole{User: "root", Env: env, Role: api.RoleAdmin})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/agents/{id}/log-plan", e.s.handleAgentLogPlan)
	mux.HandleFunc("POST /v1/agents/{id}/log-status", e.s.handleAgentLogStatus)
	mux.HandleFunc("POST /v1/agents/{id}/logs/{table}", e.s.handleAgentLogs)
	e.agent = mux
	return e
}

// batch is a gzip body of n logs rows of a, from source src.
func logBatch(t *testing.T, a api.Agent, src string, n int) []byte {
	t.Helper()
	b := logparse.NewBatch(logparse.TableLogs)
	for i := 0; i < n; i++ {
		r := &logparse.LogRow{Meta: logparse.Meta{TS: logparse.Time{Time: time.Now()}, Env: string(a.Env), Host: a.Hostname,
			Engine: "mysql", Source: src, RowID: uint64(i + 1)}, Level: "info", Message: "m" + strconv.Itoa(i)}
		if err := b.Add(r); err != nil {
			t.Fatal(err)
		}
	}
	return b.Bytes()
}

func (e *logEnv) post(a api.Agent, table string, body []byte) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/v1/agents/"+a.ID+"/logs/"+table, bytes.NewReader(body))
	r = r.WithContext(context.WithValue(r.Context(), agentCtxKey{}, a))
	w := httptest.NewRecorder()
	e.agent.ServeHTTP(w, r)
	return w
}

func TestLogPolicies(t *testing.T) {
	e := newLogEnv(t)
	list := decode[[]api.LogPolicy](t, e.as("viewer", "GET", "/v1/log-policies", nil))
	if len(list) != 2 || list[0].Hostname != "db-prod-01" || list[0].Enabled || !list[0].Builtin {
		t.Fatalf("list %+v", list)
	}
	p := api.LogPolicy{Enabled: true, Sources: []string{api.LogSrcMySQLError, api.LogSrcMySQLSlow}, BackfillHours: 1}
	if w := e.as("devop", "PUT", "/v1/log-policies/db-prod-01", p); w.Code != http.StatusNotFound { // cannot even see prod
		t.Fatalf("devop on prod: %d", w.Code)
	}
	bad := p
	bad.Sources = []string{"nope"}
	if w := e.as("op", "PUT", "/v1/log-policies/db-prod-01", bad); w.Code != http.StatusBadRequest {
		t.Fatalf("bad source: %d", w.Code)
	}
	if w := e.as("op", "PUT", "/v1/log-policies/db-nope", p); w.Code != http.StatusNotFound {
		t.Fatalf("unknown host: %d", w.Code)
	}
	got := decode[api.LogPolicy](t, e.as("op", "PUT", "/v1/log-policies/db-prod-01", p))
	if !got.Enabled || got.UpdatedBy != "op" || got.Env != api.EnvProd || got.Builtin {
		t.Fatalf("put %+v", got)
	}
	if g := decode[api.LogPolicy](t, e.as("viewer", "GET", "/v1/log-policies/db-prod-01", nil)); len(g.Sources) != 2 {
		t.Fatalf("get %+v", g)
	}
	audits, _ := e.st.ListAudit(context.Background(), store.AuditFilter{})
	if len(audits) == 0 || audits[0].Action != "log.policy" {
		t.Fatalf("audit %+v", audits)
	}
}

func TestLogPlanAndSecrets(t *testing.T) {
	e := newLogEnv(t)
	ctx := context.Background()
	plan := decode[api.LogPlan](t, e.asAgent(e.dev, "GET", "/v1/agents/a-dev/log-plan", nil))
	if plan.Enabled {
		t.Fatalf("no policy: %+v", plan)
	}
	p := api.DefaultLogPolicy(api.EnvDev, "db-dev-01")
	p.Enabled, p.Builtin, p.UpdatedBy, p.UpdatedAt = true, false, "op", e.clock
	_ = e.st.PutLogPolicy(ctx, p)
	plan = decode[api.LogPlan](t, e.asAgent(e.dev, "GET", "/v1/agents/a-dev/log-plan", nil))
	if !plan.Enabled || plan.Sink.Kind != api.LogSinkRelay || plan.Sink.Password != "" || len(plan.Sources) != len(api.LogLocalSources) {
		t.Fatalf("relay plan %+v", plan)
	}
	e.s.cfg.Log.SinkEnv = map[string]string{"dev": "direct"}
	plan = decode[api.LogPlan](t, e.asAgent(e.dev, "GET", "/v1/agents/a-dev/log-plan", nil))
	if plan.Sink.Kind != api.LogSinkDirect || plan.Sink.Database != "dba_logs_dev" || plan.Sink.User != "ingest_dev" ||
		plan.Sink.Password != "" || !strings.Contains(plan.Sink.Note, "clickhouse.ingest.dev") {
		t.Fatalf("direct without password %+v", plan)
	}
	pw := api.PutSecretRequest{Value: "ingest-dev-pw"}
	if w := e.as("devop", "PUT", "/v1/log/secrets/clickhouse.ingest.dev", pw); w.Code != http.StatusForbidden {
		t.Fatalf("operator set: %d", w.Code)
	}
	if w := e.as("admin", "PUT", "/v1/log/secrets/clickhouse.relay", pw); w.Code != http.StatusForbidden {
		t.Fatalf("relay needs every env: %d", w.Code)
	}
	if w := e.as("admin", "PUT", "/v1/log/secrets/clickhouse.nope", pw); w.Code != http.StatusNotFound {
		t.Fatalf("unknown name: %d", w.Code)
	}
	st := decode[[]api.LogSecretStatus](t, e.as("admin", "PUT", "/v1/log/secrets/clickhouse.ingest.dev", pw))
	for _, s := range st {
		if s.Name == "clickhouse.ingest.dev" && (!s.Set || s.Version != 1) {
			t.Fatalf("status %+v", st)
		}
	}
	if strings.Contains(e.as("viewer", "GET", "/v1/log/secrets", nil).Body.String(), "ingest-dev-pw") {
		t.Fatal("password listed")
	}
	plan = decode[api.LogPlan](t, e.asAgent(e.dev, "GET", "/v1/agents/a-dev/log-plan", nil))
	if plan.Sink.Password != "ingest-dev-pw" || plan.Sink.Note != "" {
		t.Fatalf("direct plan %+v", plan)
	}
	// prod stays on relay; a server without the policy gets nothing
	if plan := decode[api.LogPlan](t, e.asAgent(e.prod, "GET", "/v1/agents/a-prod/log-plan", nil)); plan.Enabled {
		t.Fatalf("prod %+v", plan)
	}
	e.s.cfg.Log.ClickHouseURL = ""
	if plan := decode[api.LogPlan](t, e.asAgent(e.dev, "GET", "/v1/agents/a-dev/log-plan", nil)); plan.Enabled {
		t.Fatalf("log off %+v", plan)
	}
}

func TestLogStatus(t *testing.T) {
	e := newLogEnv(t)
	last := e.clock.Add(-time.Minute)
	rep := api.LogStatusReport{Sources: []api.LogSourceStatus{
		{Source: api.LogSrcMySQLError, State: api.LogStateOK, File: "/data/mysql/logs/error.log", LastSentAt: &last, Lines: 9},
		{Source: api.LogSrcMySQLGeneral, State: api.LogStateWaiting, Error: strings.Repeat("x", 2000)},
	}}
	if w := e.asAgent(e.dev, "POST", "/v1/agents/a-dev/log-status", rep); w.Code != http.StatusNoContent {
		t.Fatalf("report %d %s", w.Code, w.Body)
	}
	for _, bad := range []api.LogSourceStatus{{Source: "nope", State: api.LogStateOK}, {Source: api.LogSrcMongod, State: "weird"}} {
		if w := e.asAgent(e.dev, "POST", "/v1/agents/a-dev/log-status", api.LogStatusReport{Sources: []api.LogSourceStatus{bad}}); w.Code != http.StatusBadRequest {
			t.Fatalf("bad %+v: %d", bad, w.Code)
		}
	}
	list := decode[[]api.LogStatus](t, e.as("viewer", "GET", "/v1/log-status", nil))
	if len(list) != 2 || list[0].Hostname != "db-dev-01" || len(list[1].Error) != 1000 || list[0].AgentID != "a-dev" {
		t.Fatalf("list %+v", list)
	}
	if list := decode[[]api.LogStatus](t, e.as("nobody", "GET", "/v1/log-status", nil)); len(list) != 0 {
		t.Fatalf("no role sees %+v", list)
	}
}

func TestLogRelay(t *testing.T) {
	e := newLogEnv(t)
	ctx := context.Background()
	body := logBatch(t, e.dev, api.LogSrcMySQLError, 3)

	// no relay password yet: 503, the agent waits
	if w := e.post(e.dev, "logs", body); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "clickhouse.relay") {
		t.Fatalf("no password: %d %s", w.Code, w.Body)
	}
	if w := e.as("root", "PUT", "/v1/log/secrets/clickhouse.relay", api.PutSecretRequest{Value: "relay-pw-1"}); w.Code != http.StatusOK {
		t.Fatalf("set relay: %d %s", w.Code, w.Body)
	}
	w := e.post(e.dev, "logs", body)
	if w.Code != http.StatusOK || decode[api.LogRelayResult](t, w).Rows != 3 {
		t.Fatalf("relay: %d %s", w.Code, w.Body)
	}
	if e.ch.rows != 3 || e.ch.queries[0] != "INSERT INTO dba_logs_dev.logs FORMAT JSONEachRow" || e.ch.users[0] != "relay:relay-pw-1" {
		t.Fatalf("ch %+v", e.ch)
	}

	// rows of another server, env or a remote source are refused
	other := api.Agent{ID: "x", Hostname: "db-dev-02", Env: api.EnvDev}
	for name, b := range map[string][]byte{
		"host":   logBatch(t, other, api.LogSrcMySQLError, 1),
		"env":    logBatch(t, api.Agent{Hostname: "db-dev-01", Env: api.EnvProd}, api.LogSrcMySQLError, 1),
		"source": logBatch(t, e.dev, "cw:rds-x", 1),
	} {
		if w := e.post(e.dev, "logs", b); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	for name, c := range map[string]struct {
		table string
		body  []byte
		code  int
	}{
		"table":    {"events", body, http.StatusNotFound},
		"gzip":     {"logs", []byte("plain"), http.StatusBadRequest},
		"empty":    {"logs", logBatch(t, e.dev, api.LogSrcMySQLError, 0), http.StatusBadRequest},
		"toolarge": {"logs", make([]byte, api.LogMaxBatch+1), http.StatusRequestEntityTooLarge},
	} {
		if w := e.post(e.dev, c.table, c.body); w.Code != c.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}

	// ClickHouse errors: a schema error stops the source, an overload is retried
	e.ch.status, e.ch.code = http.StatusNotFound, "60"
	if w := e.post(e.dev, "logs", body); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("permanent: %d", w.Code)
	}
	e.ch.status, e.ch.code = http.StatusServiceUnavailable, "202"
	if w := e.post(e.dev, "logs", body); w.Code != http.StatusBadGateway || w.Header().Get("Retry-After") == "" {
		t.Fatalf("retry: %d", w.Code)
	}
	e.ch.status = 0

	// full: 503 with Retry-After
	e.s.cfg.Log.Relay.MaxInflight = 1
	e.s.relay.sem = nil
	if !e.s.relayAcquire(10) {
		t.Fatal("acquire")
	}
	if w := e.post(e.dev, "logs", body); w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("busy: %d", w.Code)
	}
	e.s.relayRelease(10)
	if w := e.post(e.dev, "logs", body); w.Code != http.StatusOK {
		t.Fatalf("after release: %d", w.Code)
	}
	if e.s.relay.batches.Load() != 2 || e.s.relay.busy.Load() != 1 {
		t.Fatalf("counters %d %d", e.s.relay.batches.Load(), e.s.relay.busy.Load())
	}
	_ = ctx
}

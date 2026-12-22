package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

type recNotifier struct {
	mu  sync.Mutex
	evs []notify.Event
}

func (r *recNotifier) Notify(e notify.Event) { r.mu.Lock(); r.evs = append(r.evs, e); r.mu.Unlock() }
func (r *recNotifier) events() []notify.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]notify.Event(nil), r.evs...)
}

type diagEnv struct {
	t     *testing.T
	s     *Server
	st    *store.Mem
	clock time.Time
	rec   *recNotifier
	prod  api.Agent
	dev   api.Agent
	agent http.Handler
}

func newDiagEnv(t *testing.T) *diagEnv {
	e := &diagEnv{t: t, st: store.NewMem(), clock: time.Date(2026, 12, 22, 1, 0, 0, 0, time.UTC), rec: &recNotifier{}}
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	e.s = &Server{cfg: cfg, store: e.st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return e.clock }, notify: newNotifier(), alerts: e.rec}
	e.prod = api.Agent{ID: "a-prod", Hostname: "db-prod-01", Env: api.EnvProd, EnrolledAt: e.clock,
		Inventory: &api.Inventory{Instances: []api.Instance{{Engine: api.EngineMySQL}}}}
	e.dev = api.Agent{ID: "a-dev", Hostname: "db-dev-01", Env: api.EnvDev, EnrolledAt: e.clock}
	for _, a := range []api.Agent{e.prod, e.dev} {
		if err := e.st.UpsertAgent(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.st.SetInventory(context.Background(), e.prod.ID, *e.prod.Inventory, e.clock); err != nil {
		t.Fatal(err)
	}
	roles := map[string]map[api.Env]api.Role{
		"viewer": {api.EnvProd: api.RoleViewer, api.EnvDev: api.RoleViewer},
		"op":     {api.EnvProd: api.RoleOperator, api.EnvDev: api.RoleOperator},
		"admin":  {api.EnvProd: api.RoleAdmin, api.EnvDev: api.RoleAdmin},
		"devop":  {api.EnvDev: api.RoleOperator},
	}
	for u, rs := range roles {
		for env, r := range rs {
			_ = e.st.SetUserRole(context.Background(), api.UserRole{User: u, Env: env, Role: r})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/agents/{id}/diag-policy", e.s.handleAgentDiagPolicy)
	mux.HandleFunc("POST /v1/agents/{id}/diag-captures", e.s.handleAgentDiagCapture)
	e.agent = mux
	return e
}

func (e *diagEnv) asAgent(a api.Agent, method, path string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(method, path, bytes.NewReader(b))
	r = r.WithContext(context.WithValue(r.Context(), agentCtxKey{}, a))
	w := httptest.NewRecorder()
	e.agent.ServeHTTP(w, r)
	return w
}

func (e *diagEnv) as(user, method, path string, body any) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	r := httptest.NewRequest(method, path, rd)
	roles, _ := e.st.ListUserRoles(context.Background(), user)
	r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: user, Roles: roles}))
	w := httptest.NewRecorder()
	e.s.operatorMux().ServeHTTP(w, r)
	return w
}

// sample is a capture report made from a RainGauge sample bundle of internal/diag/parse.
func sample(t *testing.T, file, id, engine, trigger string, at time.Time) api.DiagCapture {
	return bundleCapture(t, filepath.Join("..", "..", "diag", "parse", "testdata", file), id, engine, trigger, at)
}

// bundleCapture is a capture report carrying the tar.gz at path.
func bundleCapture(t *testing.T, path, id, engine, trigger string, at time.Time) api.DiagCapture {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	d := api.DiagCapture{ID: id, Engine: engine, Trigger: trigger, Values: map[string]float64{trigger: 182}, Status: api.DiagOK,
		StartedAt: at, FinishedAt: at.Add(10 * time.Second), Size: int64(len(data)), SHA256: sha256Hex(data), Data: data}
	err = parse.ReadBundle(bytes.NewReader(data), parse.DefaultLimits, func(name string, size int64, _ io.Reader) error {
		d.Files = append(d.Files, api.DiagFile{Name: name, Size: size})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

const (
	idMy    = "20261222T010000Z-aaaaaa"
	idMongo = "20261222T010500Z-bbbbbb"
)

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("%d %s: %v", w.Code, w.Body.String(), err)
	}
	return v
}

func TestDiagReport(t *testing.T) {
	e := newDiagEnv(t)
	d := sample(t, "mysql-9.7.4-ptstalk.tar.gz", idMy, api.EngineMySQL, "threads_running", e.clock)
	if w := e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", d); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	got, err := e.st.GetDiagCapture(context.Background(), idMy)
	if err != nil || got.Status != api.DiagOK || got.Hostname != "db-prod-01" || got.Env != api.EnvProd || got.Data != nil || len(got.Files) != 25 {
		t.Fatalf("%+v %v", got, err)
	}
	if w := e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", d); w.Code != 200 {
		t.Fatalf("again: %d", w.Code)
	}
	if w := e.asAgent(e.dev, "POST", "/v1/agents/a-dev/diag-captures", d); w.Code != http.StatusConflict {
		t.Fatalf("other agent: %d", w.Code)
	}
	bad := d
	bad.ID, bad.SHA256 = "20261222T010001Z-cccccc", strings.Repeat("0", 64)
	if w := e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", bad); w.Code != 200 {
		t.Fatalf("bad sha: %d", w.Code)
	}
	if got, _ := e.st.GetDiagCapture(context.Background(), bad.ID); got.Status != api.DiagFailed || !strings.Contains(got.Message, "sha256") {
		t.Fatalf("bad sha recorded %+v", got)
	}
	extra := d
	extra.ID, extra.Files = "20261222T010002Z-dddddd", d.Files[1:]
	e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", extra)
	if got, _ := e.st.GetDiagCapture(context.Background(), extra.ID); got.Status != api.DiagFailed {
		t.Fatalf("unreported file: %+v", got)
	}
	big := d
	big.ID, big.Data = "20261222T010003Z-eeeeee", make([]byte, api.DiagMaxBundle+1)
	if w := e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", big); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("big: %d", w.Code)
	}
	for _, mod := range []func(*api.DiagCapture){
		func(c *api.DiagCapture) { c.ID = "../x" },
		func(c *api.DiagCapture) { c.Engine = "redis" },
		func(c *api.DiagCapture) { c.Trigger = "Bad Name" },
		func(c *api.DiagCapture) { c.Status = "deleted" },
	} {
		c := d
		c.ID = "20261222T010004Z-ffffff"
		mod(&c)
		if w := e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", c); w.Code != http.StatusBadRequest {
			t.Fatalf("%+v: %d", c.ID, w.Code)
		}
	}
}

func TestDiagReadAndPermissions(t *testing.T) {
	e := newDiagEnv(t)
	my := sample(t, "mysql-9.7.4-ptstalk.tar.gz", idMy, api.EngineMySQL, "threads_running", e.clock)
	mg := sample(t, "mongodb-9.0.8.tar.gz", idMongo, api.EngineMongoDB, "connections", e.clock.Add(5*time.Minute))
	e.asAgent(e.prod, "POST", "/x/v1/agents/a-prod/diag-captures", my) // wrong path: not found
	if w := e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", my); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if w := e.asAgent(e.dev, "POST", "/v1/agents/a-dev/diag-captures", mg); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if l := decode[[]api.DiagCapture](t, e.as("devop", "GET", "/v1/diag/captures", nil)); len(l) != 1 || l[0].ID != idMongo {
		t.Fatalf("devop sees %+v", l)
	}
	if l := decode[[]api.DiagCapture](t, e.as("viewer", "GET", "/v1/diag/captures?engine=mysql", nil)); len(l) != 1 || l[0].ID != idMy {
		t.Fatalf("filter %+v", l)
	}
	if w := e.as("viewer", "GET", "/v1/diag/captures/"+idMy, nil); w.Code != 200 {
		t.Fatalf("viewer meta: %d", w.Code)
	}
	if w := e.as("devop", "GET", "/v1/diag/captures/"+idMy, nil); w.Code != 404 {
		t.Fatalf("no prod role: %d", w.Code)
	}
	name := "2026_12_21_23_03_57-processlist"
	if w := e.as("viewer", "GET", "/v1/diag/captures/"+idMy+"/files/"+name, nil); w.Code != 403 {
		t.Fatalf("prod viewer reads files: %d", w.Code)
	}
	w := e.as("op", "GET", "/v1/diag/captures/"+idMy+"/files/"+name+"?page=2", nil)
	if w.Code != 200 || w.Header().Get("X-Pages") != "10" || !strings.Contains(w.Body.String(), "Command:") {
		t.Fatalf("page: %d %s %.300s", w.Code, w.Header().Get("X-Pages"), w.Body)
	}
	e.as("op", "GET", "/v1/diag/captures/"+idMy+"/files/"+name, nil)
	audits, _ := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "diag.view"})
	if len(audits) != 1 || audits[0].Actor != "op" || audits[0].Target != idMy {
		t.Fatalf("diag.view once a day: %+v", audits)
	}
	if w := e.as("op", "GET", "/v1/diag/captures/"+idMy+"/files/..%2fx", nil); w.Code != 404 {
		t.Fatalf("bad name: %d", w.Code)
	}
	if w := e.as("viewer", "GET", "/v1/diag/captures/"+idMongo+"/files/"+mg.Files[0].Name, nil); w.Code != 200 {
		t.Fatalf("dev viewer reads files: %d", w.Code)
	}

	// parsed views
	st := decode[DiagSeries](t, e.as("op", "GET", "/v1/diag/captures/"+idMy+"/view/status", nil))
	if len(st.Times) != 10 || len(st.Values["Questions"]) != 10 || !st.Counter["Questions"] || len(st.Presets) == 0 {
		t.Fatalf("status: %d times, %d presets", len(st.Times), len(st.Presets))
	}
	pl := decode[[]DiagPage](t, e.as("op", "GET", "/v1/diag/captures/"+idMy+"/view/processlist", nil))
	if len(pl) != 10 || len(pl[0].Rows) == 0 || pl[0].Rows[0].Get("Id") == "" {
		t.Fatalf("processlist %d", len(pl))
	}
	if m := decode[[]parse.MutexDelta](t, e.as("op", "GET", "/v1/diag/captures/"+idMy+"/view/mutex", nil)); len(m) == 0 {
		t.Fatal("mutex")
	}
	if l := decode[parse.LsofSummary](t, e.as("op", "GET", "/v1/diag/captures/"+idMy+"/view/lsof", nil)); l.Total != 45 {
		t.Fatalf("lsof %+v", l)
	}
	if w := e.as("op", "GET", "/v1/diag/captures/"+idMy+"/view/currentop", nil); w.Code != 404 {
		t.Fatalf("mysql has no currentop: %d", w.Code)
	}
	if w := e.as("op", "GET", "/v1/diag/captures/"+idMy+"/view/nope", nil); w.Code != 400 {
		t.Fatalf("unknown view: %d", w.Code)
	}
	ss := decode[DiagSeries](t, e.as("viewer", "GET", "/v1/diag/captures/"+idMongo+"/view/serverstatus", nil))
	if len(ss.Times) == 0 || len(ss.Names) < 1000 {
		t.Fatalf("serverstatus %d %d", len(ss.Times), len(ss.Names))
	}
	if ops := decode[[]parse.OpPage](t, e.as("viewer", "GET", "/v1/diag/captures/"+idMongo+"/view/currentop", nil)); len(ops) == 0 || len(ops[0].Ops) == 0 {
		t.Fatal("currentop")
	}

	// search and download
	res := decode[[]api.DiagSearchFile](t, e.as("op", "GET", "/v1/diag/captures/"+idMy+"/search?q=buffer+pool&context=1", nil))
	if len(res) == 0 || len(res[0].Lines) == 0 {
		t.Fatalf("search %+v", res)
	}
	if w := e.as("op", "GET", "/v1/diag/captures/"+idMy+"/search?q=", nil); w.Code != 400 {
		t.Fatal("empty search")
	}
	dl := e.as("op", "GET", "/v1/diag/captures/"+idMy+"/download", nil)
	if dl.Code != 200 || !bytes.Equal(dl.Body.Bytes(), my.Data) {
		t.Fatalf("download %d %d", dl.Code, dl.Body.Len())
	}

	// delete: admin in prod; the cache goes too
	cache := filepath.Join(e.s.diagCacheRoot(), idMy)
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("cache: %v", err)
	}
	if w := e.as("op", "DELETE", "/v1/diag/captures/"+idMy, nil); w.Code != 403 {
		t.Fatalf("op deletes prod: %d", w.Code)
	}
	if w := e.as("admin", "DELETE", "/v1/diag/captures/"+idMy, nil); w.Code != 204 {
		t.Fatalf("admin delete: %d %s", w.Code, w.Body)
	}
	if _, err := os.Stat(cache); !os.IsNotExist(err) {
		t.Fatalf("cache left: %v", err)
	}
	if w := e.as("admin", "DELETE", "/v1/diag/captures/"+idMy, nil); w.Code != 409 {
		t.Fatalf("again: %d", w.Code)
	}
	if w := e.as("op", "GET", "/v1/diag/captures/"+idMy+"/view/status", nil); w.Code != http.StatusGone {
		t.Fatalf("deleted bundle: %d", w.Code)
	}
	if w := e.as("devop", "DELETE", "/v1/diag/captures/"+idMongo, nil); w.Code != 204 {
		t.Fatalf("dev operator delete: %d", w.Code)
	}
}

func TestDiagPoliciesAndJob(t *testing.T) {
	e := newDiagEnv(t)
	ps := decode[[]api.DiagPolicy](t, e.as("viewer", "GET", "/v1/diag/policies", nil))
	if len(ps) != 1 || ps[0].Hostname != "db-prod-01" || ps[0].Engine != api.EngineMySQL || ps[0].Enabled || !ps[0].Builtin {
		t.Fatalf("list: %+v", ps) // db-dev-01 has no engine in its inventory
	}
	p := decode[api.DiagPolicy](t, e.as("viewer", "GET", "/v1/diag/policies/db-dev-01?engine=mongodb", nil))
	if p.Engine != api.EngineMongoDB || p.Enabled {
		t.Fatalf("get %+v", p)
	}
	p.Enabled = true
	if w := e.as("viewer", "PUT", "/v1/diag/policies/db-dev-01?engine=mongodb", p); w.Code != 403 {
		t.Fatalf("viewer put: %d", w.Code)
	}
	p.CooldownSec = 1
	if w := e.as("devop", "PUT", "/v1/diag/policies/db-dev-01?engine=mongodb", p); w.Code != 400 {
		t.Fatalf("invalid: %d %s", w.Code, w.Body)
	}
	p.CooldownSec = 600
	if w := e.as("devop", "PUT", "/v1/diag/policies/db-dev-01?engine=mysql", p); w.Code != 400 {
		t.Fatalf("other engine: %d", w.Code)
	}
	if w := e.as("devop", "PUT", "/v1/diag/policies/db-dev-01?engine=mongodb", p); w.Code != 200 {
		t.Fatalf("put: %d %s", w.Code, w.Body)
	}
	ap := decode[api.DiagPolicy](t, e.asAgent(e.dev, "GET", "/v1/agents/a-dev/diag-policy?engine=mongodb", nil))
	if !ap.Enabled || ap.CooldownSec != 600 || ap.UpdatedBy != "devop" || ap.Builtin {
		t.Fatalf("agent sees %+v", ap)
	}
	if a, _ := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "diag.policy"}); len(a) != 1 {
		t.Fatalf("audit %+v", a)
	}

	if w := e.as("viewer", "POST", "/v1/diag/captures", api.DiagCaptureRequest{Hostname: "db-prod-01", Engine: "mysql"}); w.Code != 403 {
		t.Fatalf("viewer capture: %d", w.Code)
	}
	if w := e.as("op", "POST", "/v1/diag/captures", api.DiagCaptureRequest{Hostname: "db-prod-01", Engine: "mysql", RunTimeSec: 900}); w.Code != 400 {
		t.Fatalf("run time: %d", w.Code)
	}
	j := decode[api.Job](t, e.as("op", "POST", "/v1/diag/captures", api.DiagCaptureRequest{Hostname: "db-prod-01", Engine: "mysql", RunTimeSec: 20, Note: " 느림 "}))
	var params api.DiagCaptureParams
	_ = json.Unmarshal(j.Params, &params)
	if j.Type != policy.JobDiagCapture || j.AgentID != "a-prod" || params.RunTimeSec != 20 || params.Note != "느림" || j.NotAfter == nil {
		t.Fatalf("job %+v %+v", j, params)
	}
	// the generic job API and schedules check the same params
	if _, err := e.s.prepareParams(context.Background(), policy.JobDiagCapture, api.EnvDev, json.RawMessage(`{"engine":"redis"}`)); err == nil {
		t.Fatal("prepareParams took engine redis")
	}
	if err := policy.Schedulable(policy.JobDiagCapture); err != nil {
		t.Fatal(err)
	}
}

func TestDiagTotalNotifyRetention(t *testing.T) {
	e := newDiagEnv(t)
	e.s.SetDiagNotifyWindow(50 * time.Millisecond)
	ctx := context.Background()
	pol := api.DefaultDiagPolicy(api.EnvProd, "db-prod-01", api.EngineMySQL)
	pol.Builtin, pol.KeepDays, pol.UpdatedBy, pol.UpdatedAt = false, 3, "op", e.clock
	_ = e.st.PutDiagPolicy(ctx, pol)

	ids := []string{"20261222T010000Z-000001", "20261222T010100Z-000002", "20261222T010200Z-000003"}
	var size int64
	for i, id := range ids {
		d := sample(t, "mysql-9.7.4-ptstalk.tar.gz", id, api.EngineMySQL, "threads_running", e.clock.Add(time.Duration(i)*time.Minute))
		size = d.Size
		e.s.diag.limit = 2*size + 1 // the third goes over: the first is deleted
		if w := e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", d); w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	}
	first, _ := e.st.GetDiagCapture(ctx, ids[0])
	if first.Status != api.DiagDeleted || first.Message != diagMsgTotal {
		t.Fatalf("total: %+v", first)
	}
	if n, _ := e.st.DiagBlobBytes(ctx); n != 2*size {
		t.Fatalf("bytes %d", n)
	}
	time.Sleep(200 * time.Millisecond)
	var slack []notify.Event
	for _, ev := range e.rec.events() {
		slack = append(slack, ev)
	}
	if len(slack) != 2 { // one total-limit warning, one gathered capture message
		t.Fatalf("slack %+v", slack)
	}
	var gathered notify.Event
	for _, ev := range slack {
		if strings.Contains(ev.Text, "진단 수집 3건") {
			gathered = ev
		}
	}
	if gathered.Severity != notify.Warning || !strings.Contains(gathered.Text, "threads_running 182") {
		t.Fatalf("gathered %+v", slack)
	}

	// manual captures and notify off: no message
	m := sample(t, "mysql-9.7.4-ptstalk.tar.gz", "20261222T020000Z-000004", api.EngineMySQL, api.DiagManualTrigger, e.clock)
	e.s.diag.limit = 0
	e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", m)
	f := m
	f.ID, f.Status, f.Data = "20261222T020100Z-000005", api.DiagFailed, nil
	e.asAgent(e.prod, "POST", "/v1/agents/a-prod/diag-captures", f)
	time.Sleep(150 * time.Millisecond)
	if n := len(e.rec.events()); n != 2 {
		t.Fatalf("manual told Slack: %d", n)
	}

	// retention: keep_days 3 for this server; failed records after 7 days; deleted after 30
	e.clock = e.clock.Add(4 * 24 * time.Hour)
	ds, err := e.s.DiagRetention(ctx)
	if err != nil || ds.Bundles != 3 || ds.Records != 0 {
		t.Fatalf("day 4: %+v %v", ds, err)
	}
	e.clock = e.clock.Add(4 * 24 * time.Hour)
	if ds, _ = e.s.DiagRetention(ctx); ds.Records != 1 {
		t.Fatalf("day 8: %+v", ds)
	}
	e.clock = e.clock.Add(30 * 24 * time.Hour)
	if ds, _ = e.s.DiagRetention(ctx); ds.Records != 4 {
		t.Fatalf("day 38: %+v", ds)
	}
	if l, _ := e.st.ListDiagCaptures(ctx, store.DiagFilter{}); len(l) != 0 {
		t.Fatalf("left %+v", l)
	}
}

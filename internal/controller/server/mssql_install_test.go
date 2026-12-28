package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/vault"
)

// TestMSSQLInstall: POST /v1/mssql/installs checks the server and the params, makes
// mssql_install, and the controller tells about the end (docs/mssql-install.md 5).
func TestMSSQLInstall(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := &recNotifier{}
	s := &Server{cfg: config.Default(), store: st, vault: v, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: rec}
	add := func(id, host, os string, env api.Env, inv api.Inventory) {
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: env, OS: os, EnrolledAt: clock, LastSeen: clock})
		_ = st.SetInventory(ctx, id, inv, clock)
	}
	add("w1", "win-dev-01", "windows", api.EnvDev, api.Inventory{})
	add("w2", "win-prod-01", "windows", api.EnvProd, api.Inventory{})
	add("w3", "win-stg-01", "windows", api.EnvStg, api.Inventory{Instances: []api.Instance{{Engine: api.EngineMSSQL, Name: "SQLEXPRESS", Version: "16.0.1230.4"}}})
	add("w4", "win-stg-02", "windows", api.EnvStg, api.Inventory{RebootPending: true, RebootReasons: []string{"PendingFileRenameOperations"}})
	add("l1", "db-dev-01", "linux", api.EnvDev, api.Inventory{})
	for _, env := range allEnvs {
		_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: env, Role: api.RoleOperator})
		_ = st.SetUserRole(ctx, api.UserRole{User: "boss", Env: env, Role: api.RoleAdmin})
	}
	call := func(user string, dry bool, req api.MSSQLInstallRequest) (int, api.MSSQLInstallPlan, string) {
		t.Helper()
		b, _ := json.Marshal(req)
		u := "/v1/mssql/installs"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: user, Roles: mustRoles(t, st, user)}))
		w := httptest.NewRecorder()
		s.handleMSSQLInstall(w, r)
		var pl api.MSSQLInstallPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	req := func(host string, p api.MSSQLInstallParams) api.MSSQLInstallRequest {
		return api.MSSQLInstallRequest{Hostname: host, MSSQLInstallParams: p}
	}
	errs := func(pl api.MSSQLInstallPlan) string {
		var out []string
		for _, c := range pl.Checks {
			if c.Level == checkError {
				out = append(out, c.Name+": "+c.Message)
			}
		}
		return strings.Join(out, "; ")
	}

	// a plan for a dev server: the defaults filled in
	code, pl, body := call("op", true, req("win-dev-01", api.MSSQLInstallParams{Edition: "Developer"}))
	if code != 200 || !pl.OK || pl.Role != api.RoleOperator || pl.Confirm || pl.Params.Major != 2022 || pl.Params.Root != `D:\MSSQL` {
		t.Fatalf("%d %s", code, body)
	}
	if !strings.Contains(body, "Developer 에디션은 개발") || !strings.Contains(body, "sa는 끕니다") {
		t.Fatalf("checks: %s", body)
	}

	// refusals
	for name, c := range map[string]struct {
		user string
		r    api.MSSQLInstallRequest
		want string
	}{
		"linux":     {"op", req("db-dev-01", api.MSSQLInstallParams{Edition: "standard"}), "Windows 서버에만"},
		"installed": {"op", req("win-stg-01", api.MSSQLInstallParams{Edition: "standard"}), "이미 있습니다 (SQLEXPRESS"},
		"restart":   {"op", req("win-stg-02", api.MSSQLInstallParams{Edition: "standard"}), "재부팅을 기다립니다"},
		"edition":   {"op", req("win-dev-01", api.MSSQLInstallParams{Edition: "express"}), "standard or developer"},
		"prod role": {"op", req("win-prod-01", api.MSSQLInstallParams{Edition: "standard"}), "admin 권한이 필요"},
		"unknown":   {"op", req("nope", api.MSSQLInstallParams{Edition: "standard"}), "nope"},
	} {
		_, pl, body := call(c.user, true, c.r)
		if pl.OK || !strings.Contains(errs(pl), c.want) {
			t.Errorf("%s: %s", name, body)
		}
	}

	// prod: admin and the host name
	if code, _, body := call("boss", false, req("win-prod-01", api.MSSQLInstallParams{Edition: "standard"})); code != http.StatusPreconditionRequired {
		t.Fatalf("prod without confirm: %d %s", code, body)
	}
	r := req("win-prod-01", api.MSSQLInstallParams{Edition: "standard", Instance: "PROD01", Port: 14330, Patch: "gdr", Firewall: true})
	r.Confirm = "win-prod-01"
	code, pl, body = call("boss", false, r)
	if code != http.StatusCreated || pl.Job == nil || pl.Job.Type != policy.JobMSSQLInstall {
		t.Fatalf("create: %d %s", code, body)
	}
	j, _ := st.GetJob(ctx, pl.Job.ID)
	var p api.MSSQLInstallParams
	_ = json.Unmarshal(j.Params, &p)
	if p.Instance != "PROD01" || p.Port != 14330 || p.Patch != "gdr" || !p.Firewall || p.Edition != "standard" || p.Collation != "Korean_Wansung_CI_AS" {
		t.Fatalf("params %+v", p)
	}
	if au, err := st.ListAudit(ctx, store.AuditFilter{Action: "mssql.install"}); err != nil || len(au) != 1 {
		t.Fatalf("audit %+v", au)
	}

	// the end
	res, _ := json.Marshal(api.MSSQLInstallResult{Instance: "PROD01", Version: "16.0.1140.6", Edition: "Standard Edition (64-bit)", Port: 14330,
		RebootRequired: true, RebootReasons: []string{"setup exit code 3010"}, SADisabled: true})
	j.State, j.Result = api.JobSucceeded, res
	s.mssqlInstallEnded(ctx, j)
	if ev := rec.events(); len(ev) != 1 || ev[0].Severity == notify.Info || !strings.Contains(ev[0].Text, "needs a restart") {
		t.Fatalf("alerts %+v", ev)
	}

	// not through POST /v1/jobs
	jb, _ := json.Marshal(api.CreateJobRequest{Hostname: "win-dev-01", Type: policy.JobMSSQLInstall, Params: json.RawMessage(`{"edition":"standard"}`)})
	hr := httptest.NewRequest(http.MethodPost, "/v1/jobs", bytes.NewReader(jb))
	hr = hr.WithContext(context.WithValue(hr.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
	hw := httptest.NewRecorder()
	s.handleCreateJob(hw, hr)
	if hw.Code != http.StatusBadRequest || !strings.Contains(hw.Body.String(), "/v1/mssql/installs") {
		t.Fatalf("POST /v1/jobs: %d %s", hw.Code, hw.Body.String())
	}
}

// TestMSSQLInstallWeb: the server page of a Windows server without SQL Server has the install
// card, and its form plans and creates through /api.
func TestMSSQLInstallWeb(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 28, 3, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	_ = st.UpsertAgent(ctx, api.Agent{ID: "w1", Hostname: "win-dev-01", Env: api.EnvDev, OS: "windows", EnrolledAt: clock, LastSeen: clock})
	_ = st.SetInventory(ctx, "w1", api.Inventory{}, clock)
	_ = st.UpsertAgent(ctx, api.Agent{ID: "w2", Hostname: "win-dev-02", Env: api.EnvDev, OS: "windows", EnrolledAt: clock, LastSeen: clock})
	_ = st.SetInventory(ctx, "w2", api.Inventory{Instances: []api.Instance{{Engine: api.EngineMSSQL, Name: "MSSQLSERVER"}}}, clock)
	_ = st.UpsertAgent(ctx, api.Agent{ID: "l1", Hostname: "db-dev-01", Env: api.EnvDev, OS: "linux", EnrolledAt: clock, LastSeen: clock})
	for _, u := range []string{"op", "viewer"} {
		_ = st.SetUserRole(ctx, api.UserRole{User: u, Env: api.EnvDev, Role: map[string]api.Role{"op": api.RoleOperator, "viewer": api.RoleViewer}[u]})
		if err := st.CreateWebUser(ctx, store.WebUser{User: u, PasswordHash: "x", CreatedAt: clock, UpdatedAt: clock}); err != nil {
			t.Fatal(err)
		}
	}
	h, err := s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	c, sess := s.testSessionFor(t, "op", "full")
	vc, _ := s.testSessionFor(t, "viewer", "full")
	page := func(c *http.Cookie, host string) string {
		w := call(h, "GET", "/servers/"+host, c, nil)
		if w.Code != 200 || strings.Contains(w.Body.String(), `<p class="err">`) {
			t.Fatalf("%s: %d %.300s", host, w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	if b := page(c, "win-dev-01"); !strings.Contains(b, `id="msinst-h"`) || !strings.Contains(b, `data-msinstall="win-dev-01"`) || !strings.Contains(b, `value="D:\MSSQL"`) {
		t.Fatal("no install card")
	}
	for name, b := range map[string]string{"installed": page(c, "win-dev-02"), "linux": page(c, "db-dev-01"), "viewer": page(vc, "win-dev-01")} {
		if strings.Contains(b, `id="msinst-h"`) {
			t.Errorf("%s: install card shown", name)
		}
	}
	post := func(path string, req api.MSSQLInstallRequest) (int, api.MSSQLInstallPlan) {
		b, _ := json.Marshal(req)
		r := httptest.NewRequest("POST", path, bytes.NewReader(b))
		r.AddCookie(c)
		r.Header.Set("Origin", "https://example.com")
		r.Header.Set("X-CSRF-Token", sess.CSRF)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var pl api.MSSQLInstallPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl
	}
	req := api.MSSQLInstallRequest{Hostname: "win-dev-01", MSSQLInstallParams: api.MSSQLInstallParams{Major: 2022, Edition: "standard", Patch: "cu", Instance: "MSSQLSERVER", Root: `D:\MSSQL`, Port: 1433}}
	if code, pl := post("/api/v1/mssql/installs?dry_run=1", req); code != 200 || !pl.OK {
		t.Fatalf("plan: %d %+v", code, pl)
	}
	if code, pl := post("/api/v1/mssql/installs", req); code != 201 || pl.Job == nil || pl.Job.Type != "mssql_install" {
		t.Fatalf("create: %d %+v", code, pl)
	}
}

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

// TestMSSQLPatch: POST /v1/mssql/patches checks the request against the inventory, makes
// mssql_patch (after a backup with backup_before), and the controller follows the end
// (docs/mssql-patch.md 5).
func TestMSSQLPatch(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC) // 12:00 KST
	v, err := vault.Open(filepath.Join(t.TempDir(), "master.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.Default(), store: st, vault: v, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	ps, _ := api.ParseMSSQLPatches("SQLServer2022-KB5000001-x64.exe\tKB5000001\tCU\t16.0.4175.1\tCU19\t16.0.1000.6\t16.0.4174.9\t2026-05-15\n" +
		"SQLServer2022-KB5000002-x64.exe\tKB5000002\tGDR\t16.0.1140.6\tGDR\t16.0.1000.6\t16.0.1139.9\t2026-07-08\n")
	addAgent := func(id, host string, env api.Env, pending bool) {
		_ = st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: host, Env: env, EnrolledAt: clock, LastSeen: clock})
		in := api.Instance{Engine: api.EngineMSSQL, Name: "MSSQLSERVER", Active: true, Managed: true, Build: "16.0.1000.6", Branch: api.BranchGDR,
			Patches: api.ApplicableMSSQLPatches(ps, "16.0.1000.6"), PatchesAt: clock}
		inv := api.Inventory{Instances: []api.Instance{in}, RebootPending: pending}
		if pending {
			inv.RebootReasons = []string{"Component Based Servicing\\RebootPending"}
		}
		_ = st.SetInventory(ctx, id, inv, clock)
	}
	addAgent("w1", "win-stg-01", api.EnvStg, false)
	addAgent("w2", "win-stg-02", api.EnvStg, true)
	addAgent("w3", "win-prod-01", api.EnvProd, false)
	for _, env := range allEnvs {
		_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: env, Role: api.RoleOperator})
		_ = st.SetUserRole(ctx, api.UserRole{User: "boss", Env: env, Role: api.RoleAdmin})
	}
	call := func(user string, dry bool, req api.MSSQLPatchRequest) (int, api.MSSQLPatchPlan, string) {
		t.Helper()
		b, _ := json.Marshal(req)
		u := "/v1/mssql/patches"
		if dry {
			u += "?dry_run=1"
		}
		r := httptest.NewRequest(http.MethodPost, u, bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: user, Roles: mustRoles(t, st, user)}))
		w := httptest.NewRecorder()
		s.handleMSSQLPatch(w, r)
		var pl api.MSSQLPatchPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl, w.Body.String()
	}
	errs := func(pl api.MSSQLPatchPlan) string {
		var out []string
		for _, c := range pl.Checks {
			if c.Level == checkError {
				out = append(out, c.Name+": "+c.Message)
			}
		}
		return strings.Join(out, "; ")
	}
	req := func(host, kb string) api.MSSQLPatchRequest {
		return api.MSSQLPatchRequest{Hostname: host, MSSQLPatchParams: api.MSSQLPatchParams{KB: kb}}
	}

	for name, tc := range map[string]struct {
		user string
		r    api.MSSQLPatchRequest
		want string
	}{
		"bad kb":         {"op", req("win-stg-01", "5000002"), "KB 번호가 아닙니다"},
		"not fitting":    {"op", req("win-stg-01", "KB5999999"), "맞는 것: KB5000001 CU19, KB5000002 GDR"},
		"branch":         {"op", req("win-stg-01", "KB5000001"), "--allow-branch-change"},
		"branch as op":   {"op", api.MSSQLPatchRequest{Hostname: "win-stg-01", MSSQLPatchParams: api.MSSQLPatchParams{KB: "KB5000001", AllowBranchChange: true}}, "admin 권한"},
		"auto as op":     {"op", api.MSSQLPatchRequest{Hostname: "win-stg-01", MSSQLPatchParams: api.MSSQLPatchParams{KB: "KB5000002", Reboot: "auto"}}, "admin 권한"},
		"reboot pending": {"op", req("win-stg-02", "KB5000002"), "재부팅을 기다립니다"},
		"prod as op":     {"op", req("win-prod-01", "KB5000002"), "admin 권한"},
		"bad backup":     {"op", api.MSSQLPatchRequest{Hostname: "win-stg-01", MSSQLPatchParams: api.MSSQLPatchParams{KB: "KB5000002", BackupBefore: "some"}}, "none, system, all"},
	} {
		if _, pl, body := call(tc.user, true, tc.r); pl.OK || !strings.Contains(errs(pl), tc.want) {
			t.Errorf("%s: ok=%v %q (%s)", name, pl.OK, errs(pl), body)
		}
	}

	// GDR, no backup: one job, a warning that there is no recent backup
	code, pl, body := call("op", false, req("win-stg-01", "KB5000002"))
	if code != http.StatusCreated || len(pl.Jobs) != 1 || pl.Jobs[0].Type != policy.JobMSSQLPatch || pl.Patch.Build != "16.0.1140.6" || !strings.Contains(body, "DB백업도 없습니다") {
		t.Fatalf("%d %s", code, body)
	}
	// the branch change as admin with a system backup in the window
	r := api.MSSQLPatchRequest{Hostname: "win-stg-01", At: "maintenance",
		MSSQLPatchParams: api.MSSQLPatchParams{KB: "KB5000001", AllowBranchChange: true, BackupBefore: api.PatchBackupSystem}}
	code, pl, body = call("boss", false, r)
	if code != http.StatusCreated || len(pl.Jobs) != 2 || pl.Role != api.RoleAdmin {
		t.Fatalf("%d %s", code, body)
	}
	b, p := pl.Jobs[0], pl.Jobs[1]
	var bp api.BackupParams
	_ = json.Unmarshal(b.Params, &bp)
	if b.Type != policy.JobBackup || bp.Engine != api.EngineMSSQL || strings.Join(bp.Databases, ",") != "master,model,msdb" || !strings.Contains(bp.Note, "KB5000001") {
		t.Fatalf("backup %+v %+v", b, bp)
	}
	if p.After != b.ID || p.NotBefore == nil || b.NotBefore == nil || !p.NotBefore.Equal(*pl.Start) {
		t.Fatalf("patch %+v", p)
	}
	var pp api.MSSQLPatchParams
	_ = json.Unmarshal(p.Params, &pp)
	if pp.KB != "KB5000001" || !pp.AllowBranchChange || pp.Reboot != api.PatchRebootNotify {
		t.Fatalf("params %+v", pp)
	}
	// prod: admin and the host name
	if code, _, body := call("boss", false, req("win-prod-01", "KB5000002")); code != http.StatusPreconditionRequired {
		t.Fatalf("prod without confirm: %d %s", code, body)
	}
	pr := req("win-prod-01", "KB5000002")
	pr.Confirm = "win-prod-01"
	if code, _, body := call("boss", false, pr); code != http.StatusCreated {
		t.Fatalf("prod: %d %s", code, body)
	}

	// the end: a restart still needed is a Warning (Critical in prod)
	res, _ := json.Marshal(api.MSSQLPatchResult{KB: "KB5000002", From: "16.0.1000.6", To: "16.0.1140.6", ExitCode: 3010, RebootRequired: true, RebootReasons: []string{"installer exit code 3010"}})
	s.mssqlPatchEnded(ctx, api.Job{ID: "j-x", Type: policy.JobMSSQLPatch, Hostname: "win-stg-01", Env: api.EnvStg, State: api.JobSucceeded, Result: res})
	al, _ := st.ListAlerts(ctx, store.AlertFilter{})
	if len(al) != 1 || al[0].Severity != string(notify.Warning) || !strings.Contains(al[0].Text, "needs a restart") {
		t.Fatalf("alerts %+v", al)
	}

	// a patch whose server restarted and did not come back
	off := clock.Add(-40 * time.Minute)
	a, _ := st.GetAgent(ctx, "w1")
	a.OfflineSince = &off
	_ = st.UpsertAgent(ctx, a)
	pj, _ := st.GetJob(ctx, pl.Jobs[1].ID)
	for _, to := range []api.JobState{api.JobAccepted, api.JobPrecheck, api.JobRunning} {
		cur, _ := st.GetJob(ctx, pj.ID)
		if _, err := st.UpdateJob(ctx, pj.ID, store.JobUpdate{From: cur.State, To: to, Time: clock}); err != nil {
			t.Fatalf("%s: %v", to, err)
		}
	}
	s.mssqlPatchTick(ctx, clock)
	if j, _ := st.GetJob(ctx, pj.ID); j.State != api.JobFailed || !strings.Contains(j.Message, "no heartbeat") {
		t.Fatalf("watchdog: %+v", j)
	}

	// not through POST /v1/jobs
	jb, _ := json.Marshal(api.CreateJobRequest{Hostname: "win-stg-01", Type: policy.JobMSSQLPatch, Params: json.RawMessage(`{"kb":"KB5000002"}`)})
	hr := httptest.NewRequest(http.MethodPost, "/v1/jobs", bytes.NewReader(jb))
	hr = hr.WithContext(context.WithValue(hr.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, st, "op")}))
	hw := httptest.NewRecorder()
	s.handleCreateJob(hw, hr)
	if hw.Code != http.StatusBadRequest || !strings.Contains(hw.Body.String(), "/v1/mssql/patches") {
		t.Fatalf("POST /v1/jobs: %d %s", hw.Code, hw.Body.String())
	}
}

// TestMSSQLPatchWeb: the server page shows the build, the patches that fit and a pending restart.
func TestMSSQLPatchWeb(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	ps, _ := api.ParseMSSQLPatches("SQLServer2022-KB5000001-x64.exe\tKB5000001\tCU\t16.0.4175.1\tCU19\t16.0.1000.6\t16.0.4174.9\t2026-05-15\n" +
		"SQLServer2022-KB5000002-x64.exe\tKB5000002\tGDR\t16.0.1140.6\tGDR\t16.0.1000.6\t16.0.1139.9\t2026-07-08\n")
	_ = st.UpsertAgent(ctx, api.Agent{ID: "w1", Hostname: "win-stg-01", Env: api.EnvStg, EnrolledAt: clock, LastSeen: clock})
	in := api.Instance{Engine: api.EngineMSSQL, Name: "MSSQLSERVER", Active: true, Managed: true, Build: "16.0.1000.6", Branch: api.BranchGDR,
		UpdateLevel: "RTM", Patches: api.ApplicableMSSQLPatches(ps, "16.0.1000.6"), PatchesAt: clock}
	_ = st.SetInventory(ctx, "w1", api.Inventory{Instances: []api.Instance{in}, RebootPending: true,
		RebootReasons: []string{"PendingFileRenameOperations"}}, clock)
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvStg, Role: api.RoleOperator})
	if err := st.CreateWebUser(ctx, store.WebUser{User: "op", PasswordHash: "x", CreatedAt: clock, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	h, err := s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	c, sess := s.testSessionFor(t, "op", "full")
	w := call(h, "GET", "/servers/win-stg-01", c, nil)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("%d %.500s", w.Code, body)
	}
	for _, want := range []string{`id="mspatch-h"`, "16.0.1000.6", "GDR 경로", "재부팅 필요", "PendingFileRenameOperations",
		"KB5000002", "KB5000001</span> CU19 16.0.4175.1 (경로 변경)", "dbactl mssql patch win-stg-01"} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %q", want)
		}
	}
	if strings.Contains(body, `<p class="err">`) {
		t.Fatal("error shown")
	}
	if !strings.Contains(body, `data-mspatch="win-stg-01"`) || !strings.Contains(body, `<option value="KB5000002">`) {
		t.Fatal("no patch form")
	}
	// the packages page lists the SQL Server builds
	w = call(h, "GET", "/packages", c, nil)
	for _, want := range []string{`id="mssql-h"`, `href="/servers/win-stg-01#mspatch-h"`, "KB5000002</span> GDR 16.0.1140.6", " 보안", "재부팅 필요"} {
		if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("packages: %d no %q", w.Code, want)
		}
	}

	// the form posts through /api: the plan, then the jobs
	post := func(path string, req api.MSSQLPatchRequest) (int, api.MSSQLPatchPlan) {
		t.Helper()
		b, _ := json.Marshal(req)
		r := httptest.NewRequest("POST", path, bytes.NewReader(b))
		r.AddCookie(c)
		r.Header.Set("Origin", "https://example.com")
		r.Header.Set("X-CSRF-Token", sess.CSRF)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var pl api.MSSQLPatchPlan
		_ = json.Unmarshal(w.Body.Bytes(), &pl)
		return w.Code, pl
	}
	req := api.MSSQLPatchRequest{Hostname: "win-stg-01", MSSQLPatchParams: api.MSSQLPatchParams{KB: "KB5000002"}}
	if code, pl := post("/api/v1/mssql/patches?dry_run=1", req); code != 200 || pl.OK || !strings.Contains(fmt.Sprint(pl.Checks), "재부팅") {
		t.Fatalf("plan with a pending restart: %d %+v", code, pl)
	}
	inv, _ := st.GetAgent(ctx, "w1")
	inv.Inventory.RebootPending, inv.Inventory.RebootReasons = false, nil
	_ = st.SetInventory(ctx, "w1", *inv.Inventory, clock)
	if code, pl := post("/api/v1/mssql/patches?dry_run=1", req); code != 200 || !pl.OK {
		t.Fatalf("plan: %d %+v", code, pl)
	}
	if code, pl := post("/api/v1/mssql/patches", req); code != 201 || len(pl.Jobs) != 1 || pl.Jobs[0].Type != "mssql_patch" {
		t.Fatalf("create: %d %+v", code, pl)
	}
}

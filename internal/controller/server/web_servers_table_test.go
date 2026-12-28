package server

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestServersTableAll: the server list wraps rows, shows what used to be only in a tooltip or cut
// off, puts each problem in the cell it concerns and shows every engine of a host
// (docs/webui.md 6.0, 6.1).
func TestServersTableAll(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Now().UTC()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock})
	_, _ = st.TouchAgent(ctx, "a1", api.HeartbeatRequest{AgentVersion: "1.3.0", OS: "linux", Arch: "amd64", Address: "10.0.0.5"}, clock.Add(-3*time.Minute))
	my := api.Instance{Engine: api.EngineMySQL, Version: "8.4.3", Active: true, Managed: true,
		Replication: &api.Replication{Role: api.RoleReplica, Source: "db-stg-02:3306", IO: "No", SQL: "Yes", LagSeconds: -1}}
	mg := api.Instance{Engine: api.EngineMongoDB, Version: "7.0.12", Active: true, Managed: true}
	_ = st.SetInventory(ctx, "a1", api.Inventory{Instances: []api.Instance{my, mg},
		Available: []api.AvailablePackage{{Name: "node_exporter", Repo: "node-exporter1", Latest: "1.9.1-1.amzn2023"}}}, clock)
	m := api.Manifest{BackupID: "b1", Engine: api.EngineMySQL, Hostname: "db-stg-01", Env: api.EnvStg, Consistent: true,
		StartedAt: clock.Add(-time.Hour), FinishedAt: clock.Add(-48 * time.Minute), StoredBytes: 3 << 30}
	if err := st.PutBackup(ctx, api.Backup{ID: "b1", AgentID: "a1", Manifest: m, Status: api.BackupOK}); err != nil {
		t.Fatal(err)
	}
	for _, eng := range []string{api.EngineMySQL, api.EngineMongoDB} {
		if err := st.PutBackupPolicy(ctx, api.BackupPolicy{Env: api.EnvStg, Hostname: "db-stg-01", Engine: eng, Enabled: true, Method: "logical", Mode: "full", Cron: "0 3 * * *", TZ: "Asia/Seoul"}); err != nil {
			t.Fatal(err)
		}
	}
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvStg, Role: api.RoleOperator})
	if err := st.CreateWebUser(ctx, store.WebUser{User: "op", PasswordHash: "x", CreatedAt: clock, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	h, err := s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := s.testSessionFor(t, "op", "full")
	w := call(h, "GET", "/servers", c, nil)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("%d %.500s", w.Code, body)
	}
	for _, want := range []string{
		`<table class="t all" data-cols="servers">`,
		`<th scope="col" data-col="host">연락 · 주소 · OS</th>`, `<th scope="col" data-col="status">설치됨</th>`,
		`(3분 전) · <span class="mono">10.0.0.5</span> · `, // last contact with how long ago, address, OS
		`db-stg-01</a> <span class="chip env-stg">stg</span>`,
		`data-engines="mysql,mongodb"`,
		// every engine on its own line; the replication problem in the mysql line, with its cause
		`<span class="chip bad">복제 이상: replication from db-stg-02:3306`,
		`<div class="line"><span class="nw">mongodb `,
		// the last backup per engine: mysql has one, mongodb none
		`<div class="line"><span class="nw">mysql</span> `, " · 12분 · 3.0 GiB</div>",
		`<span class="chip warn">DB백업 없음</span></div>`,
		`<td data-col="agent" class="nw">`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %q", want)
		}
	}
	for _, bad := range []string{`<table class="t one" data-cols`, "설치 가능", "node_exporter 1.9.1", "상태·기능"} {
		if strings.Contains(body, bad) {
			t.Fatalf("%q on the page", bad)
		}
	}
	// search and the CSV see the second engine too
	w = call(h, "GET", "/servers?q=engine:mongodb", c, nil)
	if !strings.Contains(w.Body.String(), `href="/servers/db-stg-01"`) {
		t.Fatal("engine:mongodb does not find the host")
	}
	w = call(h, "GET", "/servers.csv", c, nil)
	if !strings.Contains(w.Body.String(), "mysql 8.4.3; mongodb 7.0.12") || !strings.Contains(w.Body.String(), "mongodb DB백업 없음") {
		t.Fatalf("csv: %s", w.Body.String())
	}
}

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

// TestServersTableAll: the server list wraps rows and shows what used to be only in a tooltip
// or cut off (docs/webui.md 6.0, table standard).
func TestServersTableAll(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Now().UTC()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg,
		EnrolledAt: clock})
	_, _ = st.TouchAgent(ctx, "a1", api.HeartbeatRequest{AgentVersion: "1.3.0", OS: "linux", Arch: "amd64", Address: "10.0.0.5"}, clock.Add(-3*time.Minute))
	in := api.Instance{Engine: api.EngineMySQL, Version: "8.4.3", Active: true, Managed: true,
		Replication: &api.Replication{Role: api.RoleReplica, Source: "db-stg-02:3306", IO: "No", SQL: "Yes", LagSeconds: -1}}
	_ = st.SetInventory(ctx, "a1", api.Inventory{Instances: []api.Instance{in},
		Available: []api.AvailablePackage{{Name: "node_exporter", Repo: "node-exporter1", Latest: "1.9.1-1.amzn2023"}}}, clock)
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
		`<th scope="col" data-col="host">연락 · 주소 · OS</th>`, `<th scope="col" data-col="status">상태·기능</th>`,
		`(3분 전) · <span class="mono">10.0.0.5</span> · `, // last contact with how long ago, address, OS
		"replication from db-stg-02:3306",                // the replication problem itself, not only a tooltip
		"node_exporter 1.9.1",                            // what can be installed, with its version
		`db-stg-01</a> <span class="chip env-stg">stg</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("no %q", want)
		}
	}
	if strings.Contains(body, `<table class="t one" data-cols`) {
		t.Fatal("server list still one line per server")
	}
}

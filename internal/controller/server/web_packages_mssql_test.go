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

// TestPackagesMSSQL: the packages page always has the sqlserver patch section (saying when there
// is no sqlserver server), and lists the mssql engine (named sqlserver) and its tool mssqltop.
func TestPackagesMSSQL(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Now().UTC()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock, LastSeen: clock})
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvStg, Role: api.RoleOperator})
	if err := st.CreateWebUser(ctx, store.WebUser{User: "op", PasswordHash: "x", CreatedAt: clock, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	h, err := s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := s.testSessionFor(t, "op", "full")
	get := func(path string, want ...string) {
		t.Helper()
		w := call(h, "GET", path, c, nil)
		if w.Code != 200 {
			t.Fatalf("%s: %d %.300s", path, w.Code, w.Body.String())
		}
		for _, x := range want {
			if !strings.Contains(w.Body.String(), x) {
				t.Errorf("%s: no %q", path, x)
			}
		}
		for _, x := range []string{"SQL Server 패치", "SQL Server 설치", "mssql 패치", "mssql 설치"} {
			if strings.Contains(w.Body.String(), x) {
				t.Errorf("%s: says %q, not sqlserver", path, x)
			}
		}
	}
	get("/packages", `<h2 id="mssql-h">sqlserver 패치`, "sqlserver 서버가 없습니다",
		`href="/packages/mssql" class="mono">sqlserver</a>`, `href="/packages/mssqltop"`)

	// a Windows server with mssql: its row in the section, and the engine page
	_ = st.UpsertAgent(ctx, api.Agent{ID: "w1", Hostname: "win-stg-01", Env: api.EnvStg, OS: "windows", EnrolledAt: clock, LastSeen: clock})
	_ = st.SetInventory(ctx, "w1", api.Inventory{Instances: []api.Instance{{Engine: api.EngineMSSQL, Name: "MSSQLSERVER",
		Version: "16.0.1000.6", Build: "16.0.1000.6", Branch: api.BranchGDR, Active: true, Managed: true}}}, clock)
	get("/packages", `href="/servers/win-stg-01#mspatch-h"`)
	get("/packages/mssql", "win-stg-01", "16.0.1000.6", `<span class="mono">sqlserver</span>`)

	// the server list names the engine sqlserver; the checkbox keeps the engine identifier, and a
	// search by either name finds it
	get("/servers", `<span class="nw">sqlserver <span class="chip ver">16.0`, `data-engines="mssql"`)
	for _, q := range []string{"engine:sqlserver", "engine:mssql"} {
		w := call(h, "GET", "/servers?q="+q, c, nil)
		if !strings.Contains(w.Body.String(), `data-host="win-stg-01"`) {
			t.Errorf("/servers?q=%s: no win-stg-01", q)
		}
	}
}

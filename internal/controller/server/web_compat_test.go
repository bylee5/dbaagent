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

// TestPackageCompat: the package page of an engine whose DB backups need a tool shows its backup
// tool compatibility rules (read only), and the server edit page links to them.
func TestPackageCompat(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Now().UTC()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock, LastSeen: clock})
	_ = st.SetInventory(ctx, "a1", api.Inventory{Instances: []api.Instance{{Engine: api.EngineMongoDB, Name: "mongod",
		Version: "9.0.8", Active: true, Managed: true}},
		Packages: []api.InstalledPackage{{Name: "mongodb", EVR: "9.0.8-1.amzn2023"}}}, clock)
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvStg, Role: api.RoleOperator})
	if err := st.CreateWebUser(ctx, store.WebUser{User: "op", PasswordHash: "x", CreatedAt: clock, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutCompat(ctx, api.CompatRule{ServerPackage: "mongodb", Series: "9.0", ToolRepo: "mongodb-tools100",
		ToolPackage: "mongodb-tools", MinToolVersion: "100.20.0", Note: "tools 100.20 for 9.0", UpdatedBy: "alice", UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	h, err := s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := s.testSessionFor(t, "op", "full")
	get := func(path string, want, not []string) {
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
		for _, x := range not {
			if strings.Contains(w.Body.String(), x) {
				t.Errorf("%s: has %q", path, x)
			}
		}
	}
	_ = st.DeleteCompat(ctx, "mongodb", "8.3")
	get("/packages/mongodb", []string{`id="compat-h"`, ">9.0<", "mongodb-tools100", "100.20.0", "tools 100.20 for 9.0", "dbactl compat"}, nil)
	// the default mysql rule: every version, the minimum is the server's own version
	get("/packages/mysql", []string{`id="compat-h"`, ">전체<", "서버와 같은 버전 이상"}, []string{"규칙이 없습니다"})
	// without rules the empty state says what that blocks
	_ = st.DeleteCompat(ctx, "mongodb", "9.0")
	get("/packages/mongodb", []string{"규칙이 없습니다"}, nil)
	// no backup tool for these: no section
	get("/packages/postgresql", nil, []string{`id="compat-h"`})
	get("/packages/mysqltop", nil, []string{`id="compat-h"`})
	get("/servers/db-stg-01/edit", []string{`href="/packages/mongodb#compat-h"`}, []string{`/packages/mysql#compat-h`})
}

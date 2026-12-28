package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestPackageCompat: the package page of an engine whose DB backups need a tool shows its backup
// tool compatibility rules (read only), and the server edit page links to them.
func TestPackageCompat(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock, LastSeen: clock})
	_ = st.SetInventory(ctx, "a1", api.Inventory{Instances: []api.Instance{{Engine: api.EngineMongoDB, Name: "mongod",
		Version: "9.0.8", Active: true, Managed: true}},
		Packages: []api.InstalledPackage{{Name: "mongodb", EVR: "9.0.8-1.amzn2023"}}}, clock)
	e.user("op", api.EnvStg, api.RoleOperator)
	if err := st.PutCompat(ctx, api.CompatRule{ServerPackage: "mongodb", Series: "9.0", ToolRepo: "mongodb-tools100",
		ToolPackage: "mongodb-tools", MinToolVersion: "100.20.0", Note: "tools 100.20 for 9.0", UpdatedBy: "alice", UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	h := e.h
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

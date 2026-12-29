package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestXtrabackupNames: the screens name percona-xtrabackup by its repository (xtrabackup84,
// xtrabackup97); URLs keep the rpm name.
func TestXtrabackupNames(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	for _, h := range []struct{ id, host, mysql, xb string }{
		{"a1", "db-stg-01", "8.4.6-1.DBA", "2:8.4.0.8-1.DBA"},
		{"a2", "db-stg-02", "9.7.1-1.DBA", ""},
	} {
		_ = st.UpsertAgent(ctx, api.Agent{ID: h.id, Hostname: h.host, Env: api.EnvStg, EnrolledAt: clock})
		_, _ = st.TouchAgent(ctx, h.id, api.HeartbeatRequest{AgentVersion: "1.4.1", OS: "linux", Arch: "amd64"}, clock)
		pk := []api.InstalledPackage{{Name: "mysql", EVR: h.mysql}}
		if h.xb != "" {
			pk = append(pk, api.InstalledPackage{Name: "percona-xtrabackup", EVR: h.xb})
		}
		_ = st.SetInventory(ctx, h.id, api.Inventory{Packages: pk,
			Instances: []api.Instance{{Engine: api.EngineMySQL, Version: shortEVR(h.mysql), Active: true, Managed: true}}}, clock)
	}
	e.user("op", api.EnvStg, api.RoleOperator)
	c, _ := s.testSessionFor(t, "op", "full")

	if b := call(e.h, "GET", "/packages", c, nil).Body.String(); !strings.Contains(b, `<a href="/packages/percona-xtrabackup" class="mono">xtrabackup84</a>`) {
		t.Errorf("packages list: no xtrabackup84")
	}
	if b := call(e.h, "GET", "/servers/db-stg-01/edit", c, nil).Body.String(); !strings.Contains(b, `<th scope="row" class="mono">xtrabackup84</th>`) {
		t.Errorf("server edit on MySQL 8.4: no xtrabackup84")
	}
	if b := call(e.h, "GET", "/servers/db-stg-02/edit", c, nil).Body.String(); !strings.Contains(b, `<th scope="row" class="mono">xtrabackup97</th>`) {
		t.Errorf("server edit on MySQL 9.7: no xtrabackup97")
	}
}

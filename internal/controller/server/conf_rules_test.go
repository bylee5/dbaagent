package server

import (
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/configfile"
)

func TestConfFileRules(t *testing.T) {
	rs := normConfFileRules([]api.ConfFileRule{{Path: " /etc/b "}, {Path: "/etc/z", KeepMin: 2}, {Path: "/etc/a", Off: true}})
	if len(rs) != 2 || rs[0].Path != "/etc/a" || rs[1].Path != "/etc/z" {
		t.Fatalf("norm %+v", rs)
	}
	for _, bad := range [][]api.ConfFileRule{
		{{Path: "etc/a", Off: true}},
		{{Path: "/etc/a", Notify: "loud"}},
		{{Path: "/etc/a", KeepDays: 5000}},
		{{Path: "/etc/a", KeepMin: -1}},
		{{Path: "/etc/a", Off: true}, {Path: "/etc/a", KeepMin: 1}},
	} {
		if validConfFileRules(bad) == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if err := validConfFileRules(rs); err != nil {
		t.Fatal(err)
	}

	old := api.ConfPolicy{Enabled: true, Files: []api.ConfFileRule{{Path: "/etc/a", Off: true}}}
	off := old
	off.Files = []api.ConfFileRule{{Path: "/etc/a", Off: true}, {Path: "/etc/b", Off: true}}
	own := old
	own.Files = []api.ConfFileRule{{Path: "/etc/a", Off: true}, {Path: "/etc/b", KeepDays: 1}}
	switch {
	case confPolicyRole(api.EnvProd, old, off) != api.RoleAdmin:
		t.Fatal("a file turned off in prod needs admin")
	case confPolicyRole(api.EnvStg, old, off) != api.RoleOperator:
		t.Fatal("stg: operator")
	case confPolicyRole(api.EnvProd, old, own) != api.RoleOperator, confPolicyRole(api.EnvProd, off, old) != api.RoleOperator:
		t.Fatal("own settings, or a file on again: operator")
	}

	a := api.Agent{Env: api.EnvDev, Hostname: "db1", Inventory: &api.Inventory{ConfFiles: []api.ConfTarget{
		{Package: "mysql", Path: "/data/my.cnf", Engine: api.EngineMySQL}}}}
	if ps := confPrefixesOf(a, "/data/my.cnf"); len(ps) != 1 || ps[0] != configfile.Prefix("dev", "db1", api.EngineMySQL) {
		t.Fatalf("engine %v", ps)
	}
	ps := confPrefixesOf(a, "/etc/dba-agent/agent.yaml")
	want := configfile.FilePrefix("dev", "db1", "dba-agent", "/etc/dba-agent/agent.yaml", "")
	found := false
	for _, p := range ps {
		found = found || p == want
	}
	if !found {
		t.Fatalf("package file %v", ps)
	}
}

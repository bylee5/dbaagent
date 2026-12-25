package server

import (
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestValidPolicy(t *testing.T) {
	ok := api.DefaultBackupPolicy(api.EnvProd, api.EngineMySQL)
	ok.Hostname = "db1"
	if err := validPolicy(ok); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mod  func(*api.BackupPolicy)
		want string
	}{
		{func(p *api.BackupPolicy) { p.Env = "qa" }, "env"},
		{func(p *api.BackupPolicy) { p.Engine = "pg" }, "engine"},
		{func(p *api.BackupPolicy) { p.Hostname = "a b" }, "hostname"},
		{func(p *api.BackupPolicy) { p.Hostname = "" }, "per server"},
		{func(p *api.BackupPolicy) { p.Method = "snapshot" }, "method"},
		{func(p *api.BackupPolicy) { p.Method, p.Engine = api.MethodPhysical, api.EngineMongoDB }, "PostgreSQL (pg_basebackup) only"},
		{func(p *api.BackupPolicy) {
			p.Method, p.Mode, p.Engine = api.MethodPhysical, api.LevelIncremental, api.EnginePostgreSQL
		}, "full only"},
		{func(p *api.BackupPolicy) { p.Location = "nas" }, "location must be"},
		{func(p *api.BackupPolicy) { p.Location, p.LocalPath = api.LocationLocal, "backup" }, "absolute"},
		{func(p *api.BackupPolicy) { p.Location, p.Storage = api.LocationLocal, "archive" }, "not with location local"},
		{func(p *api.BackupPolicy) {
			p.Method, p.Mode, p.IncrCron = api.MethodPhysical, api.LevelIncremental, "every hour"
		}, "incr_cron"},
		{func(p *api.BackupPolicy) { p.Mode = "diff" }, "mode"},
		{func(p *api.BackupPolicy) { p.Mode = api.LevelIncremental }, "physical only"},
		{func(p *api.BackupPolicy) { p.Threads = 0 }, "threads"},
		{func(p *api.BackupPolicy) { p.Retention.Daily = 0 }, "retention"},
		{func(p *api.BackupPolicy) { p.Retention.Weekly = -1 }, "retention"},
		{func(p *api.BackupPolicy) { p.BinlogDays = 0 }, "binlog_days"},
		{func(p *api.BackupPolicy) { p.TZ = "Mars/Base" }, "tz"},
		{func(p *api.BackupPolicy) { p.TZ = "" }, "tz"},
		{func(p *api.BackupPolicy) { p.Cron = "every day" }, "cron"},
	} {
		p := ok
		c.mod(&p)
		if err := validPolicy(p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", p, err, c.want)
		}
	}
}

func TestPolicyRole(t *testing.T) {
	on := api.BackupPolicy{Enabled: true, PITR: true}
	off := api.BackupPolicy{}
	noPITR := api.BackupPolicy{Enabled: true}
	for _, c := range []struct {
		env  api.Env
		old  api.BackupPolicy
		new  *api.BackupPolicy
		want api.Role
	}{
		{api.EnvProd, off, &on, api.RoleOperator},
		{api.EnvProd, on, &on, api.RoleOperator},
		{api.EnvProd, on, &noPITR, api.RoleAdmin},
		{api.EnvProd, on, &off, api.RoleAdmin},
		{api.EnvProd, on, nil, api.RoleAdmin},
		{api.EnvProd, off, nil, api.RoleOperator},
		{api.EnvStg, on, &off, api.RoleOperator},
		{api.EnvDev, on, nil, api.RoleOperator},
	} {
		if got := policyRole(c.env, c.old, c.new); got != c.want {
			t.Errorf("%s %+v -> %+v: %s, want %s", c.env, c.old, c.new, got, c.want)
		}
	}
}

func TestMissingBackupTool(t *testing.T) {
	inv := func(pkgs ...string) api.Agent {
		a := api.Agent{Inventory: &api.Inventory{}}
		for _, p := range pkgs {
			a.Inventory.Packages = append(a.Inventory.Packages, api.InstalledPackage{Name: p})
		}
		return a
	}
	for _, c := range []struct {
		a      api.Agent
		engine string
		want   string
	}{
		{inv("mysql"), api.EngineMySQL, "mysql-shell"},
		{inv("mysql", "mysql-shell"), api.EngineMySQL, ""},
		{inv("mongodb"), api.EngineMongoDB, "mongodb-tools"},
		{inv(), api.EngineMySQL, ""}, // no engine: nothing to say
		{api.Agent{}, api.EngineMySQL, ""},
	} {
		if got := missingBackupTool(c.a, c.engine); got != c.want {
			t.Errorf("%+v %s: %q, want %q", c.a.Inventory, c.engine, got, c.want)
		}
	}
}

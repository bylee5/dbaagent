package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestServersTableAll: the server list wraps rows, shows what used to be only in a tooltip or cut
// off, puts each problem in the cell it concerns and shows every engine of a host
// (docs/webui.md 6.0, 6.1).
func TestServersTableAll(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock})
	_, _ = st.TouchAgent(ctx, "a1", api.HeartbeatRequest{AgentVersion: "1.3.0", OS: "linux", Arch: "amd64", Address: "10.0.0.5"}, clock.Add(-3*time.Minute))
	my := api.Instance{Engine: api.EngineMySQL, Version: "8.4.3", Active: true, Managed: true, Binlog: true,
		Replication: &api.Replication{Role: api.RoleReplica, Source: "db-stg-02:3306", IO: "No", SQL: "Yes", LagSeconds: -1}}
	mg := api.Instance{Engine: api.EngineMongoDB, Version: "7.0.12", Active: true, Managed: true, Binlog: true}
	_ = st.SetInventory(ctx, "a1", api.Inventory{Instances: []api.Instance{my, mg},
		Available: []api.AvailablePackage{{Name: "node_exporter", Repo: "node-exporter1", Latest: "1.9.1-1.amzn2023"}},
		Packages:  []api.InstalledPackage{{Name: "dba-agent", EVR: "1.2.1-1.DBA"}}}, clock)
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
	e.user("op", api.EnvStg, api.RoleOperator)
	h := e.h
	c, _ := s.testSessionFor(t, "op", "full")
	w := call(h, "GET", "/servers", c, nil)
	body := w.Body.String()
	// the binary (1.3.0, from the heartbeat) was replaced without the rpm (1.2.1)
	if !strings.Contains(body, `>1.2.1</span><span class="chip warn">실행 1.3.0</span>`) {
		t.Errorf("agent cell: not the installed rpm with the running version beside it")
	}
	if w := call(h, "GET", "/servers/db-stg-01", c, nil); !strings.Contains(w.Body.String(), `<span class="chip ver">1.2.1</span><span class="chip warn"`) {
		t.Errorf("server page: no installed rpm with the running version beside it: %.300s", w.Body.String())
	}
	if w := call(h, "GET", "/packages/dba-agent", c, nil); !strings.Contains(w.Body.String(), "1.2.1 (실행 1.3.0)") {
		t.Errorf("package page: no running version next to the rpm: %.300s", w.Body.String())
	}
	// each engine names its PITR log: binlog for mysql, oplog for mongodb
	if strings.Count(body, `<span class="chip ">binlog</span>`) != 1 || strings.Count(body, `<span class="chip ">oplog</span>`) != 1 {
		t.Errorf("PITR log chips: binlog %d, oplog %d", strings.Count(body, `<span class="chip ">binlog</span>`), strings.Count(body, `<span class="chip ">oplog</span>`))
	}
	if w.Code != 200 {
		t.Fatalf("%d %.500s", w.Code, body)
	}
	for _, want := range []string{
		`<table class="t" data-cols="servers">`,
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

// TestAgentRPMVersion: the dba-agent rpm's version, "" without one (Windows).
func TestAgentRPMVersion(t *testing.T) {
	inv := &api.Inventory{Packages: []api.InstalledPackage{{Name: "mysql", EVR: "8.4.3-1.el9"}, {Name: "dba-agent", EVR: "1.3.1-1.DBA"}}}
	if v := agentRPMVersion(api.Agent{Inventory: inv}); v != "1.3.1" {
		t.Fatalf("%q", v)
	}
	if v := agentRPMVersion(api.Agent{Inventory: &api.Inventory{}}); v != "" {
		t.Fatalf("windows: %q", v)
	}
}

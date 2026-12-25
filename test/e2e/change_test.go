package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
)

// waitChange waits until the change is done.
func waitChange(t *testing.T, e *env, id string) api.Change {
	t.Helper()
	var c api.Change
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		if c, err = e.op.GetChange(e.ctx, id); err != nil {
			t.Fatal(err)
		}
		if api.ChangeDone(c.State) {
			return c
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("change %s did not finish: %s %+v", id, c.State, c.Jobs)
	return c
}

func stepStates(c api.Change) string {
	var out []string
	for _, j := range c.Jobs {
		out = append(out, j.Type+"="+string(j.State))
	}
	return strings.Join(out, " ")
}

// TestServerChange runs server changes (docs/server-edit.md) on an agent with a fake package
// manager and systemd: the steps run in order one at a time, the first failure cancels the
// rest, a stop is reported as on purpose, and a change for the maintenance window waits.
func TestServerChange(t *testing.T) {
	e := startController(t, func(c *ctrlcfg.Config) { c.MonitorInterval = ctrlcfg.Duration(100 * time.Millisecond) })
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"node-exporter1": {build("node-exporter", "1.8.2"), build("node-exporter", "1.9.1")},
			"dba-agent1":     {build("dba-agent", "0.1.0")},
			"mongosh2":       {build("mongosh", "2.14.3")},
		},
		installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "0.1.0"), "mongodb": build("mongodb", "8.3.16")},
	}
	sys := &fakeSystemd{pkg: fake}
	cfg := e.agentConfig(t, "db-chg", api.EnvStg)
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux", Packages: fake, System: sys,
			Probe:    func(context.Context, int) error { return nil },
			ToolExec: func(context.Context, string, ...string) ([]byte, error) { return []byte("2.14.3\n"), nil }})
	}()
	t.Cleanup(func() { cancel(); <-done })
	waitInventory(t, e, "db-chg", func(i *api.Inventory) bool { return len(i.Packages) > 0 })

	apply := func(when string, items ...api.ChangeItem) api.Change {
		t.Helper()
		c, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-chg", When: when, Items: items})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}

	t.Run("plan", func(t *testing.T) {
		p, err := e.op.PlanChange(e.ctx, api.ChangeRequest{Hostname: "db-chg", When: api.ChangeMaintenance,
			Items: []api.ChangeItem{{Program: "node_exporter", Action: "install"}, {Program: "mysqld_exporter", Action: "install"}}})
		if err != nil {
			t.Fatal(err)
		}
		// no MySQL here: its exporter is not a program of this server
		if len(p.Blocks) != 1 || !strings.Contains(p.Blocks[0], "mysqld_exporter") || p.Window != "03:00-06:00" || len(p.Steps) != 1 {
			t.Fatalf("plan: %+v", p)
		}
		if !strings.HasPrefix(p.Command, "dbactl change apply --host db-chg --at maintenance --item node_exporter:install") {
			t.Fatalf("command: %s", p.Command)
		}
		if _, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-chg", When: api.ChangeNow,
			Items: []api.ChangeItem{{Program: "mysqld_exporter", Action: "install"}}}); !isStatus(err, 400) {
			t.Fatalf("blocked change created: %v", err)
		}
	})

	t.Run("install then stop: one step at a time, stop reported", func(t *testing.T) {
		// with the file backup first (docs/conf-backup-redesign.md 4.2): no conf file on this
		// server yet, so the step succeeds with no copies
		c0, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-chg", When: api.ChangeNow, ConfBackup: true,
			Items: []api.ChangeItem{{Program: "node_exporter", Action: "install", Version: "1.8.2"}}})
		if err != nil || len(c0.Steps) != 2 || c0.Steps[0].Type != "conf_backup" || c0.Steps[1].Step != 2 {
			t.Fatalf("%+v %v", c0.Steps, err)
		}
		c := waitChange(t, e, c0.ID)
		if c.State != api.ChangeSucceeded || stepStates(c) != "conf_backup=SUCCEEDED exporter_install=SUCCEEDED" {
			t.Fatalf("install: %s %s %s", c.State, c.Message, stepStates(c))
		}
		var bp api.ConfBackupParams
		if err := json.Unmarshal(c.Jobs[0].Params, &bp); err != nil || bp.Change != c.ID || bp.SetID == "" {
			t.Fatalf("params %s %v", c.Jobs[0].Params, err)
		}
		cs, err := e.op.GetConfBackup(e.ctx, bp.SetID)
		if err != nil || cs.JobID != c.Jobs[0].ID || !strings.HasPrefix(cs.Note, c.ID+": node_exporter 설치 1.8.2") {
			t.Fatalf("set %+v %v", cs, err)
		}
		if p, _ := e.op.PlanChange(e.ctx, api.ChangeRequest{Hostname: "db-chg", When: api.ChangeNow,
			Items: []api.ChangeItem{{Program: "node_exporter", Action: "stop"}}}); !strings.HasSuffix(p.Command, " --no-conf-backup") {
			t.Fatalf("command without the file backup: %s", p.Command)
		}
		waitInventory(t, e, "db-chg", func(i *api.Inventory) bool { return len(i.Exporters) == 1 })

		c = waitChange(t, e, apply(api.ChangeNow,
			api.ChangeItem{Program: "node_exporter", Action: "update", Version: "1.9.1"}).ID)
		if c.State != api.ChangeSucceeded {
			t.Fatalf("update: %s %s", c.State, stepStates(c))
		}
		c = waitChange(t, e, apply(api.ChangeNow, api.ChangeItem{Program: "node_exporter", Action: "stop"}).ID)
		if c.State != api.ChangeSucceeded || sys.enabled["node_exporter.service"] {
			t.Fatalf("stop: %s %s", c.State, stepStates(c))
		}
		inv := waitInventory(t, e, "db-chg", func(i *api.Inventory) bool { return len(i.Exporters) == 1 && i.Exporters[0].Stopped })
		if inv.Exporters[0].EVR != "2:1.9.1-1.DBA" {
			t.Fatalf("exporter: %+v", inv.Exporters[0])
		}
		c = waitChange(t, e, apply(api.ChangeNow, api.ChangeItem{Program: "node_exporter", Action: "start"}).ID)
		if c.State != api.ChangeSucceeded {
			t.Fatalf("start: %s %s", c.State, stepStates(c))
		}
		waitInventory(t, e, "db-chg", func(i *api.Inventory) bool { return len(i.Exporters) == 1 && !i.Exporters[0].Stopped })
	})

	t.Run("a failed step cancels the rest", func(t *testing.T) {
		// mongosh 9.9.9 is not in the repository; tools go before exporters
		c := waitChange(t, e, apply(api.ChangeNow,
			api.ChangeItem{Program: "node_exporter", Action: "update", Version: "1.8.2", AllowDowngrade: true},
			api.ChangeItem{Program: "mongosh", Action: "install", Version: "9.9.9"}).ID)
		if c.State != api.ChangeFailed || stepStates(c) != "tool_install=FAILED exporter_update=CANCELED" {
			t.Fatalf("%s %q %s", c.State, c.Message, stepStates(c))
		}
		if !strings.Contains(c.Message, "step 1 (tool_install) FAILED") {
			t.Fatalf("message %q", c.Message)
		}
	})

	t.Run("steps run in order", func(t *testing.T) {
		c := waitChange(t, e, apply(api.ChangeNow,
			api.ChangeItem{Program: "node_exporter", Action: "remove"},
			api.ChangeItem{Program: "mongosh", Action: "install"}).ID)
		if c.State != api.ChangeSucceeded || stepStates(c) != "tool_install=SUCCEEDED exporter_remove=SUCCEEDED" {
			t.Fatalf("%s %s %s", c.State, c.Message, stepStates(c))
		}
		if !c.Jobs[1].StartedAt.After(*c.Jobs[0].FinishedAt) && !c.Jobs[1].StartedAt.Equal(*c.Jobs[0].FinishedAt) {
			t.Fatalf("step 2 started %s before step 1 finished %s", c.Jobs[1].StartedAt, c.Jobs[0].FinishedAt)
		}
		if _, ok := fake.installed["node-exporter"]; ok {
			t.Fatal("node-exporter still installed")
		}
	})

	t.Run("maintenance window waits, cancel", func(t *testing.T) {
		start := time.Now().In(time.FixedZone("KST", 9*3600)).Add(2 * time.Hour)
		win := start.Format("15:04") + "-" + start.Add(time.Hour).Format("15:04")
		if _, err := e.op.SetMaintenance(e.ctx, "db-chg", win); err != nil {
			t.Fatal(err)
		}
		waitInventory(t, e, "db-chg", func(i *api.Inventory) bool { return len(i.Exporters) == 0 })
		c := apply(api.ChangeMaintenance, api.ChangeItem{Program: "node_exporter", Action: "install"})
		if c.State != api.ChangePending || c.NotBefore.Before(time.Now().Add(time.Hour)) {
			t.Fatalf("maintenance change: %s from %s", c.State, c.NotBefore)
		}
		// the step's own deadline leaves 5 minutes of the window
		if got := c.NotAfter.Sub(*c.Jobs[0].NotAfter); got != 5*time.Minute {
			t.Fatalf("step not_after %s before the window end, want 5m", got)
		}
		if _, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-chg", When: api.ChangeNow,
			Items: []api.ChangeItem{{Program: "mongosh", Action: "update"}}}); !isStatus(err, 409) {
			t.Fatalf("second change while one is pending: %v", err)
		}
		time.Sleep(500 * time.Millisecond)
		if got, _ := e.op.GetChange(e.ctx, c.ID); got.Jobs[0].State != api.JobPending {
			t.Fatalf("step claimed before the window: %s", got.Jobs[0].State)
		}
		c, err := e.op.CancelChange(e.ctx, c.ID)
		if err != nil || c.State != api.ChangeCanceled || c.Jobs[0].State != api.JobCanceled {
			t.Fatalf("cancel: %+v %v", c, err)
		}
		if _, err := e.op.SetMaintenance(e.ctx, "db-chg", "25:00-26:00"); !isStatus(err, 400) {
			t.Fatalf("bad window: %v", err)
		}
	})

	t.Run("engine remove: stop first, backup tool with it, data kept", func(t *testing.T) {
		fake.mu.Lock()
		fake.installed["mongodb-tools"] = build("mongodb-tools", "100.13.0")
		fake.mu.Unlock() // the agent finds it when the job runs; the inventory may not show it yet
		item := api.ChangeItem{Program: "mongodb", Action: "remove"}
		req := api.ChangeRequest{Hostname: "db-chg", When: api.ChangeNow, Items: []api.ChangeItem{item}}
		p, err := e.op.PlanChange(e.ctx, req)
		if err != nil || len(p.Blocks) != 1 || !strings.Contains(p.Blocks[0], "24시간") {
			t.Fatalf("no backup: %+v %v", p.Blocks, err)
		}
		a, err := e.store.GetAgentByHostname(e.ctx, "db-chg")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		if err := e.store.PutBackup(e.ctx, api.Backup{ID: "b-chg", AgentID: a.ID, Status: api.BackupOK, RecordedAt: now,
			Manifest: api.Manifest{BackupID: "b-chg", Env: api.EnvStg, Hostname: "db-chg", Engine: api.EngineMongoDB,
				StartedAt: now.Add(-2 * time.Hour), FinishedAt: now.Add(-time.Hour)}}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.op.CreateChange(e.ctx, req); !isStatus(err, 428) {
			t.Fatalf("engine remove without confirm: %v", err)
		}
		req.Confirm = "db-chg"
		c, err := e.op.CreateChange(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		c = waitChange(t, e, c.ID)
		if c.State != api.ChangeSucceeded || stepStates(c) != "tool_remove=SUCCEEDED service=SUCCEEDED engine_remove=SUCCEEDED" {
			t.Fatalf("%s %s %s", c.State, c.Message, stepStates(c))
		}
		fake.mu.Lock()
		_, srv := fake.installed["mongodb"]
		_, tools := fake.installed["mongodb-tools"]
		fake.mu.Unlock()
		if srv || tools {
			t.Fatalf("still installed: mongodb %v mongodb-tools %v", srv, tools)
		}
		if !strings.Contains(string(c.Jobs[2].Result), "/data/mongodb") {
			t.Fatalf("result does not name the kept data: %s", c.Jobs[2].Result)
		}
		waitInventory(t, e, "db-chg", func(i *api.Inventory) bool { return len(i.Instances) == 0 })
	})
}

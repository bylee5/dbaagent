package e2e

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
)

// waitRollout waits until the rollout is done.
func waitRollout(t *testing.T, e *env, id string) api.Rollout {
	t.Helper()
	var ro api.Rollout
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		if ro, err = e.op.GetRollout(e.ctx, id); err != nil {
			t.Fatal(err)
		}
		if api.RolloutDone(ro.State) {
			return ro
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("rollout %s did not finish: %s", id, ro.State)
	return ro
}

func rolloutStates(ro api.Rollout) string {
	var out []string
	for _, c := range ro.Changes {
		out = append(out, c.Hostname+"="+c.State)
	}
	return strings.Join(out, " ")
}

// TestRollout runs one program action on three servers (docs/package-view.md 6): one at a
// time, dev before stg before prod; a failure cancels the servers that have not started.
func TestRollout(t *testing.T) {
	e := startController(t, func(c *ctrlcfg.Config) { c.MonitorInterval = ctrlcfg.Duration(100 * time.Millisecond) })
	hosts := []string{"rl-prod", "rl-stg", "rl-dev"}
	envs := []api.Env{api.EnvProd, api.EnvStg, api.EnvDev}
	for i, h := range hosts {
		fake := &fakePkg{
			repos: map[string][]pkgmgr.NEVRA{
				"node-exporter1": {build("node-exporter", "1.8.2"), build("node-exporter", "1.9.1")},
				"dba-agent1":     {build("dba-agent", "0.1.0")},
			},
			installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "0.1.0"), "mongodb": build("mongodb", "8.3.16")},
		}
		cfg := e.agentConfig(t, h, envs[i])
		ctx, cancel := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() {
			done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux", Packages: fake, System: &fakeSystemd{pkg: fake},
				Probe:    func(context.Context, int) error { return nil },
				ToolExec: func(context.Context, string, ...string) ([]byte, error) { return []byte("\n"), nil }})
		}()
		t.Cleanup(func() { cancel(); <-done })
		waitInventory(t, e, h, func(i *api.Inventory) bool { return len(i.Packages) > 0 })
	}
	all := append([]string{"nope"}, hosts...)

	t.Run("plan", func(t *testing.T) {
		req := api.RolloutRequest{Program: "node_exporter", Action: api.ActionInstall, Version: "1.8.2", Hosts: all, When: api.ChangeNow}
		p, err := e.op.PlanRollout(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		var order []string
		for _, tg := range p.Targets {
			order = append(order, tg.Hostname+":"+tg.Excluded)
		}
		if p.Included != 3 || len(p.Blocks) != 0 || p.MaxParallel != 1 ||
			strings.Join(order, " ") != "rl-dev: rl-stg: rl-prod: nope:등록된 서버가 아닙니다" {
			t.Fatalf("plan: %d %v %q", p.Included, p.Blocks, order)
		}
		if !strings.HasPrefix(p.Command, "dbactl rollout apply --program node_exporter --action install --version 1.8.2 --at now --hosts rl-dev,rl-stg,rl-prod") {
			t.Fatalf("command: %s", p.Command)
		}
		p, err = e.op.PlanRollout(e.ctx, api.RolloutRequest{Program: "mongodb", Action: api.ActionStop, Hosts: hosts, When: api.ChangeNow})
		if err != nil || len(p.Blocks) == 0 || !strings.Contains(p.Blocks[0], "롤아웃으로 할 수 없습니다") {
			t.Fatalf("engine stop: %v %v", p.Blocks, err)
		}
		if _, err := e.op.CreateRollout(e.ctx, api.RolloutRequest{Program: "mongodb", Action: api.ActionStop, Hosts: hosts,
			When: api.ChangeNow}); !isStatus(err, 400) {
			t.Fatalf("engine stop created: %v", err)
		}
	})

	t.Run("one at a time, env order", func(t *testing.T) {
		req := api.RolloutRequest{Program: "node_exporter", Action: api.ActionInstall, Version: "1.8.2", Hosts: all, When: api.ChangeNow}
		p, err := e.op.PlanRollout(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if p.ConfirmWith != "" {
			if _, err := e.op.CreateRollout(e.ctx, req); !isStatus(err, 428) {
				t.Fatalf("created without --confirm %s: %v", p.ConfirmWith, err)
			}
			req.Confirm = p.ConfirmWith
		}
		ro, err := e.op.CreateRollout(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(ro.Changes) != 3 || ro.Excluded["nope"] == "" || ro.Changes[0].RolloutID != ro.ID {
			t.Fatalf("created: %+v", ro)
		}
		ro = waitRollout(t, e, ro.ID)
		if ro.State != api.RolloutSucceeded || rolloutStates(ro) != "rl-dev=succeeded rl-stg=succeeded rl-prod=succeeded" {
			t.Fatalf("%s %q %s", ro.State, ro.Message, rolloutStates(ro))
		}
		for i := 1; i < len(ro.Changes); i++ {
			prev, cur := ro.Changes[i-1].Jobs[0], ro.Changes[i].Jobs[0]
			if cur.StartedAt.Before(*prev.FinishedAt) {
				t.Fatalf("%s started %s before %s finished %s", ro.Changes[i].Hostname, cur.StartedAt,
					ro.Changes[i-1].Hostname, prev.FinishedAt)
			}
		}
		if rs, err := e.op.ListRollouts(e.ctx, false, 10); err != nil || len(rs) != 1 || rs[0].ID != ro.ID {
			t.Fatalf("list: %v %v", rs, err)
		}
	})

	t.Run("a failure halts the rest", func(t *testing.T) {
		// 9.9.9 is in no repository: dev fails, stg and prod never start
		req := api.RolloutRequest{Program: "node_exporter", Action: api.ActionUpdate, Version: "9.9.9", Hosts: hosts, When: api.ChangeNow}
		p, err := e.op.PlanRollout(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		req.Confirm = p.ConfirmWith
		ro, err := e.op.CreateRollout(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		ro = waitRollout(t, e, ro.ID)
		if ro.State != api.RolloutFailed || rolloutStates(ro) != "rl-dev=failed rl-stg=canceled rl-prod=canceled" {
			t.Fatalf("%s %q %s", ro.State, ro.Message, rolloutStates(ro))
		}
		if !strings.Contains(ro.Changes[1].Message, "rollout halted: rl-dev failed") || ro.Message != "failed 1, canceled 2" {
			t.Fatalf("messages: %q %q", ro.Changes[1].Message, ro.Message)
		}
	})

	t.Run("busy servers left out, cancel", func(t *testing.T) {
		start := time.Now().In(time.FixedZone("KST", 9*3600)).Add(2 * time.Hour)
		win := start.Format("15:04") + "-" + start.Add(time.Hour).Format("15:04")
		for _, h := range hosts {
			if _, err := e.op.SetMaintenance(e.ctx, h, win); err != nil {
				t.Fatal(err)
			}
		}
		busy, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "rl-stg", When: api.ChangeMaintenance,
			Items: []api.ChangeItem{{Program: "node_exporter", Action: api.ActionStop}}})
		if err != nil {
			t.Fatal(err)
		}
		req := api.RolloutRequest{Program: "node_exporter", Action: api.ActionUpdate, Hosts: hosts, When: api.ChangeMaintenance,
			MaxParallel: 2, ContinueOnFailure: true}
		p, err := e.op.PlanRollout(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		req.Confirm = p.ConfirmWith
		ro, err := e.op.CreateRollout(e.ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if len(ro.Changes) != 2 || !strings.HasPrefix(ro.Excluded["rl-stg"], "진행 중인 배포 "+busy.ID) || ro.MaxParallel != 2 {
			t.Fatalf("created: %d %v", len(ro.Changes), ro.Excluded)
		}
		if rs, err := e.op.ListRollouts(e.ctx, true, 10); err != nil || len(rs) != 1 {
			t.Fatalf("active: %v %v", rs, err)
		}
		ro, err = e.op.CancelRollout(e.ctx, ro.ID)
		if err != nil || ro.State != api.RolloutCanceled || rolloutStates(ro) != "rl-dev=canceled rl-prod=canceled" {
			t.Fatalf("cancel: %v %s", err, rolloutStates(ro))
		}
		if _, err := e.op.CancelRollout(e.ctx, ro.ID); !isStatus(err, 409) {
			t.Fatalf("cancel twice: %v", err)
		}
		if _, err := e.op.CancelChange(e.ctx, busy.ID); err != nil {
			t.Fatal(err)
		}
	})
}

package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// SwitchRepo makes fakePkg a pkgmgr.RepoSwitcher (docs/major-upgrade.md 3).
func (f *fakePkg) SwitchRepo(_ context.Context, from, to string) (pkgmgr.Switch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "switch "+from+" "+to)
	return pkgmgr.Switch{
		Undo: func() error { f.mu.Lock(); f.calls = append(f.calls, "undo "+to); f.mu.Unlock(); return nil },
		Done: func() {},
	}, nil
}

func (f *fakePkg) called(prefix string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			return true
		}
	}
	return false
}

// TestMajorUpgrade runs docs/major-upgrade.md through the controller and an agent with fake
// packages: upgrade_check reports findings and changes nothing, a tool's major is a change
// step, an engine whose checks fail is not touched, the DB backup option is refused, and prod
// needs admin and the host name.
func TestMajorUpgrade(t *testing.T) {
	e := startController(t)
	run := func(host string, env api.Env) *fakePkg {
		fake := &fakePkg{
			repos: map[string][]pkgmgr.NEVRA{
				"mongodb83": {build("mongodb", "8.3.16")}, "mongodb90": {build("mongodb", "9.0.2")},
				"mongosh2": {build("mongosh", "2.14.3")}, "mongosh3": {build("mongosh", "3.0.1")},
			},
			installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "1.0.1"), "mongodb": build("mongodb", "8.3.16"),
				"mongosh": build("mongosh", "2.14.3")},
		}
		cfg := e.agentConfig(t, host, env)
		ctx, cancel := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() {
			done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux", Packages: fake, System: &fakeSystemd{pkg: fake},
				Probe:    func(context.Context, int) error { return nil },
				ToolExec: func(context.Context, string, ...string) ([]byte, error) { return []byte("2.14.3\n"), nil }})
		}()
		t.Cleanup(func() { cancel(); <-done })
		waitInventory(t, e, host, func(i *api.Inventory) bool { return len(i.Packages) > 0 })
		return fake
	}
	fake := run("db-maj", api.EnvStg)

	check := func(program, repo string) (api.MajorResult, api.Job) {
		t.Helper()
		params, _ := json.Marshal(api.MajorParams{Program: program, Repo: repo})
		j, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-maj", Type: "upgrade_check", Params: params})
		if err != nil {
			t.Fatal(err)
		}
		d := waitJob(t, e, j.ID)
		var r api.MajorResult
		if d.Job.State != api.JobSucceeded || json.Unmarshal(d.Job.Result, &r) != nil {
			t.Fatalf("upgrade_check %s %s: %s %s %s", program, repo, d.Job.State, d.Job.Message, d.Job.Result)
		}
		return r, d.Job
	}

	t.Run("upgrade_check", func(t *testing.T) {
		r, _ := check("mongosh", "mongosh3")
		if !r.OK || r.FromRepo != "mongosh2" || r.To != "2:3.0.1-1.DBA" || r.Changed {
			t.Fatalf("mongosh: %+v", r)
		}
		// the engine here is not managed by the agent: blocked, nothing changed
		r, _ = check("mongodb", "mongodb90")
		if r.OK || !hasFinding(r, api.FindingBlock, "managed") {
			t.Fatalf("mongodb: %+v", r)
		}
		r, _ = check("mongodb", "mongodb83")
		if r.OK || !hasFinding(r, api.FindingBlock, "path") {
			t.Fatalf("same major: %+v", r)
		}
		if fake.called("switch") || fake.installed["mongosh"].Version != "2.14.3" {
			t.Fatalf("a check changed the host: %v", fake.calls)
		}
	})

	t.Run("tool major as a change step", func(t *testing.T) {
		p, err := e.op.PlanChange(e.ctx, api.ChangeRequest{Hostname: "db-maj", When: api.ChangeNow, Confirm: "db-maj",
			Items: []api.ChangeItem{{Program: "mongosh", Action: api.ActionMajor}}})
		if err != nil || len(p.Blocks) > 0 || len(p.Steps) != 1 || p.Steps[0].Type != "major_upgrade" ||
			!strings.Contains(p.Command, "--item mongosh:major") {
			t.Fatalf("plan %+v %v", p, err)
		}
		c, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-maj", When: api.ChangeNow, Confirm: "db-maj",
			Items: []api.ChangeItem{{Program: "mongosh", Action: api.ActionMajor, Repo: "mongosh3"}}})
		if err != nil {
			t.Fatal(err)
		}
		c = waitChange(t, e, c.ID)
		if c.State != api.ChangeSucceeded || fake.installed["mongosh"].Version != "3.0.1" || !fake.called("switch mongosh2 mongosh3") {
			t.Fatalf("change %s %s %s %v", c.State, c.Message, stepStates(c), fake.calls)
		}
		// the inventory now names the new major's repository for updates
		waitInventory(t, e, "db-maj", func(i *api.Inventory) bool {
			for _, p := range i.Packages {
				if p.Name == "mongosh" {
					return p.EVR == "2:3.0.1-1.DBA"
				}
			}
			return false
		})
	})

	t.Run("engine whose checks fail is not touched", func(t *testing.T) {
		c, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-maj", When: api.ChangeNow, Confirm: "db-maj",
			Items: []api.ChangeItem{{Program: "mongodb", Action: api.ActionMajor}}})
		if err != nil || c.Steps[0].MinLeftMinutes != 60 {
			t.Fatalf("%+v %v", c, err)
		}
		c = waitChange(t, e, c.ID)
		if c.State == api.ChangeSucceeded || !strings.Contains(c.Jobs[0].Message, "nothing was changed") ||
			fake.installed["mongodb"].Version != "8.3.16" || fake.called("remove") {
			t.Fatalf("change %s %q %v", c.State, c.Jobs[0].Message, fake.calls)
		}
	})

	t.Run("major_upgrade only as a change step", func(t *testing.T) {
		params, _ := json.Marshal(api.MajorParams{Program: "mongosh", Repo: "mongosh3"})
		_, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-maj", Type: "major_upgrade", Params: params, Confirm: "db-maj"})
		if !isStatus(err, 400) || !strings.Contains(err.Error(), "change step") {
			t.Fatalf("direct job: %v", err)
		}
	})

	t.Run("db backup option is refused", func(t *testing.T) {
		req := api.ChangeRequest{Hostname: "db-maj", When: api.ChangeNow, DBBackup: true,
			Items: []api.ChangeItem{{Program: "mongodb", Action: api.ActionMajor}}}
		p, err := e.op.PlanChange(e.ctx, req)
		if err != nil || len(p.Blocks) != 1 || !strings.Contains(p.Blocks[0], "변경 전 수동 DB백업은 아직 지원하지 않습니다") ||
			!strings.HasSuffix(p.Command, " --db-backup") {
			t.Fatalf("plan %+v %v", p, err)
		}
		if _, err := e.op.CreateChange(e.ctx, req); !isStatus(err, 400) {
			t.Fatalf("created: %v", err)
		}
	})

	t.Run("prod needs admin and the host name", func(t *testing.T) {
		run("db-maj-prod", api.EnvProd)
		p, err := e.op.PlanChange(e.ctx, api.ChangeRequest{Hostname: "db-maj-prod", When: api.ChangeNow,
			Items: []api.ChangeItem{{Program: "mongodb", Action: api.ActionMajor, Repo: "mongodb90"}}})
		if err != nil || p.MinRole != api.RoleAdmin || !p.NeedConfirm {
			t.Fatalf("plan %+v %v", p, err)
		}
		params, _ := json.Marshal(api.FCVParams{})
		if _, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-maj-prod", Type: "mongodb_fcv", Params: params}); !isStatus(err, 428) {
			t.Fatalf("mongodb_fcv without confirm: %v", err)
		}
	})
}

func hasFinding(r api.MajorResult, level, code string) bool {
	for _, f := range r.Findings {
		if f.Level == level && f.Code == code {
			return true
		}
	}
	return false
}

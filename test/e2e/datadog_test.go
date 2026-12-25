package e2e

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/server"
)

// TestDatadog installs datadog-agent through a change (docs/package-view.md 2.2): blocked
// without an API key, then datadog.yaml is written from the vault's key during the install
// job, kept on update, and the service is checked with datadog-agent health.
func TestDatadog(t *testing.T) {
	e := startController(t, func(c *ctrlcfg.Config) { c.Datadog.Site = "datadoghq.eu" })
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"datadog-agent7": {build("datadog-agent", "7.60.0"), build("datadog-agent", "7.61.0")},
			"dba-agent1":     {build("dba-agent", "0.1.0")},
		},
		installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "0.1.0")},
	}
	sys := &fakeSystemd{pkg: fake}
	yaml := filepath.Join(t.TempDir(), "datadog.yaml")
	var health atomic.Int32
	cfg := e.agentConfig(t, "db-dd", api.EnvStg)
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux", Packages: fake, System: sys, DatadogConfig: yaml,
			Probe: func(context.Context, int) error { return nil },
			ToolExec: func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "datadog-agent" && len(args) == 1 && args[0] == "health" {
					health.Add(1)
					return []byte("Agent health: PASS\n"), nil
				}
				return []byte("\n"), nil
			}})
	}()
	t.Cleanup(func() { cancel(); <-done })
	waitInventory(t, e, "db-dd", func(i *api.Inventory) bool { return len(i.Packages) > 0 })

	for _, typ := range server.SDTypes() {
		if typ == "datadog-agent" {
			t.Fatal("datadog-agent is a Prometheus target type")
		}
	}
	install := api.ChangeRequest{Hostname: "db-dd", When: api.ChangeNow,
		Items: []api.ChangeItem{{Program: "datadog-agent", Action: api.ActionInstall, Version: "7.60.0"}}}
	p, err := e.op.PlanChange(e.ctx, install)
	if err != nil || len(p.Blocks) != 1 || !strings.Contains(p.Blocks[0], "Datadog API 키가 없습니다") {
		t.Fatalf("no key: %v %v", p.Blocks, err)
	}
	st, err := e.op.DatadogStatus(e.ctx)
	if err != nil || st.KeySet || st.Site != "datadoghq.eu" {
		t.Fatalf("status: %+v %v", st, err)
	}
	if _, err := e.op.SetDatadogKey(e.ctx, "short"); !isStatus(err, 400) {
		t.Fatalf("short key: %v", err)
	}
	const key = "0123456789abcdef0123456789abcdef"
	if st, err = e.op.SetDatadogKey(e.ctx, key); err != nil || !st.KeySet || st.Version != 1 {
		t.Fatalf("set: %+v %v", st, err)
	}
	b, _ := json.Marshal(st)
	if strings.Contains(string(b), key) {
		t.Fatal("status carries the key")
	}

	c, err := e.op.CreateChange(e.ctx, install)
	if err != nil {
		t.Fatal(err)
	}
	if c = waitChange(t, e, c.ID); c.State != api.ChangeSucceeded {
		t.Fatalf("install: %s %s %s", c.State, c.Message, stepStates(c))
	}
	conf, err := os.ReadFile(yaml)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`api_key: "` + key + `"`, `site: "datadoghq.eu"`, `hostname: "db-dd"`, `"env:stg"`} {
		if !strings.Contains(string(conf), want) {
			t.Fatalf("datadog.yaml lacks %s:\n%s", want, conf)
		}
	}
	if d, err := e.op.GetJob(e.ctx, c.Jobs[0].ID); err != nil || !strings.Contains(string(d.Job.Result), `"config":"written"`) {
		t.Fatalf("install result: %s %v", d.Job.Result, err)
	}
	if health.Load() == 0 || !sys.enabled["datadog-agent.service"] {
		t.Fatalf("health %d, enabled %v", health.Load(), sys.enabled)
	}
	waitInventory(t, e, "db-dd", func(i *api.Inventory) bool {
		for _, x := range i.Exporters {
			if x.Name == "datadog-agent" && x.Active {
				return true
			}
		}
		return false
	})

	// stop and start: the start is checked with health
	for _, act := range []string{api.ActionStop, api.ActionStart} {
		c, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-dd", When: api.ChangeNow,
			Items: []api.ChangeItem{{Program: "datadog-agent", Action: act}}})
		if err != nil {
			t.Fatal(err)
		}
		if c = waitChange(t, e, c.ID); c.State != api.ChangeSucceeded {
			t.Fatalf("%s: %s %s", act, c.State, stepStates(c))
		}
		// the next action is planned from the inventory: wait until it shows this one
		running := act == api.ActionStart
		waitInventory(t, e, "db-dd", func(i *api.Inventory) bool {
			for _, x := range i.Exporters {
				if x.Name == "datadog-agent" && x.Active == running && x.Stopped == !running {
					return true
				}
			}
			return false
		})
	}

	// update: the file someone edited is kept
	if err := os.WriteFile(yaml, []byte("api_key: edited\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	c, err = e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-dd", When: api.ChangeNow,
		Items: []api.ChangeItem{{Program: "datadog-agent", Action: api.ActionUpdate}}})
	if err != nil {
		t.Fatal(err)
	}
	if c = waitChange(t, e, c.ID); c.State != api.ChangeSucceeded {
		t.Fatalf("update: %s %s", c.State, stepStates(c))
	}
	if d, _ := e.op.GetJob(e.ctx, c.Jobs[0].ID); !strings.Contains(string(d.Job.Result), `"config":"kept"`) {
		t.Fatalf("update result: %s", d.Job.Result)
	}
	if b, _ := os.ReadFile(yaml); string(b) != "api_key: edited\n" {
		t.Fatalf("datadog.yaml replaced: %s", b)
	}
	if fake.installed["datadog-agent"].Version != "7.61.0" {
		t.Fatalf("installed: %+v", fake.installed["datadog-agent"])
	}
}

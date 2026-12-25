package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// TestToolUpdate: the inventory shows a newer MySQL Shell, tool_update installs it (prod needs
// confirm), and it never goes below what the server needs (D15).
func TestToolUpdate(t *testing.T) {
	e := startController(t)
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"mysqlsh": {build("mysql-shell", "8.4.4"), build("mysql-shell", "8.4.6"), build("mysql-shell", "9.1.0")},
		},
		installed: map[string]pkgmgr.NEVRA{"mysql": build("mysql", "8.4.6"), "mysql-shell": build("mysql-shell", "8.4.6")},
	}
	version := func(_ context.Context, name string, _ ...string) ([]byte, error) {
		n, _ := fake.Installed(context.Background(), "mysql-shell")
		if !strings.HasSuffix(name, "mysqlsh") || n == nil {
			return nil, errors.New(name + ": not found")
		}
		return []byte("mysqlsh   Ver " + n.Version + " for Linux on x86_64\n"), nil
	}
	cfg := e.agentConfig(t, "db-tool", api.EnvProd)
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux", Packages: fake, System: &fakeSystemd{pkg: fake}, ToolExec: version})
	}()
	t.Cleanup(func() { cancel(); <-done })

	shell := func(inv *api.Inventory) api.InstalledPackage {
		for _, p := range inv.Packages {
			if p.Name == "mysql-shell" {
				return p
			}
		}
		return api.InstalledPackage{}
	}
	waitInventory(t, e, "db-tool", func(i *api.Inventory) bool { return shell(i).Latest == "2:9.1.0-1.DBA" })

	if _, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-tool", Type: "tool_update"}); !isStatus(err, 428) {
		t.Fatalf("prod without confirm: %v", err)
	}
	j, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-tool", Type: "tool_update", Confirm: "db-tool"})
	if err != nil {
		t.Fatal(err)
	}
	d := waitJob(t, e, j.ID)
	var res api.ToolUpdateResult
	if d.Job.State != api.JobSucceeded || json.Unmarshal(d.Job.Result, &res) != nil || len(res.Tools) != 1 {
		t.Fatalf("tool_update: %s %s %s", d.Job.State, d.Job.Message, d.Job.Result)
	}
	if c := res.Tools[0]; c.Tool != "mysql-shell" || c.From != "2:8.4.6-1.DBA" || c.To != "2:9.1.0-1.DBA" || !c.Changed ||
		!strings.Contains(c.Reported, "Ver 9.1.0") || c.Repo != "mysqlsh" {
		t.Fatalf("change: %+v", c)
	}
	waitInventory(t, e, "db-tool", func(i *api.Inventory) bool { return shell(i).EVR == "2:9.1.0-1.DBA" })

	// below the server's version: refused at precheck, nothing installed
	j, err = e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-tool", Type: "tool_update", Confirm: "db-tool",
		Params: json.RawMessage(`{"tool":"mysql-shell","version":"8.4.4","allow_downgrade":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	if d := waitJob(t, e, j.ID); d.Job.State != api.JobFailed || !strings.Contains(d.Job.Message, "D15") {
		t.Fatalf("below the server: %s %s", d.Job.State, d.Job.Message)
	}
	if n, _ := fake.Installed(context.Background(), "mysql-shell"); n.Version != "9.1.0" {
		t.Fatalf("installed after the refusal: %s", n.Version)
	}
}

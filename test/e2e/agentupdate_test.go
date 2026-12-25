package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// InstallCommand makes fakePkg usable for agent_update.
func (f *fakePkg) InstallCommand(_ context.Context, repo string, pkgs ...pkgmgr.NEVRA) ([]string, error) {
	return append([]string{"dnf", "install", repo}, pkgs[0].String()), nil
}

// fakeSystemd "runs" dnf by installing the build in fakePkg and then stops the agent, the
// way the rpm's %postun restarts the service.
type fakeSystemd struct {
	pkg     *fakePkg
	mu      sync.Mutex
	stop    func() // stops the current agent process
	units   []string
	restart int
	enabled map[string]bool
}

func (s *fakeSystemd) EnableNow(_ context.Context, unit string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled == nil {
		s.enabled = map[string]bool{}
	}
	s.enabled[unit] = true
	return nil
}

func (s *fakeSystemd) UnitStatus(_ context.Context, unit string) (bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.enabled[unit], s.enabled[unit]
}

func (s *fakeSystemd) Available() error { return nil }

func (s *fakeSystemd) Control(context.Context, string, string) error { return nil }

func (s *fakeSystemd) Launch(_ context.Context, unit, _ string, argv []string) error {
	s.mu.Lock()
	s.units = append(s.units, unit)
	stop := s.stop
	s.mu.Unlock()
	spec := argv[len(argv)-1] // dba-agent-2:0.2.0-1.DBA.x86_64
	ver := strings.TrimSuffix(strings.TrimPrefix(spec, "dba-agent-2:"), "-1.DBA.x86_64")
	s.pkg.mu.Lock()
	s.pkg.installed["dba-agent"] = build("dba-agent", ver)
	s.pkg.mu.Unlock()
	go stop()
	return nil
}

func (s *fakeSystemd) UnitState(context.Context, string) (bool, bool, error) {
	return false, false, nil
}
func (s *fakeSystemd) UnitLog(context.Context, string) string { return "" }
func (s *fakeSystemd) RestartAgent(context.Context) error {
	s.mu.Lock()
	s.restart++
	stop := s.stop
	s.mu.Unlock()
	go stop()
	return nil
}

func TestAgentUpdateAcrossRestart(t *testing.T) {
	e := startController(t)
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"dba-agent1": {build("dba-agent", "0.1.0"), build("dba-agent", "0.2.0")},
		},
		installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "0.1.0")},
	}
	sys := &fakeSystemd{pkg: fake}
	cfg := e.agentConfig(t, "db-upd", api.EnvDev)

	// run starts an agent process with the given version; it returns when that process ends
	run := func(version string) <-chan error {
		ctx, cancel := context.WithCancel(e.ctx)
		sys.mu.Lock()
		sys.stop = cancel
		sys.mu.Unlock()
		done := make(chan error, 1)
		go func() {
			done <- agent.RunWith(ctx, cfg, logger().With("v", version), agent.Options{GOOS: "linux", Packages: fake, System: sys, Version: version})
		}()
		t.Cleanup(cancel)
		return done
	}
	first := run("0.1.0")
	waitFor(t, func() bool { return agentVersion(t, e, "db-upd") == "0.1.0" })

	// a downgrade needs allow_downgrade; an unknown version fails in precheck
	if j := createAndWait(t, e, "db-upd", `{"version":"9.9.9"}`); j.State != api.JobFailed || !strings.Contains(j.Message, "is not in dba-agent1") {
		t.Fatalf("unknown version: %s %s", j.State, j.Message)
	}

	j, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: "db-upd", Type: "agent_update"})
	if err != nil {
		t.Fatal(err)
	}
	select { // the "package" stops the old agent
	case <-first:
	case <-time.After(10 * time.Second):
		t.Fatal("old agent was not stopped")
	}
	if got, _ := e.op.GetJob(e.ctx, j.ID); got.Job.State != api.JobRunning {
		t.Fatalf("after handoff the job must still be RUNNING, got %s %s", got.Job.State, got.Job.Message)
	}

	run("0.2.0") // the new binary
	d := waitJob(t, e, j.ID)
	if d.Job.State != api.JobSucceeded {
		t.Fatalf("agent_update: %s %s", d.Job.State, d.Job.Message)
	}
	var res struct {
		From, To string
		Changed  bool
	}
	_ = json.Unmarshal(d.Job.Result, &res)
	if res.From != "2:0.1.0-1.DBA" || res.To != "2:0.2.0-1.DBA" || !res.Changed {
		t.Fatalf("result: %s", d.Job.Result)
	}
	waitFor(t, func() bool { return agentVersion(t, e, "db-upd") == "0.2.0" })
	if len(sys.units) != 1 || !strings.HasPrefix(sys.units[0], "dba-agent-update-j-") {
		t.Fatalf("units: %v", sys.units)
	}

	// already current: nothing launched
	if j := createAndWait(t, e, "db-upd", ``); j.State != api.JobSucceeded || !strings.Contains(strings.ReplaceAll(string(j.Result), " ", ""), `"changed":false`) {
		t.Fatalf("no-op update: %s %s", j.State, j.Result)
	}
	if j := createAndWait(t, e, "db-upd", `{"version":"0.1.0"}`); j.State != api.JobFailed || !strings.Contains(j.Message, "allow_downgrade") {
		t.Fatalf("downgrade without allow: %s %s", j.State, j.Message)
	}
	if len(sys.units) != 1 {
		t.Fatalf("units: %v", sys.units)
	}
}

func agentVersion(t *testing.T, e *env, host string) string {
	t.Helper()
	as, err := e.op.ListAgents(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.Hostname == host {
			return a.AgentVersion
		}
	}
	return ""
}

func createAndWait(t *testing.T, e *env, host, params string) api.Job {
	t.Helper()
	req := api.CreateJobRequest{Hostname: host, Type: "agent_update"}
	if params != "" {
		req.Params = json.RawMessage(params)
	}
	j, err := e.op.CreateJob(e.ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return waitJob(t, e, j.ID).Job
}

func waitJob(t *testing.T, e *env, id string) api.JobDetail {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	d, err := e.op.WaitJob(ctx, id, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func (s *fakeSystemd) DisableNow(_ context.Context, unit string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enabled == nil {
		s.enabled = map[string]bool{}
	}
	s.enabled[unit] = false
	return nil
}

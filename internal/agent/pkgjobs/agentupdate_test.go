package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// agentPkg is a package manager whose dnf runs in a fake transient unit.
type agentPkg struct {
	toolPkg
	switches, settles []string
	undone            bool
}

func (f *agentPkg) SwitchRepo(_ context.Context, from, to string) (pkgmgr.Switch, error) {
	f.switches = append(f.switches, from+">"+to)
	return pkgmgr.Switch{Undo: func() error { f.undone = true; return nil }, Done: func() {}}, nil
}

func (f *agentPkg) SettleSwitch(from, to string, keep bool) error {
	s := from + ">" + to + " drop-old"
	if !keep {
		s = from + ">" + to + " put-back"
	}
	f.settles = append(f.settles, s)
	return nil
}

func (f *agentPkg) InstallCommand(_ context.Context, repo string, pkgs ...pkgmgr.NEVRA) ([]string, error) {
	return []string{"dnf", "install", repo, pkgs[0].String()}, nil
}

// agentSys runs the launched dnf: it installs (or fails) at once, and a restart request ends
// the old process (cancel).
type agentSys struct {
	System
	pkg      *agentPkg
	fail     bool
	launched []string
	cancel   context.CancelFunc
}

func (s *agentSys) Available() error { return nil }
func (s *agentSys) Launch(_ context.Context, unit, _ string, argv []string) error {
	s.launched = append(s.launched, strings.Join(argv, " "))
	if !s.fail {
		v := argv[len(argv)-1]
		for _, n := range s.pkg.repos[argv[2]] {
			if n.String() == v {
				s.pkg.installed[n.Name] = n
			}
		}
	}
	return nil
}
func (s *agentSys) UnitState(context.Context, string) (bool, bool, error) { return false, s.fail, nil }
func (s *agentSys) UnitLog(context.Context, string) string                { return "dnf: no space left" }
func (s *agentSys) RestartAgent(context.Context) error {
	s.cancel()
	return nil
}

func TestAgentUpdateMajor(t *testing.T) {
	newHost := func(fail bool) (*agentPkg, *agentSys, AgentUpdate) {
		f := &agentPkg{toolPkg: toolPkg{
			repos: map[string][]pkgmgr.NEVRA{
				"dba-agent1": {nv("dba-agent", "1.3.0"), nv("dba-agent", "1.4.0")},
				"dba-agent2": {nv("dba-agent", "2.0.0"), nv("dba-agent", "2.0.1")},
			},
			installed: map[string]pkgmgr.NEVRA{"dba-agent": nv("dba-agent", "1.3.0")},
		}}
		s := &agentSys{pkg: f, fail: fail}
		return f, s, AgentUpdate{Pkg: f, Cmd: f, Sys: s, Running: "1.3.0", Poll: time.Millisecond, RestartWait: time.Second}
	}
	job := func(p string) api.Job { return api.Job{ID: "j-1", Type: "agent_update", Params: json.RawMessage(p)} }
	// run runs the job until the old process hands it off, and returns the saved state.
	run := func(h AgentUpdate, s *agentSys, j api.Job) (json.RawMessage, error) {
		var saved json.RawMessage
		ctx, cancel := context.WithCancel(jobrunner.WithCheckpoint(context.Background(), func(b json.RawMessage) error {
			saved = b
			return nil
		}))
		defer cancel()
		s.cancel = cancel
		_, err := h.Run(ctx, j, func(string, float64) {})
		return saved, err
	}

	t.Run("prechecks", func(t *testing.T) {
		_, _, h := newHost(false)
		ctx := context.Background()
		if err := h.Precheck(ctx, job(`{"repo":"dba-agent2"}`), nil); err != nil {
			t.Fatal(err)
		}
		for p, want := range map[string]string{
			`{"repo":"mysql97"}`:                      "not a repository of dba-agent",
			`{"repo":"dba-agent3"}`:                   "no dba-agent builds in dba-agent3",
			`{"repo":"dba-agent2","version":"1.4.0"}`: "1.4.0 is not in dba-agent2",
			`{"version":"2.0.0"}`:                     "2.0.0 is not in dba-agent1",
		} {
			if err := h.Precheck(ctx, job(p), nil); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", p, err, want)
			}
		}
	})

	t.Run("major update resumes in the new agent", func(t *testing.T) {
		f, s, h := newHost(false)
		state, err := run(h, s, job(`{"repo":"dba-agent2"}`))
		if !errors.Is(err, jobrunner.ErrHandoff) {
			t.Fatalf("run: %v", err)
		}
		if strings.Join(f.switches, ",") != "dba-agent1>dba-agent2" || len(s.launched) != 1 ||
			!strings.Contains(s.launched[0], "install dba-agent2 dba-agent-2:2.0.1") || f.undone {
			t.Fatalf("switches %v launched %v undone %v", f.switches, s.launched, f.undone)
		}
		h.Running = "2.0.1"
		out, err := h.Resume(context.Background(), job(`{}`), state, func(string, float64) {})
		if err != nil {
			t.Fatal(err)
		}
		var r AgentUpdateResult
		_ = json.Unmarshal(out, &r)
		if !r.Changed || r.FromRepo != "dba-agent1" || r.ToRepo != "dba-agent2" || r.To != "2:2.0.1-1.DBA" {
			t.Fatalf("result %+v", r)
		}
		if strings.Join(f.settles, ",") != "dba-agent1>dba-agent2 drop-old,dba-agent1>dba-agent2 drop-old" {
			t.Fatalf("settles %v", f.settles)
		}
		// later updates use the new major's repository
		if err := h.Precheck(context.Background(), job(`{}`), nil); err != nil {
			t.Fatal(err)
		}
		pl, _ := h.plan(context.Background(), job(`{}`))
		if pl.repo != "dba-agent2" || pl.major() {
			t.Fatalf("plan after the major: %+v", pl)
		}
	})

	t.Run("failed dnf puts the old repository back", func(t *testing.T) {
		f, s, h := newHost(true)
		_, err := run(h, s, job(`{"repo":"dba-agent2"}`))
		if err == nil || !strings.Contains(err.Error(), "no space left") || !f.undone {
			t.Fatalf("err %v undone %v", err, f.undone)
		}
	})

	t.Run("resume with nothing installed puts the old repository back", func(t *testing.T) {
		f, _, h := newHost(false)
		state, _ := json.Marshal(updateState{From: "2:1.3.0-1.DBA", To: "2:2.0.1-1.DBA", ToVersion: "2.0.1", Unit: "u",
			FromRepo: "dba-agent1", ToRepo: "dba-agent2"})
		_, err := h.Resume(context.Background(), job(`{}`), state, func(string, float64) {})
		if err == nil || strings.Join(f.settles, ",") != "dba-agent1>dba-agent2 put-back" {
			t.Fatalf("err %v settles %v", err, f.settles)
		}
	})

	t.Run("ordinary update does not switch", func(t *testing.T) {
		f, s, h := newHost(false)
		_, err := run(h, s, job(`{}`))
		if !errors.Is(err, jobrunner.ErrHandoff) || len(f.switches) != 0 || len(f.settles) != 0 ||
			!strings.Contains(s.launched[0], "install dba-agent1 dba-agent-2:1.4.0") {
			t.Fatalf("err %v switches %v settles %v launched %v", err, f.switches, f.settles, s.launched)
		}
	})
}

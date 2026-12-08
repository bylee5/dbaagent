package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// InstallCommander returns the dnf command line that installs pkgs (see pkgmgr.Dnf).
type InstallCommander interface {
	InstallCommand(ctx context.Context, repo string, pkgs ...pkgmgr.NEVRA) ([]string, error)
}

// AgentUpdate updates dba-agent from repository dba-agent0 (DESIGN 5.1).
//
// The package's %postun restarts the service while dnf is still running, so dnf runs in a
// transient systemd unit, not as a child of the agent. The job is checkpointed first; the old
// agent hands it off when it is stopped, and the new one resumes it, checks that it runs the
// target version and reports the job.
type AgentUpdate struct {
	Pkg     pkgmgr.Provider
	Cmd     InstallCommander
	Sys     System
	Running string // the running agent's version (buildinfo.Version)
	Poll    time.Duration
	// RestartWait is how long to wait for systemd to stop this process after the package
	// is replaced or a restart was requested.
	RestartWait time.Duration
}

// AgentUpdateParams are the params of an agent_update job.
type AgentUpdateParams struct {
	Version        string `json:"version,omitempty"` // 0.2.0, 0.2.0-1.DBA or 2:0.2.0-1.DBA; default latest
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
}

// AgentUpdateResult is the result of an agent_update job.
type AgentUpdateResult struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Changed bool   `json:"changed"`
}

type updateState struct {
	From      string `json:"from"`
	To        string `json:"to"`
	ToVersion string `json:"to_version"`
	Unit      string `json:"unit"`
	Restarts  int    `json:"restarts"`
}

func (h AgentUpdate) poll() time.Duration {
	if h.Poll > 0 {
		return h.Poll
	}
	return 2 * time.Second
}

func (h AgentUpdate) restartWait() time.Duration {
	if h.RestartWait > 0 {
		return h.RestartWait
	}
	return 2 * time.Minute
}

// plan picks the target build and returns it with the installed one.
func (h AgentUpdate) plan(ctx context.Context, j api.Job) (target, installed pkgmgr.NEVRA, err error) {
	var p AgentUpdateParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return target, installed, fmt.Errorf("params: %w", err)
		}
	}
	inst, err := h.Pkg.Installed(ctx, catalog.AgentPackage)
	if err != nil {
		return target, installed, err
	}
	if inst == nil {
		return target, installed, errors.New("dba-agent is not installed from its rpm; update it by hand")
	}
	vs, err := h.Pkg.Versions(ctx, catalog.AgentRepo, catalog.AgentPackage)
	if err != nil {
		return target, installed, err
	}
	if len(vs) == 0 {
		return target, installed, fmt.Errorf("no %s builds in %s", catalog.AgentPackage, catalog.AgentRepo)
	}
	if p.Version == "" {
		target = vs[len(vs)-1]
	} else {
		found := false
		for _, v := range vs {
			if v.MatchVersion(p.Version) {
				target, found = v, true // the newest match wins (list is oldest first)
			}
		}
		if !found {
			return target, installed, fmt.Errorf("%s %s is not in %s", catalog.AgentPackage, p.Version, catalog.AgentRepo)
		}
	}
	if pkgmgr.CompareEVR(target, *inst) < 0 && !p.AllowDowngrade {
		return target, installed, fmt.Errorf("%s is older than the installed %s; set allow_downgrade", target.EVR(), inst.EVR())
	}
	return target, *inst, nil
}

func (h AgentUpdate) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if err := h.Sys.Available(); err != nil {
		return err
	}
	_, _, err := h.plan(ctx, j)
	return err
}

func (h AgentUpdate) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	target, inst, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	if inst.SameBuild(target) && h.Running == target.Version {
		return json.Marshal(AgentUpdateResult{From: inst.EVR(), To: target.EVR()})
	}
	argv, err := h.Cmd.InstallCommand(ctx, catalog.AgentRepo, target)
	if err != nil {
		return nil, err
	}
	st := updateState{From: inst.EVR(), To: target.EVR(), ToVersion: target.Version, Unit: unitName(j.ID)}
	if err := jobrunner.Checkpoint(ctx, st); err != nil {
		return nil, err
	}
	if inst.SameBuild(target) {
		// installed already (e.g. by hand) but this process is older: only restart
		return nil, h.restart(ctx, prog, st)
	}
	if err := h.Sys.Launch(ctx, st.Unit, "dba-agent update to "+target.EVR()+" (job "+j.ID+")", argv); err != nil {
		return nil, err
	}
	prog(fmt.Sprintf("installing %s in %s; the agent restarts when the package is replaced", target.EVR(), st.Unit), -1)
	if err := h.waitUnit(ctx, st.Unit, 15*time.Minute); err != nil {
		return nil, err // ErrHandoff when this process is being stopped
	}
	// dnf finished and this process is still running: the package did not restart the service
	return nil, h.restart(ctx, prog, st)
}

// Resume runs in the new agent process.
func (h AgentUpdate) Resume(ctx context.Context, _ api.Job, state json.RawMessage, prog jobrunner.Progress) (json.RawMessage, error) {
	var st updateState
	if err := json.Unmarshal(state, &st); err != nil {
		return nil, fmt.Errorf("checkpoint: %w", err)
	}
	// the agent may have restarted for another reason while dnf was still running
	if err := h.waitUnit(ctx, st.Unit, 15*time.Minute); err != nil {
		return nil, err
	}
	inst, err := h.Pkg.Installed(ctx, catalog.AgentPackage)
	if err != nil {
		return nil, err
	}
	if inst == nil || inst.EVR() != st.To {
		got := "nothing"
		if inst != nil {
			got = inst.EVR()
		}
		return nil, fmt.Errorf("dba-agent %s is installed, wanted %s", got, st.To)
	}
	if h.Running != st.ToVersion {
		if st.Restarts >= 2 {
			return nil, fmt.Errorf("dba-agent %s is installed but the agent still runs %s after %d restarts", st.To, h.Running, st.Restarts)
		}
		return nil, h.restart(ctx, prog, st)
	}
	prog("running "+h.Running, 1)
	return json.Marshal(AgentUpdateResult{From: st.From, To: st.To, Changed: st.From != st.To})
}

func (AgentUpdate) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// waitUnit waits for the transient unit to finish. It returns ErrHandoff if this process is
// being stopped meanwhile, and the unit's log if it failed.
func (h AgentUpdate) waitUnit(ctx context.Context, unit string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		if ctx.Err() != nil {
			return jobrunner.ErrHandoff
		}
		running, failed, err := h.Sys.UnitState(context.WithoutCancel(ctx), unit)
		switch {
		case err != nil:
			return fmt.Errorf("unit %s: %w", unit, err)
		case failed:
			return fmt.Errorf("%s failed:\n%s", unit, h.Sys.UnitLog(context.WithoutCancel(ctx), unit))
		case !running:
			return nil
		case time.Now().After(deadline):
			return fmt.Errorf("%s still running after %s", unit, limit)
		}
		select {
		case <-ctx.Done():
			return jobrunner.ErrHandoff
		case <-time.After(h.poll()):
		}
	}
}

// restart asks systemd to restart the agent and hands the job to the next process.
func (h AgentUpdate) restart(ctx context.Context, prog jobrunner.Progress, st updateState) error {
	st.Restarts++
	if err := jobrunner.Checkpoint(ctx, st); err != nil {
		return err
	}
	prog("restarting the agent to run "+st.To, -1)
	if err := h.Sys.RestartAgent(ctx); err != nil {
		return fmt.Errorf("restart: %w", err)
	}
	select {
	case <-ctx.Done():
		return jobrunner.ErrHandoff
	case <-time.After(h.restartWait()):
		return errors.New("systemd did not restart the agent")
	}
}

// unitName derives a unit name from the job ID (j-20261208T041248-cc99c4e5).
func unitName(jobID string) string {
	return "dba-agent-update-" + strings.ToLower(strings.NewReplacer(":", "", "/", "").Replace(jobID))
}

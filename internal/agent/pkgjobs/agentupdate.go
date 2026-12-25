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

// AgentUpdate updates dba-agent from the repository of its installed major (dba-agent1 for
// 1.x; DESIGN 5.1), or moves it to a higher major's repository (params repo, dba-agent2;
// docs/major-upgrade.md 11).
//
// The package's %postun restarts the service while dnf is still running, so dnf runs in a
// transient systemd unit, not as a child of the agent. The job is checkpointed first; the old
// agent hands it off when it is stopped, and the new one resumes it, checks that it runs the
// target version and reports the job. A major update switches the repository first
// (pkgmgr.SwitchRepo); the old repository comes back when dnf fails or installs something
// else, and is dropped once the new build is installed.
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
	// Repo is a higher major's repository (dba-agent2) for a major update; empty: the
	// installed major's.
	Repo string `json:"repo,omitempty"`
}

// AgentUpdateResult is the result of an agent_update job.
type AgentUpdateResult struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Changed bool   `json:"changed"`
	// FromRepo and ToRepo are set by a major update.
	FromRepo string `json:"from_repo,omitempty"`
	ToRepo   string `json:"to_repo,omitempty"`
}

type updateState struct {
	From      string `json:"from"`
	To        string `json:"to"`
	ToVersion string `json:"to_version"`
	Unit      string `json:"unit"`
	Restarts  int    `json:"restarts"`
	FromRepo  string `json:"from_repo,omitempty"` // set while a major update switched repositories
	ToRepo    string `json:"to_repo,omitempty"`
}

// agentPlan is what an agent_update does.
type agentPlan struct {
	target, installed pkgmgr.NEVRA
	fromRepo, repo    string // fromRepo != repo: a major update
}

func (p agentPlan) major() bool { return p.fromRepo != p.repo }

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

// plan picks the target build and repository and returns them with the installed build.
func (h AgentUpdate) plan(ctx context.Context, j api.Job) (agentPlan, error) {
	var pl agentPlan
	var p AgentUpdateParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return pl, fmt.Errorf("params: %w", err)
		}
	}
	inst, err := h.Pkg.Installed(ctx, catalog.AgentPackage)
	if err != nil {
		return pl, err
	}
	if inst == nil {
		return pl, errors.New("dba-agent is not installed from its rpm; update it by hand")
	}
	pl.installed = *inst
	pl.fromRepo = catalog.RepoOfInstalled(catalog.AgentPackage, inst.Version, catalog.AgentRepo)
	pl.repo = pl.fromRepo
	if p.Repo != "" && p.Repo != pl.fromRepo {
		if err := catalog.CheckMajorPath(catalog.AgentPackage, pl.fromRepo, p.Repo); err != nil {
			return pl, err
		}
		if _, ok := h.Pkg.(pkgmgr.RepoSwitcher); !ok {
			return pl, errors.New("this package manager cannot switch repositories")
		}
		if _, ok := h.Pkg.(pkgmgr.RepoSettler); !ok {
			return pl, errors.New("this package manager cannot switch repositories")
		}
		pl.repo = p.Repo
	}
	vs, err := h.Pkg.Versions(ctx, pl.repo, catalog.AgentPackage)
	if err != nil {
		return pl, err
	}
	if len(vs) == 0 {
		return pl, fmt.Errorf("no %s builds in %s", catalog.AgentPackage, pl.repo)
	}
	if p.Version == "" {
		pl.target = vs[len(vs)-1]
	} else {
		found := false
		for _, v := range vs {
			if v.MatchVersion(p.Version) {
				pl.target, found = v, true // the newest match wins (list is oldest first)
			}
		}
		if !found {
			return pl, fmt.Errorf("%s %s is not in %s", catalog.AgentPackage, p.Version, pl.repo)
		}
	}
	if pl.major() {
		if catalog.RepoForVersion(catalog.AgentPackage, pl.target.Version) != pl.repo {
			return pl, fmt.Errorf("%s in %s is not a %s build", pl.target.EVR(), pl.repo, pl.repo)
		}
		return pl, nil
	}
	if pkgmgr.CompareEVR(pl.target, *inst) < 0 && !p.AllowDowngrade {
		return pl, fmt.Errorf("%s is older than the installed %s; set allow_downgrade", pl.target.EVR(), inst.EVR())
	}
	return pl, nil
}

func (h AgentUpdate) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if err := h.Sys.Available(); err != nil {
		return err
	}
	_, err := h.plan(ctx, j)
	return err
}

func (h AgentUpdate) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	pl, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	target, inst := pl.target, pl.installed
	if inst.SameBuild(target) && h.Running == target.Version {
		return json.Marshal(AgentUpdateResult{From: inst.EVR(), To: target.EVR()})
	}
	st := updateState{From: inst.EVR(), To: target.EVR(), ToVersion: target.Version, Unit: unitName(j.ID)}
	undo := func() error { return nil }
	if pl.major() {
		st.FromRepo, st.ToRepo = pl.fromRepo, pl.repo
		// checkpoint before the files change, so a crash here still puts the old repository back
		if err := jobrunner.Checkpoint(ctx, st); err != nil {
			return nil, err
		}
		sw, err := h.Pkg.(pkgmgr.RepoSwitcher).SwitchRepo(ctx, pl.fromRepo, pl.repo)
		if err != nil {
			return nil, err
		}
		undo = sw.Undo
		prog(fmt.Sprintf("repository %s → %s", pl.fromRepo, pl.repo), -1)
	}
	fail := func(err error) (json.RawMessage, error) {
		if uerr := undo(); uerr != nil {
			return nil, fmt.Errorf("%w; putting %s back: %v", err, pl.fromRepo, uerr)
		}
		return nil, err
	}
	argv, err := h.Cmd.InstallCommand(ctx, pl.repo, target)
	if err != nil {
		return fail(err)
	}
	if err := jobrunner.Checkpoint(ctx, st); err != nil {
		return fail(err)
	}
	if inst.SameBuild(target) {
		// installed already (e.g. by hand) but this process is older: only restart
		return nil, h.restart(ctx, prog, st)
	}
	if err := h.Sys.Launch(ctx, st.Unit, "dba-agent update to "+target.EVR()+" (job "+j.ID+")", argv); err != nil {
		return fail(err)
	}
	prog(fmt.Sprintf("installing %s in %s; the agent restarts when the package is replaced", target.EVR(), st.Unit), -1)
	if err := h.waitUnit(ctx, st.Unit, 15*time.Minute); err != nil {
		if errors.Is(err, jobrunner.ErrHandoff) {
			return nil, err // the new process settles the repositories
		}
		return fail(err)
	}
	// dnf finished and this process is still running: the package did not restart the service
	if err := h.settle(st, true); err != nil {
		return nil, err
	}
	return nil, h.restart(ctx, prog, st)
}

// settle finishes a major update's repository switch (nothing for an ordinary update).
func (h AgentUpdate) settle(st updateState, keep bool) error {
	if st.FromRepo == "" {
		return nil
	}
	if err := h.Pkg.(pkgmgr.RepoSettler).SettleSwitch(st.FromRepo, st.ToRepo, keep); err != nil {
		if keep {
			return fmt.Errorf("dropping %s: %w", st.FromRepo, err)
		}
		return fmt.Errorf("putting %s back: %w", st.FromRepo, err)
	}
	return nil
}

// Resume runs in the new agent process.
func (h AgentUpdate) Resume(ctx context.Context, _ api.Job, state json.RawMessage, prog jobrunner.Progress) (json.RawMessage, error) {
	var st updateState
	if err := json.Unmarshal(state, &st); err != nil {
		return nil, fmt.Errorf("checkpoint: %w", err)
	}
	// the agent may have restarted for another reason while dnf was still running
	if err := h.waitUnit(ctx, st.Unit, 15*time.Minute); err != nil {
		if !errors.Is(err, jobrunner.ErrHandoff) {
			if serr := h.settle(st, false); serr != nil {
				err = fmt.Errorf("%w; %v", err, serr)
			}
		}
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
		err := fmt.Errorf("dba-agent %s is installed, wanted %s", got, st.To)
		if inst != nil && inst.EVR() == st.From {
			// dnf changed nothing (a crash before it ran, or it failed): the old repository is right
			if serr := h.settle(st, false); serr != nil {
				err = fmt.Errorf("%w; %v", err, serr)
			}
		}
		return nil, err
	}
	if err := h.settle(st, true); err != nil {
		return nil, err
	}
	if h.Running != st.ToVersion {
		if st.Restarts >= 2 {
			return nil, fmt.Errorf("dba-agent %s is installed but the agent still runs %s after %d restarts", st.To, h.Running, st.Restarts)
		}
		return nil, h.restart(ctx, prog, st)
	}
	prog("running "+h.Running, 1)
	return json.Marshal(AgentUpdateResult{From: st.From, To: st.To, Changed: st.From != st.To, FromRepo: st.FromRepo, ToRepo: st.ToRepo})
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

package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Update moves the MongoDB server to another build of the same major (DESIGN 7.7): stop, dnf,
// start, wait for primary. The featureCompatibilityVersion does not change within a major.
type Update struct {
	*Engine
	// Pause stops oplog shipping until the returned function is called. nil: nothing to pause.
	Pause func() (resume func())
}

type updatePlan struct {
	p          api.UpdateParams
	repo       string
	inst       pkgmgr.NEVRA
	target     pkgmgr.NEVRA
	rule       api.CompatRule
	tool       *pkgmgr.NEVRA
	needChange bool
	primary    bool // the member was the primary before the stop: it must be again after
}

func (h Update) plan(ctx context.Context, j api.Job) (updatePlan, error) {
	var pl updatePlan
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &pl.p); err != nil {
			return pl, fmt.Errorf("params: %w", err)
		}
	}
	if !h.Managed() {
		return pl, fmt.Errorf("MongoDB is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	inst, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil {
		return pl, err
	}
	if inst == nil {
		return pl, errors.New("mongodb is not installed")
	}
	pl.inst = *inst
	pl.repo = pl.p.Repo
	if pl.repo == "" {
		pl.repo = RepoFor(inst.Version)
	}
	if catalog.Family(pl.repo) != "mongodb" {
		return pl, fmt.Errorf("repository %s does not ship mongodb", pl.repo)
	}
	if pl.target, err = h.pick(ctx, pl.repo, ServerPackage, pl.p.Version); err != nil {
		return pl, err
	}
	if !sameSeries(pl.target.Version, inst.Version) {
		return pl, fmt.Errorf("%s → %s changes the major version: that is a major_upgrade (featureCompatibilityVersion steps), not an update", inst.Version, pl.target.Version)
	}
	if pkgmgr.CompareEVR(pl.target, *inst) < 0 && !pl.p.AllowDowngrade {
		return pl, fmt.Errorf("%s is older than the installed %s; set allow_downgrade", pl.target.EVR(), inst.EVR())
	}
	pl.needChange = !inst.SameBuild(pl.target)
	if pl.rule, pl.tool, err = h.toolFor(ctx, pl.target); err != nil {
		return pl, err
	}
	return pl, nil
}

func (h Update) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	_, err := h.plan(ctx, j)
	return err
}

func (h Update) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	pl, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	res := api.UpdateResult{Engine: api.EngineMongoDB, From: pl.inst.EVR(), To: pl.target.EVR()}
	c, err := h.conf()
	if err != nil {
		return nil, err
	}
	if pl.tool != nil {
		prog("installing "+pl.tool.String()+" (backup tool, D15)", 0.1)
		if err := h.Pkg.Install(ctx, pl.rule.ToolRepo, *pl.tool); err != nil {
			return nil, err
		}
	}
	if pl.needChange {
		primary, err := h.role(ctx)
		if err != nil {
			return nil, err
		}
		pl.primary = primary
		if h.Pause != nil {
			resume := h.Pause()
			defer resume()
		}
		prog("stopping mongod", 0.2)
		if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
			return nil, err
		}
		prog("installing "+pl.target.String(), 0.4)
		if err := h.Pkg.Install(ctx, pl.repo, pl.target); err != nil {
			if serr := h.Sys.Control(ctx, "start", Unit); serr != nil {
				err = fmt.Errorf("%w; starting the old server also failed: %v", err, serr)
			}
			return nil, err
		}
		prog("starting mongod "+pl.target.Version, 0.6)
		if err := h.start(ctx, c, pl.primary); err != nil {
			return nil, h.rollback(ctx, pl, c, err)
		}
		res.Changed = true
	}
	if t, _ := h.Pkg.Installed(ctx, pl.rule.ToolPackage); t != nil {
		res.Tool = t.EVR()
	}
	return json.Marshal(res)
}

// start starts mongod and waits until it is the primary again (primary) or a secondary.
func (e *Engine) start(ctx context.Context, c serverConf, primary bool) error {
	if err := e.Sys.Control(ctx, "start", Unit); err != nil {
		return err
	}
	if err := e.waitAlive(ctx, c); err != nil {
		return err
	}
	cl, _, err := e.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	return waitRole(ctx, cl, primary, 2*time.Minute)
}

// rollback reinstalls the previous build when the new one does not come up.
func (h Update) rollback(ctx context.Context, pl updatePlan, c serverConf, cause error) error {
	_ = h.Sys.Control(ctx, "stop", Unit)
	if err := h.Pkg.Install(ctx, pl.repo, pl.inst); err != nil {
		return fmt.Errorf("%w; going back to %s failed: %v", cause, pl.inst.EVR(), err)
	}
	if err := h.start(ctx, c, pl.primary); err != nil {
		return fmt.Errorf("%w; %s is reinstalled but does not come up: restore from a backup: %v", cause, pl.inst.EVR(), err)
	}
	return fmt.Errorf("%w; rolled back to %s, which runs", cause, pl.inst.EVR())
}

func (h Update) Postcheck(ctx context.Context, _ api.Job, prog jobrunner.Progress) error {
	inst, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || inst == nil {
		return fmt.Errorf("mongodb package: %v", err)
	}
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	version, err := serverVersion(ctx, cl)
	if err != nil {
		return fmt.Errorf("connecting as %s: %w", userAdmin, err)
	}
	if version != inst.Version {
		return fmt.Errorf("server reports %s, package is %s", version, inst.Version)
	}
	// this member's own state (members[0] of replSetGetStatus is the first member of the set)
	primary, err := isPrimary(ctx, cl)
	if err != nil {
		return err
	}
	prog("MongoDB "+version+" is "+map[bool]string{true: "PRIMARY", false: "SECONDARY"}[primary], 1)
	return nil
}

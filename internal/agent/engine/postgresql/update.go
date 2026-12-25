package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Update moves the server to another build of the same major (docs/postgresql.md 6):
// checkpoint, dnf, restart.
type Update struct {
	*Engine
	// Pause stops WAL shipping until the returned function is called. nil: nothing to pause.
	Pause func() (resume func())
}

type updatePlan struct {
	p          api.UpdateParams
	repo       string
	inst       pkgmgr.NEVRA
	target     pkgmgr.NEVRA
	needChange bool
}

func (h Update) plan(ctx context.Context, j api.Job) (updatePlan, error) {
	var pl updatePlan
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &pl.p); err != nil {
			return pl, fmt.Errorf("params: %w", err)
		}
	}
	if !h.Managed() {
		return pl, fmt.Errorf("PostgreSQL is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	inst, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil {
		return pl, err
	}
	if inst == nil {
		return pl, errors.New("postgresql is not installed")
	}
	pl.inst = *inst
	pl.repo = pl.p.Repo
	if pl.repo == "" {
		pl.repo = RepoFor(inst.Version)
	}
	if catalog.Family(pl.repo) != "postgresql" {
		return pl, fmt.Errorf("repository %s does not ship postgresql", pl.repo)
	}
	if pl.target, err = h.pick(ctx, pl.repo, ServerPackage, pl.p.Version); err != nil {
		return pl, err
	}
	if Major(pl.target.Version) != Major(inst.Version) {
		return pl, fmt.Errorf("%s → %s changes the major version: that needs pg_upgrade (major upgrade), not an update", inst.Version, pl.target.Version)
	}
	if pkgmgr.CompareEVR(pl.target, *inst) < 0 && !pl.p.AllowDowngrade {
		return pl, fmt.Errorf("%s is older than the installed %s; set allow_downgrade", pl.target.EVR(), inst.EVR())
	}
	pl.needChange = !inst.SameBuild(pl.target)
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
	res := api.UpdateResult{Engine: api.EnginePostgreSQL, From: pl.inst.EVR(), To: pl.target.EVR()}
	if !pl.needChange {
		return json.Marshal(res)
	}
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	if h.Pause != nil {
		resume := h.Pause()
		defer resume()
	}
	prog("checkpoint (shortens the restart)", 0.1)
	if _, err := h.Query(ctx, "CHECKPOINT"); err != nil {
		return nil, err
	}
	prog("installing "+pl.target.String(), 0.3)
	if err := h.Pkg.Install(ctx, pl.repo, pl.target); err != nil {
		return nil, err // dnf changed nothing: the running server is the old build
	}
	prog("restarting PostgreSQL "+pl.target.Version, 0.6)
	err = h.Sys.Control(ctx, "restart", Unit)
	if err == nil {
		err = h.waitReady(ctx, opts)
	}
	if err != nil {
		return nil, h.rollback(ctx, pl, opts, err)
	}
	res.Changed = true
	return json.Marshal(res)
}

// rollback reinstalls the previous build when the new one does not start: minor releases share
// the data format, so the old build opens the data directory again.
func (h Update) rollback(ctx context.Context, pl updatePlan, opts map[string]string, cause error) error {
	_ = h.Sys.Control(ctx, "stop", Unit)
	if err := h.Pkg.Install(ctx, pl.repo, pl.inst); err != nil {
		return fmt.Errorf("%w; going back to %s failed: %v", cause, pl.inst.EVR(), err)
	}
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return fmt.Errorf("%w; %s is reinstalled but does not start: %v", cause, pl.inst.EVR(), err)
	}
	if err := h.waitReady(ctx, opts); err != nil {
		return fmt.Errorf("%w; %s is reinstalled but does not answer: %v", cause, pl.inst.EVR(), err)
	}
	return fmt.Errorf("%w; rolled back to %s, which runs", cause, pl.inst.EVR())
}

func (h Update) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	inst, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || inst == nil {
		return fmt.Errorf("postgresql package: %v", err)
	}
	version, err := h.Query(ctx, "SHOW server_version")
	if err != nil {
		return err
	}
	// "19.0" or "19.0 (Debian …)"
	if v, _, _ := strings.Cut(version, " "); !strings.HasPrefix(inst.Version, v) {
		return fmt.Errorf("server reports %s, package is %s", version, inst.Version)
	}
	prog("PostgreSQL "+version+" answers", 1)
	return nil
}

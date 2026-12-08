package mysql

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

// Update moves the MySQL server to another build of the same major (DESIGN 7.3): stop, dnf,
// start (mysqld upgrades the data dictionary itself), and a newer MySQL Shell if needed.
type Update struct {
	*Engine
	// Pause stops background work on the instance (binlog shipping) until the returned
	// function is called. nil: nothing to pause.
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
}

// RepoFor returns the rpmbuilder repository of a server version's major: 8.4.13 → mysql84,
// 26.10.0 → mysql2610.
func RepoFor(version string) string {
	p := strings.SplitN(version, ".", 3)
	if len(p) < 2 {
		return ""
	}
	return "mysql" + p[0] + p[1]
}

func (h Update) plan(ctx context.Context, j api.Job) (updatePlan, error) {
	var pl updatePlan
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &pl.p); err != nil {
			return pl, fmt.Errorf("params: %w", err)
		}
	}
	if !h.managed() {
		return pl, fmt.Errorf("MySQL is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	inst, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil {
		return pl, err
	}
	if inst == nil {
		return pl, errors.New("mysql is not installed")
	}
	pl.inst = *inst
	pl.repo = pl.p.Repo
	if pl.repo == "" {
		pl.repo = RepoFor(inst.Version)
	}
	if catalog.Family(pl.repo) != "mysql" {
		return pl, fmt.Errorf("repository %s does not ship mysql", pl.repo)
	}
	if pl.target, err = h.pick(ctx, pl.repo, ServerPackage, pl.p.Version); err != nil {
		return pl, err
	}
	if !sameSeries(pl.target.Version, inst.Version) {
		return pl, fmt.Errorf("%s → %s changes the major version: that is a major_upgrade, not an update", inst.Version, pl.target.Version)
	}
	if pkgmgr.CompareEVR(pl.target, *inst) < 0 && !pl.p.AllowDowngrade {
		return pl, fmt.Errorf("%s is older than the installed %s; set allow_downgrade (the data dictionary may not go back)", pl.target.EVR(), inst.EVR())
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
	res := api.UpdateResult{Engine: api.EngineMySQL, From: pl.inst.EVR(), To: pl.target.EVR()}
	opts, err := h.serverOptions()
	if err != nil {
		return nil, err
	}
	socket, errLog := opts["socket"], opts["log_error"]

	// the tool first: a server newer than the installed Shell could not be backed up (D15)
	if pl.tool != nil {
		prog("installing "+pl.tool.String()+" (backup tool, D15)", 0.1)
		if err := h.Pkg.Install(ctx, pl.rule.ToolRepo, *pl.tool); err != nil {
			return nil, err
		}
	}
	if pl.needChange {
		if h.Pause != nil {
			resume := h.Pause()
			defer resume()
		}
		offset := fileSize(errLog)
		prog("stopping mysqld", 0.2)
		if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
			return nil, err
		}
		prog("installing "+pl.target.String(), 0.4)
		if err := h.Pkg.Install(ctx, pl.repo, pl.target); err != nil {
			// dnf failed before changing anything (one transaction): start the old server again
			if serr := h.Sys.Control(ctx, "start", Unit); serr != nil {
				err = fmt.Errorf("%w; starting the old server also failed: %v", err, serr)
			}
			return nil, err
		}
		prog("starting mysqld "+pl.target.Version+" (it upgrades the data dictionary)", 0.6)
		err := h.Sys.Control(ctx, "start", Unit)
		if err == nil {
			err = h.waitAlive(ctx, socket, errLog)
		}
		if err != nil {
			return nil, h.rollback(ctx, pl, socket, errLog, err)
		}
		if bad := errorsSince(errLog, offset); len(bad) > 0 {
			return nil, fmt.Errorf("mysqld %s started with errors in %s:\n%s", pl.target.Version, errLog, strings.Join(bad, "\n"))
		}
		res.Changed = true
	}
	if t, _ := h.Pkg.Installed(ctx, pl.rule.ToolPackage); t != nil {
		res.Tool = t.EVR()
	}
	return json.Marshal(res)
}

// rollback tries the previous build when the new one does not start. Once mysqld has upgraded
// the data dictionary the old build refuses it: then only a restore helps (DESIGN 7.3).
func (h Update) rollback(ctx context.Context, pl updatePlan, socket, errLog string, cause error) error {
	_ = h.Sys.Control(ctx, "stop", Unit)
	if err := h.Pkg.Install(ctx, pl.repo, pl.inst); err != nil {
		return fmt.Errorf("%w; going back to %s failed: %v", cause, pl.inst.EVR(), err)
	}
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return fmt.Errorf("%w; %s is reinstalled but does not start (data dictionary already upgraded?): restore from a backup: %v", cause, pl.inst.EVR(), err)
	}
	if err := h.waitAlive(ctx, socket, errLog); err != nil {
		return fmt.Errorf("%w; %s is reinstalled but does not answer: restore from a backup: %v", cause, pl.inst.EVR(), err)
	}
	return fmt.Errorf("%w; rolled back to %s, which runs", cause, pl.inst.EVR())
}

func (h Update) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	inst, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || inst == nil {
		return fmt.Errorf("mysql package: %v", err)
	}
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	var version string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return fmt.Errorf("connecting as %s: %w", userAgent, err)
	}
	// 8.4.13.1 reports 8.4.13: compare x.y.z
	if !strings.HasPrefix(inst.Version, version) {
		return fmt.Errorf("server reports %s, package is %s", version, inst.Version)
	}
	prog("MySQL "+version+" answers", 1)
	return nil
}

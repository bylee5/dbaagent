package mongodb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/major"
	"github.com/bylee5/dbaagent/internal/api"
)

// Major is the MongoDB part of major_upgrade and upgrade_check (docs/major-upgrade.md 4.3,
// 5.2). The featureCompatibilityVersion stays: while it is the old major's, the old binaries
// still read the data, so a failed upgrade goes back without a restore. mongodb_fcv raises it.
type Major struct {
	*Engine
	// Pause stops oplog shipping while the server is down; nil does nothing.
	Pause func() (resume func())
}

var _ major.Engine = Major{}

// series is major.minor of a version: 8.3.1 -> 8.3.
func series(v string) string {
	p := strings.SplitN(v, ".", 3)
	if len(p) < 2 {
		return v
	}
	return p[0] + "." + p[1]
}

// fcv reads the featureCompatibilityVersion; target is set while a change is under way.
func fcv(ctx context.Context, cl *mongo.Client) (version, target string, err error) {
	var r struct {
		FCV struct {
			Version       string `bson:"version"`
			TargetVersion string `bson:"targetVersion"`
		} `bson:"featureCompatibilityVersion"`
	}
	err = run(ctx, cl, "admin", bson.D{{Key: "getParameter", Value: 1}, {Key: "featureCompatibilityVersion", Value: 1}}, &r)
	return r.FCV.Version, r.FCV.TargetVersion, err
}

// MajorCheck: the member is the primary or a secondary of its replica set (a rolling
// upgrade does the secondaries first, docs/ha.md 7.6), the featureCompatibilityVersion
// is the installed major's, the backup tool fits the target and mongod.conf parses.
func (h Major) MajorCheck(ctx context.Context, t major.Target, add major.Add) {
	if !h.Managed() {
		add(api.FindingBlock, "managed", fmt.Sprintf("MongoDB is not managed by the agent (%s is missing)", h.Paths.Secrets))
		return
	}
	if _, err := h.conf(); err != nil {
		add(api.FindingBlock, "config", err.Error())
		return
	}
	add(api.FindingOK, "config", h.Paths.Conf+" parses; the new mongod reads it at its start (the old build comes back if it refuses it)")
	if active, _ := h.Sys.UnitStatus(ctx, Unit); !active {
		add(api.FindingBlock, "running", Unit+" is not running: start it, the checks need the server")
		return
	}
	cl, _, err := h.admin()
	if err != nil {
		add(api.FindingBlock, "running", err.Error())
		return
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	version, err := serverVersion(cctx, cl)
	if err != nil {
		add(api.FindingBlock, "running", fmt.Sprintf("connecting as %s: %v", userAdmin, err))
		return
	}
	add(api.FindingOK, "running", "mongod "+version+" answers")

	var hl hello
	switch err := run(cctx, cl, "admin", bsonCmd("hello"), &hl); {
	case err != nil || !hl.IsWritablePrimary && !hl.Secondary:
		add(api.FindingBlock, "replset", fmt.Sprintf("the member is neither PRIMARY nor SECONDARY (set %q, err %v)", hl.SetName, err))
	case hl.IsWritablePrimary:
		add(api.FindingOK, "replset", "PRIMARY of "+hl.SetName+" (it must be PRIMARY again after the restart)")
	default:
		add(api.FindingOK, "replset", "SECONDARY of "+hl.SetName+" (it must be SECONDARY again after the restart; mixed majors are fine while the featureCompatibilityVersion stays)")
	}

	cur, target, err := fcv(cctx, cl)
	switch {
	case err != nil:
		add(api.FindingBlock, "fcv", "featureCompatibilityVersion: "+err.Error())
	case target != "":
		add(api.FindingBlock, "fcv", fmt.Sprintf("featureCompatibilityVersion is changing from %s to %s: finish that first", cur, target))
	case cur != series(t.From.Version):
		add(api.FindingBlock, "fcv", fmt.Sprintf("featureCompatibilityVersion is %s, it must be %s before moving to %s (mongodb_fcv)", cur, series(t.From.Version), series(t.To.Version)))
	default:
		add(api.FindingOK, "fcv", "featureCompatibilityVersion "+cur+" (stays until mongodb_fcv)")
	}

	_, tool, err := h.toolFor(ctx, t.To)
	switch {
	case err != nil:
		add(api.FindingBlock, "tool_compat", err.Error())
	case tool != nil:
		add(api.FindingOK, "tool_compat", tool.String()+" is installed first (D15)")
	default:
		add(api.FindingOK, "tool_compat", "the installed backup tool fits "+t.To.Version)
	}
}

// MajorUpgrade runs docs/major-upgrade.md 5.2.
func (h Major) MajorUpgrade(ctx context.Context, t major.Target, prog jobrunner.Progress) (restore bool, err error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	c, err := h.conf()
	if err != nil {
		return false, err
	}
	rule, tool, err := h.toolFor(ctx, t.To)
	if err != nil {
		return false, err
	}
	if tool != nil {
		prog("installing "+tool.String()+" (backup tool, D15)", 0.05)
		if err := h.Pkg.Install(ctx, rule.ToolRepo, *tool); err != nil {
			return false, err
		}
	}
	primary, err := h.role(ctx)
	if err != nil {
		return false, err
	}
	if h.Pause != nil {
		resume := h.Pause()
		defer resume()
	}
	prog("stopping mongod", 0.2)
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return false, err
	}
	prog("replacing "+t.From.String()+" with "+t.To.String(), 0.35)
	sw, err := major.Replace(ctx, h.Pkg, t, []string{h.Paths.Conf}, prog)
	if err != nil {
		return false, h.startOld(ctx, c, primary, err)
	}
	prog("starting mongod "+t.To.Version, 0.6)
	err = h.startEnabled(ctx, c, primary)
	if err == nil {
		err = h.checkVersion(ctx, t.To.Version)
	}
	if err != nil {
		// the featureCompatibilityVersion is still the old major's: the old build reads the data
		cause := fmt.Errorf("mongod %s: %w", t.To.Version, err)
		_ = h.Sys.Control(ctx, "stop", Unit)
		if berr := sw.Back(ctx); berr != nil {
			return false, fmt.Errorf("%w; going back to %s failed: %v", cause, t.From.EVR(), berr)
		}
		return false, h.startOld(ctx, c, primary, cause)
	}
	sw.Done()
	if active, _ := h.Sys.UnitStatus(ctx, ExporterUnit); active {
		prog("checking mongodb_exporter", 0.9)
		if err := h.probeExporter(ctx, time.Minute); err != nil {
			prog("mongodb_exporter: "+err.Error(), 0.95)
		}
	}
	prog("featureCompatibilityVersion stays "+series(t.From.Version)+": raise it with mongodb_fcv once the new major runs well", 1)
	return false, nil
}

// startEnabled enables and starts mongod (removing the package disabled it) and waits until
// it is the primary again (primary) or a secondary.
func (e *Engine) startEnabled(ctx context.Context, c serverConf, primary bool) error {
	if err := e.Sys.EnableNow(ctx, Unit); err != nil {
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

func (e *Engine) checkVersion(ctx context.Context, want string) error {
	cl, _, err := e.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	v, err := serverVersion(ctx, cl)
	if err != nil {
		return err
	}
	if v != want {
		return fmt.Errorf("the server reports %s, not %s", v, want)
	}
	return nil
}

func (h Major) startOld(ctx context.Context, c serverConf, primary bool, cause error) error {
	if err := h.startEnabled(ctx, c, primary); err != nil {
		return fmt.Errorf("%w; the old server does not come up: %v", cause, err)
	}
	return fmt.Errorf("%w; the old server runs again", cause)
}

// FCV is mongodb_fcv: it raises the featureCompatibilityVersion to the running major
// (docs/major-upgrade.md 5.2). After it the old major no longer reads the data.
type FCV struct {
	*Engine
}

func (h FCV) params(j api.Job) (api.FCVParams, error) {
	var p api.FCVParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, fmt.Errorf("params: %w", err)
		}
	}
	return p, nil
}

// plan returns the current and the wanted featureCompatibilityVersion.
func (h FCV) plan(ctx context.Context, cl *mongo.Client, p api.FCVParams) (from, to string, err error) {
	version, err := serverVersion(ctx, cl)
	if err != nil {
		return "", "", fmt.Errorf("connecting as %s: %w", userAdmin, err)
	}
	from, target, err := fcv(ctx, cl)
	if err != nil {
		return "", "", fmt.Errorf("featureCompatibilityVersion: %w", err)
	}
	to = series(version)
	if p.Version != "" && p.Version != to {
		return "", "", fmt.Errorf("featureCompatibilityVersion can only be raised to the running %s, not %s", to, p.Version)
	}
	if target != "" && target != to {
		return "", "", fmt.Errorf("featureCompatibilityVersion is changing from %s to %s", from, target)
	}
	return from, to, nil
}

func (h FCV) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := h.params(j)
	if err != nil {
		return err
	}
	if !h.Managed() {
		return fmt.Errorf("MongoDB is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	from, to, err := h.plan(ctx, cl, p)
	if err != nil {
		return err
	}
	if from == to {
		return fmt.Errorf("featureCompatibilityVersion is already %s", to)
	}
	return nil
}

func (h FCV) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.params(j)
	if err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	cl, _, err := h.admin()
	if err != nil {
		return nil, err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	from, to, err := h.plan(ctx, cl, p)
	if err != nil {
		return nil, err
	}
	prog(fmt.Sprintf("setFeatureCompatibilityVersion %s → %s", from, to), 0.3)
	cmd := bson.D{{Key: "setFeatureCompatibilityVersion", Value: to}, {Key: "confirm", Value: true}}
	if err := run(ctx, cl, "admin", cmd, nil); err != nil {
		return nil, fmt.Errorf("setFeatureCompatibilityVersion %s: %w", to, err)
	}
	return json.Marshal(api.FCVResult{From: from, To: to})
}

func (h FCV) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	version, err := serverVersion(ctx, cl)
	if err != nil {
		return err
	}
	cur, target, err := fcv(ctx, cl)
	if err != nil {
		return err
	}
	if target != "" || cur != series(version) {
		return errors.New("featureCompatibilityVersion is " + cur + ", not " + series(version))
	}
	prog("featureCompatibilityVersion "+cur, 1)
	return nil
}

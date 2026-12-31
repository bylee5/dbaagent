package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Exporter installs (exporter_install) or updates (exporter_update) a Prometheus exporter
// from its rpmbuilder repository, enables its unit and checks that /metrics answers
// (DESIGN 9.2, D10: the agent manages the exporters' lifecycle).
type Exporter struct {
	Update bool
	Pkg    pkgmgr.Provider
	Sys    System
	// Probe checks the exporter's /metrics on the local port; nil uses HTTP.
	Probe func(ctx context.Context, port int) error
	// ProbeFor is how long Postcheck waits for /metrics (default 30s).
	ProbeFor time.Duration
	// DB are the engines that can point their exporter at the server (exporters that need
	// a DB account); without one, such an exporter is only installed by the engine install.
	DB map[string]DBExporter
	// Monitors set up and check the monitoring agents (datadog-agent) by name.
	Monitors map[string]Monitor
	// Stopped records a monitoring agent installed without a configuration as stopped on
	// purpose, and forgets a stop once the unit is enabled again.
	Stopped *Stopped
}

// DBExporter is an engine that sets up its exporter's DB access.
type DBExporter interface {
	// SetupExporter writes the exporter's account settings and (re)starts it.
	SetupExporter(ctx context.Context) error
	// ProbeExporterUp waits until the exporter reports the server up.
	ProbeExporterUp(ctx context.Context, within time.Duration) error
}

func (h Exporter) plan(ctx context.Context, j api.Job) (catalog.Exporter, api.ExporterParams, pkgmgr.NEVRA, *pkgmgr.NEVRA, error) {
	var p api.ExporterParams
	var none pkgmgr.NEVRA
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return catalog.Exporter{}, p, none, nil, fmt.Errorf("params: %w", err)
		}
	}
	e, ok := catalog.ExporterByName(p.Exporter)
	if !ok {
		return e, p, none, nil, fmt.Errorf("unknown exporter %q", p.Exporter)
	}
	if e.NeedsDB && !h.Update {
		srv, err := h.Pkg.Installed(ctx, serverPackage(e.Engine))
		if err != nil {
			return e, p, none, nil, err
		}
		if h.DB[e.Engine] == nil || srv == nil {
			return e, p, none, nil, fmt.Errorf("%s needs a DB account and is installed by the engine install job", e.Name)
		}
	}
	if e.Monitor && h.Monitors[e.Name] == nil {
		return e, p, none, nil, fmt.Errorf("this agent cannot set up %s", e.Name)
	}
	inst, err := h.Pkg.Installed(ctx, e.Package)
	if err != nil {
		return e, p, none, nil, err
	}
	if p.Repo == "" {
		p.Repo = e.Repo
		if inst != nil { // the installed major's (docs/major-upgrade.md 2.2)
			p.Repo = catalog.RepoOfInstalled(e.Package, inst.Version, e.Repo)
		}
	}
	if catalog.Family(p.Repo) != catalog.Family(e.Repo) {
		return e, p, none, nil, fmt.Errorf("repository %s does not ship %s", p.Repo, e.Package)
	}
	if h.Update && inst == nil {
		return e, p, none, nil, fmt.Errorf("%s is not installed; use exporter_install", e.Package)
	}
	vs, err := h.Pkg.Versions(ctx, p.Repo, e.Package)
	if err != nil {
		return e, p, none, nil, err
	}
	if len(vs) == 0 {
		return e, p, none, nil, fmt.Errorf("no %s builds in %s", e.Package, p.Repo)
	}
	target := vs[len(vs)-1]
	if p.Version != "" {
		found := false
		for _, v := range vs {
			if v.MatchVersion(p.Version) {
				target, found = v, true
			}
		}
		if !found {
			return e, p, none, nil, fmt.Errorf("%s %s is not in %s", e.Package, p.Version, p.Repo)
		}
	}
	if inst != nil && pkgmgr.CompareEVR(target, *inst) < 0 && !p.AllowDowngrade {
		return e, p, none, nil, fmt.Errorf("%s is older than the installed %s; set allow_downgrade", target.EVR(), inst.EVR())
	}
	return e, p, target, inst, nil
}

func (h Exporter) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	_, _, _, _, err := h.plan(ctx, j)
	return err
}

func (h Exporter) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	e, p, target, inst, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	res := api.ExporterResult{Exporter: e.Name, To: target.EVR(), Port: e.Port}
	if inst != nil {
		res.From = inst.EVR()
	}
	if inst == nil || !inst.SameBuild(target) {
		prog("installing "+target.String(), 0.3)
		if err := h.Pkg.Install(ctx, p.Repo, target); err != nil {
			return nil, err
		}
		res.Changed = true
	}
	if db := h.DB[e.Engine]; e.NeedsDB && !h.Update && db != nil {
		prog("pointing "+e.Name+" at "+e.Engine, 0.7)
		if err := db.SetupExporter(ctx); err != nil {
			return nil, err
		}
		return json.Marshal(res)
	}
	if e.Monitor {
		prog("configuring "+e.Name, 0.6)
		state, err := h.Monitors[e.Name].Configure(ctx, j)
		if err != nil {
			return nil, err
		}
		res.Config = state
		prog(e.Name+" configuration "+state, 0.65)
		if state == configNone { // the operator writes it, then starts the service
			if err := h.Stopped.Set(e.Name); err != nil {
				return nil, fmt.Errorf("recording the stop: %w", err)
			}
			return json.Marshal(res)
		}
	}
	// the package does not enable its unit; an update restarts it only if it was running
	prog("enabling "+e.Unit, 0.7)
	if err := h.Sys.EnableNow(ctx, e.Unit); err != nil {
		return nil, err
	}
	if err := h.Stopped.Clear(e.Name); err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

func (h Exporter) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	var p api.ExporterParams
	_ = json.Unmarshal(j.Params, &p)
	e, _ := catalog.ExporterByName(p.Exporter)
	wait := h.ProbeFor
	if wait <= 0 {
		wait = 30 * time.Second
	}
	if db := h.DB[e.Engine]; e.NeedsDB && db != nil && !h.Update {
		if err := db.ProbeExporterUp(ctx, wait); err != nil {
			return fmt.Errorf("%s: %w", e.Name, err)
		}
		prog(e.Name+" reports the server up", 1)
		return nil
	}
	probe := h.Probe
	if probe == nil {
		probe = httpProbe
	}
	ok := fmt.Sprintf("%s answers on :%d/metrics", e.Name, e.Port)
	if m := h.Monitors[e.Name]; e.Monitor && m != nil {
		if c, ok := m.(Configurable); ok && !c.Configured() {
			prog(e.Name+" installed without a configuration: not started", 1)
			return nil
		}
		probe = func(ctx context.Context, _ int) error { return m.Health(ctx) }
		ok = e.Name + " health OK"
		if h.ProbeFor <= 0 {
			wait = 2 * time.Minute // the agent takes a while to start its checks
		}
	}
	deadline := time.Now().Add(wait)
	for {
		err := probe(ctx, e.Port)
		if err == nil {
			prog(ok, 1)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s: %w", e.Name, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

func httpProbe(ctx context.Context, port int) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(port)+"/metrics", nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("/metrics returned %s", resp.Status)
	}
	return nil
}

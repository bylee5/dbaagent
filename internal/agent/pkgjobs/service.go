package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// EngineUnits are the systemd units of the engines' servers.
var EngineUnits = map[string]string{api.EngineMySQL: "mysqld.service", api.EngineMongoDB: "mongod.service"}

// Service stops (systemctl disable --now) or starts (enable --now) an exporter or an engine
// (docs/server-edit.md 3, 4.4). A stop is recorded in Stopped first, so backups and alerts
// know it was meant; a start clears it once the service answers.
type Service struct {
	Pkg     pkgmgr.Provider
	Sys     System
	Stopped *Stopped
	// Locks are the instance locks by engine: an engine stops or starts while holding it,
	// so no backup or restore runs across the stop.
	Locks map[string]*sync.Mutex
	// Probe checks an exporter's /metrics; nil uses HTTP.
	Probe func(ctx context.Context, port int) error
	// Wait bounds the wait for a started service to answer (default 2m).
	Wait time.Duration
	// Monitors check the monitoring agents (datadog-agent) by name.
	Monitors map[string]Monitor
	// Alive checks that a started engine accepts connections, by engine; without one the
	// active unit is enough. mysqld is active long before it answers (crash recovery).
	Alive map[string]func(ctx context.Context) error
}

type serviceTarget struct {
	program string
	pkg     string
	unit    string
	port    int     // exporter
	monitor Monitor // datadog-agent
	engine  bool    //
	action  string
}

func (h Service) target(ctx context.Context, j api.Job) (serviceTarget, error) {
	var p api.ServiceParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return serviceTarget{}, fmt.Errorf("params: %w", err)
	}
	if p.Action != api.ActionStop && p.Action != api.ActionStart {
		return serviceTarget{}, fmt.Errorf("action must be stop or start, not %q", p.Action)
	}
	t := serviceTarget{program: p.Program, action: p.Action}
	if e, ok := catalog.ExporterByName(p.Program); ok {
		t.pkg, t.unit, t.port, t.monitor = e.Package, e.Unit, e.Port, h.Monitors[e.Name]
	} else if u, ok := EngineUnits[p.Program]; ok {
		t.pkg, t.unit, t.engine = serverPackage(p.Program), u, true
	} else {
		return t, fmt.Errorf("unknown program %q: an exporter (node_exporter) or an engine (mysql, mongodb)", p.Program)
	}
	inst, err := h.Pkg.Installed(ctx, t.pkg)
	if err != nil {
		return t, err
	}
	if inst == nil {
		return t, fmt.Errorf("%s is not installed", t.pkg)
	}
	return t, nil
}

func (h Service) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	_, err := h.target(ctx, j)
	return err
}

func (h Service) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	t, err := h.target(ctx, j)
	if err != nil {
		return nil, err
	}
	if l := h.Locks[t.program]; l != nil && t.engine {
		prog("waiting for the "+t.program+" instance lock (a backup or restore may be running)", 0.1)
		for !l.TryLock() {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("waiting for the instance lock: %w", ctx.Err())
			case <-time.After(time.Second):
			}
		}
		defer l.Unlock()
	}
	if t.action == api.ActionStop {
		// recorded first: a crash between the two leaves "stopped on purpose" on a running
		// service, which the next start clears, never an unexplained stop
		if err := h.Stopped.Set(t.program); err != nil {
			return nil, fmt.Errorf("recording the stop: %w", err)
		}
		prog("systemctl disable --now "+t.unit, 0.5)
		if err := h.Sys.DisableNow(ctx, t.unit); err != nil {
			return nil, err
		}
	} else {
		if c, ok := t.monitor.(Configurable); ok {
			state, err := t.monitor.Configure(ctx, j)
			if err != nil {
				return nil, err
			}
			if state == configNone {
				return nil, fmt.Errorf("%s has no configuration: write %s first (docs/package-view.md 2.3)", t.program, c.SourcePath())
			}
			prog(t.program+" configuration "+state, 0.3)
		}
		prog("systemctl enable --now "+t.unit, 0.5)
		if err := h.Sys.EnableNow(ctx, t.unit); err != nil {
			return nil, err
		}
	}
	active, enabled := h.Sys.UnitStatus(ctx, t.unit)
	return json.Marshal(map[string]any{"program": t.program, "action": t.action, "unit": t.unit, "active": active, "enabled": enabled})
}

func (h Service) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	t, err := h.target(ctx, j)
	if err != nil {
		return err
	}
	wait := h.Wait
	if wait <= 0 {
		wait = 2 * time.Minute
	}
	deadline := time.Now().Add(wait)
	for {
		active, enabled := h.Sys.UnitStatus(ctx, t.unit)
		var err error
		switch {
		case t.action == api.ActionStop && (active || enabled):
			err = fmt.Errorf("%s is still active=%v enabled=%v", t.unit, active, enabled)
		case t.action == api.ActionStart && !active:
			err = fmt.Errorf("%s is not active", t.unit)
		case t.action == api.ActionStart && t.engine && h.Alive[t.program] != nil:
			if aerr := h.Alive[t.program](ctx); aerr != nil {
				err = fmt.Errorf("%s is active but does not answer: %w", t.unit, aerr)
			}
		case t.action == api.ActionStart && t.monitor != nil:
			err = t.monitor.Health(ctx)
		case t.action == api.ActionStart && t.port > 0:
			probe := h.Probe
			if probe == nil {
				probe = httpProbe
			}
			err = probe(ctx, t.port)
		}
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if t.action == api.ActionStart {
		if err := h.Stopped.Clear(t.program); err != nil {
			return err
		}
	}
	prog(fmt.Sprintf("%s %sed", t.program, map[string]string{api.ActionStop: "stopp", api.ActionStart: "start"}[t.action]), 1)
	return nil
}

// Remover removes packages; the dnf provider implements it.
type Remover interface {
	Remove(ctx context.Context, names ...string) error
}

// Remove removes a tool (tool_remove) or an exporter (exporter_remove) package. An exporter's
// unit is disabled first. A backup tool stays while its engine is installed: backups need it.
type Remove struct {
	Exporter bool // exporter_remove; otherwise tool_remove
	Pkg      pkgmgr.Provider
	Sys      System
	Stopped  *Stopped
	Locks    map[string]*sync.Mutex
}

func (h Remove) target(ctx context.Context, j api.Job) (pkg, unit, engine string, backup bool, err error) {
	var p api.RemoveParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return "", "", "", false, fmt.Errorf("params: %w", err)
	}
	if h.Exporter {
		e, ok := catalog.ExporterByName(p.Program)
		if !ok {
			return "", "", "", false, fmt.Errorf("unknown exporter %q", p.Program)
		}
		pkg, unit, engine = e.Package, e.Unit, e.Engine
	} else {
		t, ok := catalog.ToolByPackage(p.Program)
		if !ok {
			return "", "", "", false, fmt.Errorf("unknown tool %q", p.Program)
		}
		pkg, engine, backup = t.Package, t.Engine, t.Backup
	}
	if _, ok := h.Pkg.(Remover); !ok {
		return "", "", "", false, errors.New("the package manager cannot remove packages")
	}
	inst, err := h.Pkg.Installed(ctx, pkg)
	if err != nil {
		return "", "", "", false, err
	}
	if inst == nil {
		return "", "", "", false, fmt.Errorf("%s is not installed", pkg)
	}
	if backup {
		srv, err := h.Pkg.Installed(ctx, serverPackage(engine))
		if err != nil {
			return "", "", "", false, err
		}
		if srv != nil {
			return "", "", "", false, fmt.Errorf("%s is the backup tool of the installed %s; it goes only with the engine", pkg, engine)
		}
	}
	return pkg, unit, engine, backup, nil
}

func (h Remove) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	_, _, _, _, err := h.target(ctx, j)
	return err
}

func (h Remove) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	pkg, unit, _, _, err := h.target(ctx, j)
	if err != nil {
		return nil, err
	}
	inst, _ := h.Pkg.Installed(ctx, pkg)
	if unit != "" && h.Sys != nil {
		prog("systemctl disable --now "+unit, 0.3)
		if err := h.Sys.DisableNow(ctx, unit); err != nil {
			return nil, err
		}
	}
	prog("removing "+pkg, 0.6)
	if err := h.Pkg.(Remover).Remove(ctx, pkg); err != nil {
		return nil, err
	}
	var p api.RemoveParams
	_ = json.Unmarshal(j.Params, &p)
	if err := h.Stopped.Clear(p.Program); err != nil {
		return nil, err
	}
	from := ""
	if inst != nil {
		from = inst.EVR()
	}
	return json.Marshal(map[string]string{"program": p.Program, "package": pkg, "removed": from})
}

func (h Remove) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	var p api.RemoveParams
	_ = json.Unmarshal(j.Params, &p)
	pkg := p.Program
	if e, ok := catalog.ExporterByName(p.Program); ok {
		pkg = e.Package
	}
	inst, err := h.Pkg.Installed(ctx, pkg)
	if err != nil {
		return err
	}
	if inst != nil {
		return fmt.Errorf("%s %s is still installed", pkg, inst.EVR())
	}
	prog(pkg+" removed", 1)
	return nil
}

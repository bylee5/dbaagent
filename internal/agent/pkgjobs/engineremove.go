package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// EngineRemove removes an engine's server package, and its backup tools with it, keeping the
// data (docs/server-edit.md 4.3). The server must have been stopped by a service job: the
// stop record says the stop was meant. The rpmbuilder specs leave /data/<engine> alone (it
// is not in %files) and their %preun only disables the unit; the configuration file is
// %config(noreplace), which rpm deletes when unchanged, so a copy is kept first.
type EngineRemove struct {
	Pkg     pkgmgr.Provider
	Sys     System
	Stopped *Stopped
	Locks   map[string]*sync.Mutex
	// Configs are the engines' configuration files, copied to <file>.removed before removal.
	Configs map[string]string
	// Kept are the other paths left behind, reported in the result.
	Kept map[string][]string
}

type engineRemoveTarget struct {
	engine string
	unit   string
	pkgs   []string // the server first, then its backup tools
	from   map[string]string
}

func (h EngineRemove) target(ctx context.Context, j api.Job) (engineRemoveTarget, error) {
	var p api.RemoveParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return engineRemoveTarget{}, fmt.Errorf("params: %w", err)
	}
	unit, ok := EngineUnits[p.Program]
	if !ok {
		return engineRemoveTarget{}, fmt.Errorf("unknown engine %q: mysql or mongodb", p.Program)
	}
	if _, ok := h.Pkg.(Remover); !ok {
		return engineRemoveTarget{}, errors.New("the package manager cannot remove packages")
	}
	if h.Sys == nil {
		return engineRemoveTarget{}, errors.New("no service manager on this host")
	}
	t := engineRemoveTarget{engine: p.Program, unit: unit, from: map[string]string{}}
	srv, err := h.Pkg.Installed(ctx, serverPackage(p.Program))
	if err != nil {
		return t, err
	}
	if srv == nil {
		return t, fmt.Errorf("%s is not installed", serverPackage(p.Program))
	}
	t.pkgs, t.from[srv.Name] = []string{srv.Name}, srv.EVR()
	for _, tool := range catalog.Tools {
		if tool.Engine != p.Program || !tool.Backup {
			continue
		}
		inst, err := h.Pkg.Installed(ctx, tool.Package)
		if err != nil {
			return t, err
		}
		if inst != nil {
			t.pkgs, t.from[inst.Name] = append(t.pkgs, inst.Name), inst.EVR()
		}
	}
	return t, nil
}

// stoppedCheck requires the server to be stopped on purpose and down.
func (h EngineRemove) stoppedCheck(ctx context.Context, t engineRemoveTarget) error {
	if !h.Stopped.Has(t.engine) {
		return fmt.Errorf("%s was not stopped by a service job: stop it first (the change does)", t.engine)
	}
	if active, _ := h.Sys.UnitStatus(ctx, t.unit); active {
		return fmt.Errorf("%s is running although it was stopped: start and stop it again", t.unit)
	}
	return nil
}

func (h EngineRemove) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	t, err := h.target(ctx, j)
	if err != nil {
		return err
	}
	return h.stoppedCheck(ctx, t)
}

func (h EngineRemove) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	t, err := h.target(ctx, j)
	if err != nil {
		return nil, err
	}
	if l := h.Locks[t.engine]; l != nil {
		prog("waiting for the "+t.engine+" instance lock", 0.1)
		for !l.TryLock() {
			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("waiting for the instance lock: %w", ctx.Err())
			case <-time.After(time.Second):
			}
		}
		defer l.Unlock()
	}
	// checked again under the lock: nothing may have started it since the precheck
	if err := h.stoppedCheck(ctx, t); err != nil {
		return nil, err
	}
	kept := append([]string{}, h.Kept[t.engine]...)
	if conf := h.Configs[t.engine]; conf != "" {
		b, err := os.ReadFile(conf)
		switch {
		case err == nil:
			fi, _ := os.Stat(conf)
			if err := os.WriteFile(conf+".removed", b, fi.Mode().Perm()); err != nil {
				return nil, fmt.Errorf("keeping %s: %w", conf, err)
			}
			kept = append(kept, conf+".removed")
		case !errors.Is(err, os.ErrNotExist):
			return nil, fmt.Errorf("keeping %s: %w", conf, err)
		}
	}
	prog(fmt.Sprintf("removing %v (data is kept)", t.pkgs), 0.5)
	if err := h.Pkg.(Remover).Remove(ctx, t.pkgs...); err != nil {
		return nil, err
	}
	if err := h.Stopped.Clear(t.engine); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"program": t.engine, "removed": t.from, "kept": kept})
}

func (h EngineRemove) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	var p api.RemoveParams
	_ = json.Unmarshal(j.Params, &p)
	pkgs := []string{serverPackage(p.Program)}
	for _, tool := range catalog.Tools {
		if tool.Engine == p.Program && tool.Backup {
			pkgs = append(pkgs, tool.Package)
		}
	}
	for _, name := range pkgs {
		inst, err := h.Pkg.Installed(ctx, name)
		if err != nil {
			return err
		}
		if inst != nil {
			return fmt.Errorf("%s %s is still installed", name, inst.EVR())
		}
	}
	prog(p.Program+" removed; its data is kept", 1)
	return nil
}

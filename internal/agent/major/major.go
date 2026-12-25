// Package major checks and runs major upgrades (docs/major-upgrade.md): an engine, tool or
// exporter moved to the repository of another major. upgrade_check only reports findings;
// major_upgrade runs the same checks and then the upgrade.
package major

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Target is the upgrade a job asks for, resolved on the host.
type Target struct {
	Program  string // as the job names it: mysql, mongosh, node_exporter
	Package  string // the rpm: mysql, mongosh, node-exporter
	From, To pkgmgr.NEVRA
	FromRepo string
	ToRepo   string
	// Dir is a scratch directory of the job (target builds are unpacked there by checks).
	Dir string
}

// Add records a finding.
type Add func(level, code, msg string)

// Engine is the part of a major upgrade only an engine knows (docs/major-upgrade.md 4.2, 4.3,
// 5.1, 5.2). The mysql and mongodb engines implement it.
type Engine interface {
	// MajorCheck adds the engine's findings. It changes nothing on the host.
	MajorCheck(ctx context.Context, t Target, add Add)
	// MajorUpgrade moves the server once every check passed. restore is true when it failed
	// after the new server changed the data: only a restore brings the old major back.
	MajorUpgrade(ctx context.Context, t Target, prog jobrunner.Progress) (restore bool, err error)
}

// Handler is upgrade_check (Check) and major_upgrade.
type Handler struct {
	Check   bool
	Pkg     pkgmgr.Provider
	Sys     pkgjobs.System
	Compat  pkgjobs.CompatSource
	Engines map[string]Engine
	// Locks are the instance locks: a backup tool changes under its engine's.
	Locks map[string]*sync.Mutex
	// Probe checks an exporter's /metrics on its port; nil checks only that the unit runs.
	Probe func(ctx context.Context, port int) error
	// TmpDir holds the jobs' scratch directories.
	TmpDir string
	// FreeBytes reports the free space of a directory; nil skips the disk check.
	FreeBytes func(dir string) (uint64, error)
}

// MinFree is the free space the disk check wants for packages and unpacked builds.
const MinFree = 2 << 30

func params(j api.Job) (api.MajorParams, error) {
	var p api.MajorParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.Program == "" || p.Repo == "" {
		return p, errors.New("params.program and params.repo are required")
	}
	return p, nil
}

// kind of program: engine, tool or exporter, and its package.
func (h Handler) resolve(program string) (pkg, kind string, exp catalog.Exporter, err error) {
	if _, ok := h.Engines[program]; ok {
		return program, "engine", exp, nil
	}
	if program == api.EngineMySQL || program == api.EngineMongoDB || program == api.EnginePostgreSQL {
		return "", "", exp, fmt.Errorf("this agent does not manage %s", program)
	}
	if t, ok := catalog.ToolByPackage(program); ok {
		return t.Package, "tool", exp, nil
	}
	if e, ok := catalog.ExporterByName(program); ok {
		return e.Package, "exporter", e, nil
	}
	if program == catalog.AgentPackage {
		return "", "", exp, errors.New("dba-agent major upgrades are not supported yet (docs/major-upgrade.md 9)")
	}
	return "", "", exp, fmt.Errorf("unknown program %q", program)
}

// findings collects the checks; blocks are joined into an error by major_upgrade.
type findings struct{ list []api.UpgradeFinding }

func (f *findings) add(level, code, msg string) {
	f.list = append(f.list, api.UpgradeFinding{Level: level, Code: code, Message: msg})
}

func (f *findings) blocks() []string {
	var out []string
	for _, x := range f.list {
		if x.Level == api.FindingBlock {
			out = append(out, x.Code+": "+x.Message)
		}
	}
	return out
}

// target resolves the job on the host and runs every check. t is filled as far as it could be.
func (h Handler) target(ctx context.Context, j api.Job) (Target, *findings, error) {
	f := &findings{}
	p, err := params(j)
	if err != nil {
		return Target{}, nil, err
	}
	pkg, kind, _, err := h.resolve(p.Program)
	if err != nil {
		return Target{}, nil, err
	}
	t := Target{Program: p.Program, Package: pkg, ToRepo: p.Repo}
	inst, err := h.Pkg.Installed(ctx, pkg)
	if err != nil {
		return t, nil, err
	}
	if inst == nil {
		return t, nil, fmt.Errorf("%s is not installed", pkg)
	}
	t.From = *inst
	t.FromRepo = catalog.RepoForVersion(pkg, inst.Version)
	if err := catalog.CheckMajorPath(pkg, t.FromRepo, p.Repo); err != nil {
		f.add(api.FindingBlock, "path", err.Error())
		return t, f, nil
	}
	f.add(api.FindingOK, "path", fmt.Sprintf("%s → %s", t.FromRepo, t.ToRepo))
	to, err := pick(ctx, h.Pkg, p.Repo, pkg, p.Version)
	if err != nil {
		f.add(api.FindingBlock, "target", err.Error())
		return t, f, nil
	}
	t.To = to
	if pkgmgr.CompareEVR(to, *inst) <= 0 {
		f.add(api.FindingBlock, "target", fmt.Sprintf("%s is not newer than the installed %s", to.EVR(), inst.EVR()))
		return t, f, nil
	}
	f.add(api.FindingOK, "target", fmt.Sprintf("%s %s → %s", pkg, inst.EVR(), to.EVR()))
	if h.FreeBytes != nil {
		dir := h.TmpDir
		if free, err := h.FreeBytes(dir); err != nil {
			f.add(api.FindingWarn, "disk", fmt.Sprintf("free space of %s: %v", dir, err))
		} else if free < MinFree {
			f.add(api.FindingBlock, "disk", fmt.Sprintf("%s has %d MiB free, %d MiB needed", dir, free>>20, uint64(MinFree)>>20))
		} else {
			f.add(api.FindingOK, "disk", fmt.Sprintf("%s: %d MiB free", dir, free>>20))
		}
	}
	if _, ok := h.Pkg.(pkgmgr.RepoSwitcher); !ok {
		f.add(api.FindingBlock, "repo", "the package manager cannot switch repositories")
	}
	switch kind {
	case "engine":
		if _, ok := h.Pkg.(pkgjobs.Remover); !ok {
			f.add(api.FindingBlock, "repo", "the package manager cannot remove packages")
		}
		if h.TmpDir != "" {
			t.Dir = filepath.Join(h.TmpDir, "major-"+j.ID)
			if err := os.MkdirAll(t.Dir, 0o700); err != nil {
				return t, nil, err
			}
		}
		h.Engines[p.Program].MajorCheck(ctx, t, f.add)
	case "tool":
		h.toolCheck(ctx, t, f)
	case "exporter":
		if e, _ := catalog.ExporterByName(p.Program); h.Sys != nil {
			active, _ := h.Sys.UnitStatus(ctx, e.Unit)
			msg := e.Unit + " is stopped: it stays stopped"
			if active {
				msg = e.Unit + " runs: it is restarted after the upgrade and checked"
			}
			f.add(api.FindingOK, "service", msg)
		}
	}
	return t, f, nil
}

// toolCheck: a backup tool must stay usable for the installed server (D15).
func (h Handler) toolCheck(ctx context.Context, t Target, f *findings) {
	tool, _ := catalog.ToolByPackage(t.Package)
	if !tool.Backup || h.Compat == nil {
		return
	}
	srv, err := h.Pkg.Installed(ctx, tool.Engine)
	if err != nil || srv == nil {
		return
	}
	rules, err := h.Compat.Compat(ctx)
	if err != nil {
		f.add(api.FindingBlock, "tool_compat", "compatibility rules: "+err.Error())
		return
	}
	r, ok := pkgmgr.CompatRule(rules, srv.Name, srv.Version)
	if !ok {
		f.add(api.FindingWarn, "tool_compat", fmt.Sprintf("no pkg_compat rule for %s %s", srv.Name, srv.Version))
		return
	}
	if r.ToolRepo != t.ToRepo {
		f.add(api.FindingBlock, "tool_compat", fmt.Sprintf("pkg_compat for %s %s wants %s from %s, not %s (D15)", srv.Name, srv.Version, r.ToolPackage, r.ToolRepo, t.ToRepo))
		return
	}
	f.add(api.FindingOK, "tool_compat", fmt.Sprintf("%s %s backs up %s %s", t.Package, t.To.Version, srv.Name, srv.Version))
}

func (h Handler) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := params(j)
	if err != nil {
		return err
	}
	if _, _, _, err := h.resolve(p.Program); err != nil {
		return err
	}
	if h.Check {
		return nil
	}
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	_, f, err := h.target(ctx, j)
	if err != nil {
		return err
	}
	if b := f.blocks(); len(b) > 0 {
		return fmt.Errorf("the upgrade checks failed, nothing was changed:\n%s", strings.Join(b, "\n"))
	}
	return nil
}

func (h Handler) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	if h.Check {
		prog("checking", 0.1)
	}
	t, f, err := h.target(ctx, j)
	if t.Dir != "" {
		defer os.RemoveAll(t.Dir)
	}
	if err != nil {
		return nil, err
	}
	res := api.MajorResult{Program: t.Program, Package: t.Package, From: t.From.EVR(), FromRepo: t.FromRepo, ToRepo: t.ToRepo,
		Findings: f.list, OK: len(f.blocks()) == 0}
	if t.To.Name != "" {
		res.To = t.To.EVR()
	}
	if h.Check {
		return json.Marshal(res)
	}
	if !res.OK { // the checks changed between PRECHECK and now
		return nil, fmt.Errorf("the upgrade checks failed, nothing was changed:\n%s", strings.Join(f.blocks(), "\n"))
	}
	_, kind, exp, _ := h.resolve(t.Program)
	switch kind {
	case "engine":
		restore, err := h.Engines[t.Program].MajorUpgrade(ctx, t, prog)
		if err != nil {
			if restore {
				res.Restore = true
				b, _ := json.Marshal(res)
				return b, fmt.Errorf("%w\nthe new %s changed the data: restore from the backup before the upgrade to go back to %s", err, t.Package, t.FromRepo)
			}
			return nil, err
		}
	default:
		if err := h.toolUpgrade(ctx, t, kind, exp, prog); err != nil {
			return nil, err
		}
	}
	res.Changed = true
	return json.Marshal(res)
}

// toolUpgrade moves a tool or exporter (docs/major-upgrade.md 5.3): one dnf transaction from
// the new repository; on failure the old repository and build come back.
func (h Handler) toolUpgrade(ctx context.Context, t Target, kind string, e catalog.Exporter, prog jobrunner.Progress) error {
	if tool, ok := catalog.ToolByPackage(t.Package); ok && tool.Backup {
		if l := h.Locks[tool.Engine]; l != nil {
			l.Lock()
			defer l.Unlock()
		}
	}
	running := false
	if kind == "exporter" {
		running, _ = h.Sys.UnitStatus(ctx, e.Unit)
		if running {
			prog("stopping "+e.Unit, 0.2)
			if err := h.Sys.Control(ctx, "stop", e.Unit); err != nil {
				return err
			}
		}
	}
	restart := func() error {
		if !running {
			return nil
		}
		if err := h.Sys.Control(ctx, "start", e.Unit); err != nil {
			return err
		}
		return h.probe(ctx, e)
	}
	sw, err := h.Pkg.(pkgmgr.RepoSwitcher).SwitchRepo(ctx, t.FromRepo, t.ToRepo)
	if err != nil {
		_ = restart()
		return err
	}
	prog("installing "+t.To.String()+" from "+t.ToRepo, 0.5)
	if err := h.Pkg.Install(ctx, t.ToRepo, t.To); err != nil {
		if uerr := sw.Undo(); uerr != nil {
			err = fmt.Errorf("%w; putting %s back: %v", err, t.FromRepo, uerr)
		}
		_ = restart()
		return err
	}
	if err := restart(); err != nil {
		// back to the old major: the repository, then the build
		prog("the new build does not run; going back to "+t.From.String(), 0.8)
		back := err
		if uerr := sw.Undo(); uerr != nil {
			return fmt.Errorf("%w; putting %s back: %v", back, t.FromRepo, uerr)
		}
		if ierr := h.Pkg.Install(ctx, t.FromRepo, t.From); ierr != nil {
			return fmt.Errorf("%w; reinstalling %s: %v", back, t.From, ierr)
		}
		if rerr := restart(); rerr != nil {
			return fmt.Errorf("%w; %s is back but does not run either: %v", back, t.From, rerr)
		}
		return fmt.Errorf("%w; went back to %s, which runs", back, t.From.EVR())
	}
	sw.Done()
	return nil
}

func (h Handler) probe(ctx context.Context, e catalog.Exporter) error {
	deadline := time.Now().Add(time.Minute)
	for {
		active, _ := h.Sys.UnitStatus(ctx, e.Unit)
		var err error
		switch {
		case !active:
			err = fmt.Errorf("%s is not running", e.Unit)
		case h.Probe != nil && e.Port > 0:
			err = h.Probe(ctx, e.Port)
		}
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func (h Handler) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	if h.Check {
		return nil
	}
	p, err := params(j)
	if err != nil {
		return err
	}
	pkg, _, _, err := h.resolve(p.Program)
	if err != nil {
		return err
	}
	inst, err := h.Pkg.Installed(ctx, pkg)
	if err != nil {
		return err
	}
	if inst == nil {
		return fmt.Errorf("%s is not installed", pkg)
	}
	if got := catalog.RepoForVersion(pkg, inst.Version); got != p.Repo {
		return fmt.Errorf("%s %s is installed, which is not from %s", pkg, inst.EVR(), p.Repo)
	}
	prog(pkg+" "+inst.EVR()+" from "+p.Repo, 1)
	return nil
}

// pick returns the build of version (latest if empty) in repo.
func pick(ctx context.Context, pm pkgmgr.Provider, repo, name, version string) (pkgmgr.NEVRA, error) {
	vs, err := pm.Versions(ctx, repo, name)
	if err != nil {
		return pkgmgr.NEVRA{}, err
	}
	if len(vs) == 0 {
		return pkgmgr.NEVRA{}, fmt.Errorf("no %s builds in %s", name, repo)
	}
	if version == "" {
		return vs[len(vs)-1], nil
	}
	sort.SliceStable(vs, func(i, k int) bool { return pkgmgr.CompareEVR(vs[i], vs[k]) < 0 })
	var found *pkgmgr.NEVRA
	for i := range vs {
		if vs[i].MatchVersion(version) {
			found = &vs[i]
		}
	}
	if found == nil {
		return pkgmgr.NEVRA{}, fmt.Errorf("%s %s is not in %s", name, version, repo)
	}
	return *found, nil
}

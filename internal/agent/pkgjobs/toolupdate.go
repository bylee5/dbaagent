package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// ToolUpdate moves the command-line tools that come with an engine (mysql-shell; mongodb-tools,
// mongosh) or stand alone (aws-cli-v2) to another build of their repository. Nothing restarts. A backup tool never goes
// below what the installed server needs (D15), and it is changed while holding the engine's
// instance lock, so a running backup or restore keeps its tool until it ends.
type ToolUpdate struct {
	// Install makes it tool_install: the tool must be named and not installed, and its
	// engine must be (docs/server-edit.md 3).
	Install bool
	Pkg     pkgmgr.Provider
	Compat  CompatSource
	// Locks are the instance locks by engine (nil: none).
	Locks map[string]*sync.Mutex
	// VersionCmd is the command that prints a tool's version after the change (nil or a
	// missing entry: not checked).
	VersionCmd map[string][]string
	// Exec runs VersionCmd; nil uses pkgmgr.ExecRunner.
	Exec pkgmgr.Runner
}

// toolPlan is one tool's change.
type toolPlan struct {
	tool   catalog.Tool
	repo   string
	inst   pkgmgr.NEVRA
	target pkgmgr.NEVRA
}

func (h ToolUpdate) plan(ctx context.Context, j api.Job) ([]toolPlan, error) {
	var p api.ToolUpdateParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return nil, fmt.Errorf("params: %w", err)
		}
	}
	var tools []catalog.Tool
	if h.Install && p.Tool == "" {
		return nil, errors.New("tool_install needs params.tool")
	}
	if p.Tool != "" {
		t, ok := catalog.ToolByPackage(p.Tool)
		if !ok {
			return nil, fmt.Errorf("unknown tool %q (tools: %s)", p.Tool, strings.Join(toolNames(), ", "))
		}
		tools = []catalog.Tool{t}
	} else {
		if p.Version != "" {
			return nil, errors.New("version needs a tool")
		}
		tools = catalog.Tools
	}
	var rules []api.CompatRule
	var out []toolPlan
	installed := 0
	for _, t := range tools {
		inst, err := h.Pkg.Installed(ctx, t.Package)
		if err != nil {
			return nil, err
		}
		if h.Install {
			if inst != nil {
				return nil, fmt.Errorf("%s %s is already installed; use tool_update", t.Package, inst.EVR())
			}
			if t.Engine != "" {
				srv, err := h.Pkg.Installed(ctx, serverPackage(t.Engine))
				if err != nil {
					return nil, err
				}
				if srv == nil {
					return nil, fmt.Errorf("%s comes with %s, which is not installed", t.Package, t.Engine)
				}
			}
		} else if inst == nil {
			if p.Tool != "" && t.Engine == "" {
				return nil, fmt.Errorf("%s is not installed; use tool_install", t.Package)
			}
			if p.Tool != "" {
				return nil, fmt.Errorf("%s is not installed; the %s install job installs it", t.Package, t.Engine)
			}
			continue
		}
		installed++
		pl := toolPlan{tool: t, repo: t.Repo}
		if t.EngineMajor { // the engine's major names the repository (xtrabackup84 for MySQL 8.4)
			srv, err := h.Pkg.Installed(ctx, serverPackage(t.Engine))
			if err != nil {
				return nil, err
			}
			if srv != nil {
				pl.repo = t.RepoFor(srv.Version)
			}
		}
		if inst != nil {
			pl.inst = *inst
			if !t.EngineMajor {
				pl.repo = catalog.RepoOfInstalled(t.Package, inst.Version, t.Repo) // after a major upgrade
			}
		}
		// a backup tool: the server's rule names its repository and the minimum it needs
		min := ""
		var server *pkgmgr.NEVRA
		if t.Backup {
			if rules == nil && h.Compat != nil {
				if rules, err = h.Compat.Compat(ctx); err != nil {
					return nil, fmt.Errorf("compatibility rules: %w", err)
				}
			}
			if server, err = h.Pkg.Installed(ctx, serverPackage(t.Engine)); err != nil {
				return nil, err
			}
			if server != nil {
				if r, ok := pkgmgr.CompatRule(rules, server.Name, server.Version); ok {
					if r.ToolPackage != t.Package {
						return nil, fmt.Errorf("pkg_compat for %s %s names %s, not %s", server.Name, server.Version, r.ToolPackage, t.Package)
					}
					pl.repo, min = r.ToolRepo, pkgmgr.MinTool(r, server.Version)
				}
			}
		}
		vs, err := h.Pkg.Versions(ctx, pl.repo, t.Package)
		if err != nil {
			return nil, err
		}
		if len(vs) == 0 {
			return nil, fmt.Errorf("no %s builds in %s", t.Package, pl.repo)
		}
		pl.target = vs[0]
		for _, v := range vs[1:] {
			if pkgmgr.CompareEVR(v, pl.target) > 0 {
				pl.target = v
			}
		}
		if p.Version != "" {
			found := false
			for _, v := range vs {
				if v.MatchVersion(p.Version) {
					pl.target, found = v, true
				}
			}
			if !found {
				return nil, fmt.Errorf("%s %s is not in %s", t.Package, p.Version, pl.repo)
			}
		}
		if !h.Install && pkgmgr.CompareEVR(pl.target, pl.inst) < 0 && !p.AllowDowngrade {
			if p.Tool == "" { // updating everything never goes back; a newer installed build stays
				continue
			}
			return nil, fmt.Errorf("%s is older than the installed %s; set allow_downgrade", pl.target.EVR(), pl.inst.EVR())
		}
		if min != "" && pkgmgr.Vercmp(pl.target.Version, min) < 0 {
			return nil, fmt.Errorf("%s %s is below %s for %s %s (D15): backups would fail",
				t.Package, pl.target.Version, min, server.Name, server.Version)
		}
		out = append(out, pl)
	}
	if installed == 0 {
		return nil, errors.New("no tool installed (" + strings.Join(toolNames(), ", ") + ")")
	}
	return out, nil
}

func toolNames() []string {
	var out []string
	for _, t := range catalog.Tools {
		out = append(out, t.Package)
	}
	return out
}

// serverPackage is the server package of an engine; the names are the same in rpmbuilder.
func serverPackage(engine string) string { return engine }

func (h ToolUpdate) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	_, err := h.plan(ctx, j)
	return err
}

func (h ToolUpdate) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	plans, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	res := api.ToolUpdateResult{Tools: []api.ToolChange{}}
	for i, pl := range plans {
		ch := api.ToolChange{Tool: pl.tool.Package, Repo: pl.repo, To: pl.target.EVR()}
		if pl.inst.Name != "" {
			ch.From = pl.inst.EVR()
		}
		frac := float64(i) / float64(len(plans))
		if pl.inst.Name == "" || !pl.inst.SameBuild(pl.target) {
			if err := h.install(ctx, pl, prog, frac); err != nil {
				return nil, err
			}
			ch.Changed = true
		}
		now, err := h.Pkg.Installed(ctx, pl.tool.Package)
		if err != nil {
			return nil, err
		}
		if now == nil || !now.SameBuild(pl.target) {
			got := "nothing"
			if now != nil {
				got = now.EVR()
			}
			return nil, fmt.Errorf("%s: %s is installed after the change, want %s", pl.tool.Package, got, pl.target.EVR())
		}
		if ch.Reported, err = h.reported(ctx, pl); err != nil {
			return nil, err
		}
		res.Tools = append(res.Tools, ch)
	}
	return json.Marshal(res)
}

// install changes one tool, holding its engine's lock for a backup tool.
func (h ToolUpdate) install(ctx context.Context, pl toolPlan, prog jobrunner.Progress, frac float64) error {
	if l := h.Locks[pl.tool.Engine]; l != nil && (pl.tool.Backup || pl.tool.Physical) {
		prog("waiting for the "+pl.tool.Engine+" instance lock (a backup or restore may be running)", frac)
		for !l.TryLock() {
			select {
			case <-ctx.Done():
				return fmt.Errorf("waiting for the instance lock: %w", ctx.Err())
			case <-time.After(time.Second):
			}
		}
		defer l.Unlock()
	}
	// an engine-major tool left on another major (MySQL went 8.4 → 9.7): its repository moves first
	if from := catalog.RepoOfInstalled(pl.tool.Package, pl.inst.Version, pl.tool.Repo); pl.tool.EngineMajor && pl.inst.Name != "" && from != pl.repo {
		sr, ok := h.Pkg.(pkgmgr.RepoSwitcher)
		if !ok {
			return errors.New("the package manager cannot switch repositories")
		}
		prog("switching the repository "+from+" → "+pl.repo, frac+0.05)
		sw, err := sr.SwitchRepo(ctx, from, pl.repo)
		if err != nil {
			return err
		}
		prog("installing "+pl.target.String()+" from "+pl.repo, frac+0.1)
		if err := h.Pkg.Install(ctx, pl.repo, pl.target); err != nil {
			if uerr := sw.Undo(); uerr != nil {
				err = fmt.Errorf("%w; putting %s back: %v", err, from, uerr)
			}
			return err
		}
		sw.Done()
		return nil
	}
	prog("installing "+pl.target.String()+" from "+pl.repo, frac+0.1)
	return h.Pkg.Install(ctx, pl.repo, pl.target)
}

// reported runs the tool's --version and wants the new version in its output.
func (h ToolUpdate) reported(ctx context.Context, pl toolPlan) (string, error) {
	cmd := h.VersionCmd[pl.tool.Package]
	if len(cmd) == 0 {
		return "", nil
	}
	run := h.Exec
	if run == nil {
		run = pkgmgr.ExecRunner
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := run(ctx, cmd[0], cmd[1:]...)
	if err != nil {
		return "", fmt.Errorf("%s after the change: %w", pl.tool.Package, err)
	}
	line, ok := reportsVersion(string(out), pl.target.Version)
	if !ok {
		return line, fmt.Errorf("%s reports %q, want %s", pl.tool.Package, line, pl.target.Version)
	}
	return line, nil
}

var versionish = regexp.MustCompile(`\d+\.\d+`)

// reportsVersion finds want in a tool's --version output and returns the line that says it.
// Other lines are noise: mysqlsh 26.10 first prints "Cannot set LC_ALL to locale en_US.UTF-8"
// on hosts without that locale, whatever LC_ALL is. An upstream hotfix (26.10.0.1, 8.4.13.1)
// keeps the x.y.z of its release in the binary, so a four-part want also matches its x.y.z.
// A match must stand alone: 8.4.1 is not in "8.4.13".
func reportsVersion(out, want string) (string, bool) {
	wants := []string{want}
	if p := strings.Split(want, "."); len(p) == 4 {
		wants = append(wants, strings.Join(p[:3], "."))
	}
	var first, shown string
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if first == "" {
			first = l
		}
		if shown == "" && versionish.MatchString(l) {
			shown = l
		}
		for _, w := range wants {
			if regexp.MustCompile(`(?:^|[^\d.])` + regexp.QuoteMeta(w) + `(?:$|[^\d.]|\.(?:$|\D))`).MatchString(l) {
				return l, true
			}
		}
	}
	if shown == "" {
		shown = first
	}
	return shown, false
}

func (ToolUpdate) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// Package inventory collects what the agent reports about its host (DESIGN 3.2).
package inventory

import (
	"context"
	"runtime"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Units reports the state of systemd units.
type Units interface {
	UnitStatus(ctx context.Context, unit string) (active, enabled bool)
}

// Collector gathers the inventory. Pkg and Units may be nil (non-Linux).
type Collector struct {
	Pkg         pkgmgr.Provider
	Units       Units
	MetricsPort int
	// Engines report the database servers on the host (nil when none).
	Engines []func(context.Context) *api.Instance
	// Latest finds the repository's newest build of the installed packages and of the tools and
	// exporters that could be installed (nil: not reported).
	Latest *Latest
	// Stopped reports the services a service job stopped on purpose (nil: none).
	Stopped func(program string) bool
	// OldDirs finds the data directories restores moved aside (nil: not reported).
	OldDirs func([]api.Instance) []api.OldDir
	// ConfFiles lists the files the agent can file-back up (nil: not reported).
	ConfFiles func(context.Context) []api.ConfTarget
	// JobKey is the agent's job key recipient (docs/windows-mssql.md 5.1).
	JobKey string
	// GOOS picks the exporters and tools of that OS (runtime.GOOS when empty).
	GOOS string
	// Reboot reports a pending Windows restart (nil: not reported).
	Reboot func() (bool, []string)
}

func (c Collector) goos() string {
	if c.GOOS != "" {
		return c.GOOS
	}
	return runtime.GOOS
}

// Collect returns the current inventory. Lookups that fail are left out.
func (c Collector) Collect(ctx context.Context) api.Inventory {
	inv := api.Inventory{OSRelease: osRelease(), Kernel: kernel(), MetricsPort: c.MetricsPort, JobKey: c.JobKey}
	if c.Reboot != nil {
		inv.RebootPending, inv.RebootReasons = c.Reboot()
	}
	if c.Pkg == nil { // Windows: no dnf; the engines are still reported
		c.instances(ctx, &inv)
		if c.OldDirs != nil {
			inv.OldDirs = c.OldDirs(inv.Instances)
		}
		if c.ConfFiles != nil {
			inv.ConfFiles = c.ConfFiles(ctx)
		}
		return inv
	}
	installed := map[string]*pkgmgr.NEVRA{}
	for _, name := range catalog.TrackedPackages {
		n, err := c.Pkg.Installed(ctx, name)
		if err != nil || n == nil {
			continue
		}
		installed[name] = n
		p := api.InstalledPackage{Name: name, EVR: n.EVR(), Arch: n.Arch}
		if repo := RepoOf(name, *n); repo != "" && c.Latest != nil {
			p.Latest, p.Versions, p.VersionsAt = c.Latest.List(ctx, repo, name)
		}
		inv.Packages = append(inv.Packages, p)
	}
	for _, e := range catalog.Exporters {
		if !e.ForOS(c.goos()) {
			continue
		}
		n, ok := installed[e.Package]
		if !ok {
			continue
		}
		st := api.ExporterStatus{Name: e.Name, Port: e.Port, EVR: n.EVR()}
		if c.Units != nil {
			st.Active, st.Enabled = c.Units.UnitStatus(ctx, e.Unit)
		}
		if c.Stopped != nil { // one started on the host by hand is not stopped any more
			st.Stopped = c.Stopped(e.Name) && !st.Active
		}
		inv.Exporters = append(inv.Exporters, st)
	}
	c.instances(ctx, &inv)
	if c.Latest != nil {
		inv.Available = c.available(ctx, installed, inv.Instances)
	}
	if c.OldDirs != nil {
		inv.OldDirs = c.OldDirs(inv.Instances)
	}
	if c.ConfFiles != nil {
		inv.ConfFiles = c.ConfFiles(ctx)
	}
	return inv
}

// available looks up the exporters and tools that fit this host but are not installed:
// node_exporter everywhere, an engine's exporter and tools where that engine is installed.
func (c Collector) available(ctx context.Context, installed map[string]*pkgmgr.NEVRA, instances []api.Instance) []api.AvailablePackage {
	var out []api.AvailablePackage
	present := func(engine string) bool { // SQL Server is no package of ours: its instance counts
		if installed[engine] != nil {
			return true
		}
		for _, in := range instances {
			if in.Engine == engine {
				return true
			}
		}
		return false
	}
	look := func(pkg, repo, engine string) {
		if _, ok := installed[pkg]; ok {
			return
		}
		if engine != "" && !present(engine) {
			return
		}
		if evr, all, at := c.Latest.List(ctx, repo, pkg); evr != "" {
			out = append(out, api.AvailablePackage{Name: pkg, Repo: repo, Latest: evr, Versions: all, VersionsAt: at})
		}
	}
	for _, e := range catalog.Exporters {
		if e.ForOS(c.goos()) {
			look(e.Package, e.Repo, e.Engine)
		}
	}
	for _, t := range catalog.Tools {
		if t.ForOS(c.goos()) {
			repo := t.Repo
			if srv := installed[t.Engine]; t.EngineMajor && srv != nil {
				repo = t.RepoFor(srv.Version) // xtrabackup97 next to MySQL 9.7
			}
			look(t.Package, repo, t.Engine)
		}
	}
	return out
}

func (c Collector) instances(ctx context.Context, inv *api.Inventory) {
	for _, detect := range c.Engines {
		if in := detect(ctx); in != nil {
			if c.Stopped != nil {
				in.Stopped = c.Stopped(in.Engine)
			}
			inv.Instances = append(inv.Instances, *in)
		}
	}
}

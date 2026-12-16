// Package inventory collects what the agent reports about its host (DESIGN 3.2).
package inventory

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"strings"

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
}

// Collect returns the current inventory. Lookups that fail are left out.
func (c Collector) Collect(ctx context.Context) api.Inventory {
	inv := api.Inventory{OSRelease: osRelease(), Kernel: kernel(), MetricsPort: c.MetricsPort}
	if c.Pkg == nil {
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
		n, ok := installed[e.Package]
		if !ok {
			continue
		}
		st := api.ExporterStatus{Name: e.Name, Port: e.Port, EVR: n.EVR()}
		if c.Stopped != nil {
			st.Stopped = c.Stopped(e.Name)
		}
		if c.Units != nil {
			st.Active, st.Enabled = c.Units.UnitStatus(ctx, e.Unit)
		}
		inv.Exporters = append(inv.Exporters, st)
	}
	for _, detect := range c.Engines {
		if in := detect(ctx); in != nil {
			if c.Stopped != nil {
				in.Stopped = c.Stopped(in.Engine)
			}
			inv.Instances = append(inv.Instances, *in)
		}
	}
	if c.Latest != nil {
		inv.Available = c.available(ctx, installed)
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
func (c Collector) available(ctx context.Context, installed map[string]*pkgmgr.NEVRA) []api.AvailablePackage {
	var out []api.AvailablePackage
	look := func(pkg, repo, engine string) {
		if _, ok := installed[pkg]; ok {
			return
		}
		if engine != "" && installed[engine] == nil {
			return
		}
		if evr, all, at := c.Latest.List(ctx, repo, pkg); evr != "" {
			out = append(out, api.AvailablePackage{Name: pkg, Repo: repo, Latest: evr, Versions: all, VersionsAt: at})
		}
	}
	for _, e := range catalog.Exporters {
		look(e.Package, e.Repo, e.Engine)
	}
	for _, t := range catalog.Tools {
		look(t.Package, t.Repo, t.Engine)
	}
	return out
}

func osRelease() string {
	b, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "PRETTY_NAME="); ok {
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}

func kernel() string {
	b, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

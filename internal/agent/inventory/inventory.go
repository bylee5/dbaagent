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
	// Latest finds the repository's newest build of the engines and dba-agent (nil: not reported).
	Latest *Latest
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
			p.Latest = c.Latest.Lookup(ctx, repo, name)
		}
		inv.Packages = append(inv.Packages, p)
	}
	for _, e := range catalog.Exporters {
		n, ok := installed[e.Package]
		if !ok {
			continue
		}
		st := api.ExporterStatus{Name: e.Name, Port: e.Port, EVR: n.EVR()}
		if c.Units != nil {
			st.Active, st.Enabled = c.Units.UnitStatus(ctx, e.Unit)
		}
		inv.Exporters = append(inv.Exporters, st)
	}
	for _, detect := range c.Engines {
		if in := detect(ctx); in != nil {
			inv.Instances = append(inv.Instances, *in)
		}
	}
	return inv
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

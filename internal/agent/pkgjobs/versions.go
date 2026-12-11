// Package pkgjobs holds the job handlers that work with packages: pkg_versions, agent_update,
// exporter_install and exporter_update (DESIGN 5.1, 6).
package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// CompatSource returns the controller's backup tool compatibility rules.
type CompatSource interface {
	Compat(ctx context.Context) ([]api.CompatRule, error)
}

// PkgVersions lists the builds of a package in a repository and, for backed-up servers,
// whether each has a backup tool (D15). It changes nothing on the host.
type PkgVersions struct {
	Pkg    pkgmgr.Provider
	Compat CompatSource
}

func parseVersions(j api.Job) (api.PkgVersionsParams, error) {
	var p api.PkgVersionsParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, fmt.Errorf("params: %w", err)
		}
	}
	if len(p.Repos) > 0 {
		if p.Repo != "" || p.Name != "" {
			return p, errors.New("params.repos goes without repo and name")
		}
		for _, r := range p.Repos {
			if catalog.Package(r) == "" {
				return p, fmt.Errorf("the package of repository %s is not known", r)
			}
		}
		return p, nil
	}
	if p.Repo == "" {
		return p, errors.New("params.repo is required")
	}
	if p.Name == "" {
		if p.Name = catalog.Package(p.Repo); p.Name == "" {
			return p, fmt.Errorf("params.name is required: the package of repository %s is not known", p.Repo)
		}
	}
	return p, nil
}

func (PkgVersions) Precheck(_ context.Context, j api.Job, _ jobrunner.Progress) error {
	_, err := parseVersions(j)
	return err
}

func (h PkgVersions) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := parseVersions(j)
	if err != nil {
		return nil, err
	}
	if len(p.Repos) > 0 {
		res := api.PkgVersionsResult{Versions: []api.PkgVersion{}}
		var rules []api.CompatRule
		for i, repo := range p.Repos {
			prog("listing "+repo, float64(i)/float64(len(p.Repos)))
			r, err := h.list(ctx, repo, catalog.Package(repo), &rules, prog)
			if err != nil {
				r = api.PkgVersionsResult{Repo: repo, Name: catalog.Package(repo), Versions: []api.PkgVersion{}, Error: err.Error()}
			}
			res.Results = append(res.Results, r)
		}
		return json.Marshal(res)
	}
	var rules []api.CompatRule
	res, err := h.list(ctx, p.Repo, p.Name, &rules, prog)
	if err != nil {
		return nil, err
	}
	return json.Marshal(res)
}

// list lists one repository; rules caches the compatibility rules across calls.
func (h PkgVersions) list(ctx context.Context, repo, name string, rules *[]api.CompatRule, prog jobrunner.Progress) (api.PkgVersionsResult, error) {
	p := api.PkgVersionsParams{Repo: repo, Name: name}
	vs, err := h.Pkg.Versions(ctx, p.Repo, p.Name)
	if err != nil {
		return api.PkgVersionsResult{}, err
	}
	res := api.PkgVersionsResult{Repo: p.Repo, Name: p.Name, Versions: []api.PkgVersion{}}
	if inst, err := h.Pkg.Installed(ctx, p.Name); err != nil {
		return res, err
	} else if inst != nil {
		res.Installed = inst.EVR()
	}
	var check func(pkgmgr.NEVRA) *api.BackupCompat
	if catalog.BackedUp[p.Name] {
		prog("checking backup tools (D15)", -1)
		if *rules == nil {
			r, err := h.Compat.Compat(ctx)
			if err != nil {
				return res, fmt.Errorf("compatibility rules: %w", err)
			}
			*rules = r
		}
		check = NewCompatChecker(h.Pkg, *rules)
	}
	for _, v := range vs {
		pv := api.PkgVersion{EVR: v.EVR(), Arch: v.Arch}
		if check != nil {
			pv.Backup = check(v)
		}
		res.Versions = append(res.Versions, pv)
	}
	return res, nil
}

func (PkgVersions) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// NewCompatChecker returns a function telling whether a server build has a backup tool.
// Tool repositories are queried once per checker.
func NewCompatChecker(pkg pkgmgr.Provider, rules []api.CompatRule) func(pkgmgr.NEVRA) *api.BackupCompat {
	type key struct{ repo, name string }
	type tools struct {
		builds []pkgmgr.NEVRA
		err    error
	}
	cache := map[key]tools{}
	ctx := context.Background()
	return func(server pkgmgr.NEVRA) *api.BackupCompat {
		r, ok := pkgmgr.CompatRule(rules, server.Name, server.Version)
		if !ok {
			return &api.BackupCompat{Reason: fmt.Sprintf("no pkg_compat rule for %s %s (dbactl compat set)", server.Name, server.Version)}
		}
		k := key{r.ToolRepo, r.ToolPackage}
		t, seen := cache[k]
		if !seen {
			t.builds, t.err = pkg.Versions(ctx, r.ToolRepo, r.ToolPackage)
			if inst, err := pkg.Installed(ctx, r.ToolPackage); err == nil && inst != nil {
				t.builds = append(t.builds, *inst)
			}
			cache[k] = t
		}
		if t.err != nil && len(t.builds) == 0 {
			return &api.BackupCompat{Reason: fmt.Sprintf("tool repository %s: %v", r.ToolRepo, t.err)}
		}
		c := pkgmgr.EvaluateCompat(r, server, t.builds)
		return &c
	}
}

package e2e

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// fakePkg is a package manager with fixed repositories: repo -> builds.
type fakePkg struct {
	mu        sync.Mutex
	repos     map[string][]pkgmgr.NEVRA
	installed map[string]pkgmgr.NEVRA
	calls     []string
}

func build(name, ver string) pkgmgr.NEVRA {
	return pkgmgr.NEVRA{Name: name, Epoch: "2", Version: ver, Release: "1.DBA", Arch: "x86_64"}
}

func (f *fakePkg) EnsureRepo(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "ensure "+id)
	return nil
}

func (f *fakePkg) Versions(_ context.Context, id, name string) ([]pkgmgr.NEVRA, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "versions "+id)
	var out []pkgmgr.NEVRA
	for _, n := range f.repos[id] {
		if n.Name == name {
			out = append(out, n)
		}
	}
	return out, nil
}

func (f *fakePkg) Install(_ context.Context, id string, pkgs ...pkgmgr.NEVRA) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range pkgs {
		f.calls = append(f.calls, "install "+id+" "+p.String())
		f.installed[p.Name] = p
	}
	return nil
}

func (f *fakePkg) Downgrade(ctx context.Context, id string, pkgs ...pkgmgr.NEVRA) error {
	return f.Install(ctx, id, pkgs...)
}

func (f *fakePkg) Installed(_ context.Context, name string) (*pkgmgr.NEVRA, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.installed[name]; ok {
		return &n, nil
	}
	return nil, nil
}

func pkgVersions(t *testing.T, e *env, host, repo string) (api.PkgVersionsResult, api.Job) {
	t.Helper()
	params, _ := json.Marshal(api.PkgVersionsParams{Repo: repo})
	j, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: host, Type: "pkg_versions", Params: params})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(e.ctx, 20*time.Second)
	defer cancel()
	d, err := e.op.WaitJob(ctx, j.ID, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	var res api.PkgVersionsResult
	if d.Job.State == api.JobSucceeded {
		if err := json.Unmarshal(d.Job.Result, &res); err != nil {
			t.Fatal(err)
		}
	}
	return res, d.Job
}

func TestPkgVersionsAndCompat(t *testing.T) {
	e := startController(t)
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"mysql84":          {build("mysql", "8.4.12"), build("mysql", "8.4.13"), build("mysql", "8.4.14")},
			"mysqlsh":          {build("mysql-shell", "8.4.13")},
			"mongodb90":        {build("mongodb", "9.0.1")},
			"mongodb-tools100": {build("mongodb-tools", "100.14.0")},
			"node-exporter1":   {build("node-exporter", "1.13.1")},
		},
		installed: map[string]pkgmgr.NEVRA{"mysql": build("mysql", "8.4.12")},
	}
	e.startAgentWith(t, "db-pkg", api.EnvProd, fake)

	// mysql: the seeded rule needs mysql-shell >= server; 8.4.14 has no Shell yet
	res, j := pkgVersions(t, e, "db-pkg", "mysql84")
	if j.State != api.JobSucceeded {
		t.Fatalf("pkg_versions: %s %s", j.State, j.Message)
	}
	if res.Name != "mysql" || res.Installed != "2:8.4.12-1.DBA" || len(res.Versions) != 3 {
		t.Fatalf("result: %+v", res)
	}
	want := map[string]bool{"2:8.4.12-1.DBA": true, "2:8.4.13-1.DBA": true, "2:8.4.14-1.DBA": false}
	for _, v := range res.Versions {
		if v.Backup == nil || v.Backup.OK != want[v.EVR] {
			t.Errorf("%s backup: %+v", v.EVR, v.Backup)
		}
	}
	if b := res.Versions[2].Backup; !strings.Contains(b.Reason, "mysql-shell >= 8.4.14 from mysqlsh") {
		t.Errorf("reason: %q", b.Reason)
	}

	// mongodb: no rule yet, so blocked (D15); an admin adds one
	res, _ = pkgVersions(t, e, "db-pkg", "mongodb90")
	if b := res.Versions[0].Backup; b == nil || b.OK || !strings.Contains(b.Reason, "no pkg_compat rule") {
		t.Fatalf("mongodb without rule: %+v", b)
	}
	rule := api.CompatRule{ServerPackage: "mongodb", Series: "9.0", ToolRepo: "mongodb-tools100",
		ToolPackage: "mongodb-tools", MinToolVersion: "100.14.0"}
	if _, err := e.op.PutCompat(e.ctx, rule); err != nil {
		t.Fatal(err)
	}
	res, _ = pkgVersions(t, e, "db-pkg", "mongodb90")
	if b := res.Versions[0].Backup; b == nil || !b.OK || b.Tool != "mongodb-tools-2:100.14.0-1.DBA" {
		t.Fatalf("mongodb with rule: %+v", b)
	}

	// exporters are not backed up: no BACKUP column
	res, _ = pkgVersions(t, e, "db-pkg", "node-exporter1")
	if res.Name != "node-exporter" || res.Versions[0].Backup != nil {
		t.Fatalf("node-exporter: %+v", res)
	}
	// pkg_versions changed nothing
	for _, c := range fake.calls {
		if !strings.HasPrefix(c, "versions ") {
			t.Fatalf("pkg_versions must only query: %v", fake.calls)
		}
	}

	// unknown repository without --name fails in precheck
	if _, j := pkgVersions(t, e, "db-pkg", "whatever0"); j.State != api.JobFailed || !strings.Contains(j.Message, "params.name is required") {
		t.Fatalf("unknown repo: %s %s", j.State, j.Message)
	}

	// rule validation and permissions
	bad := rule
	bad.ServerPackage = "node-exporter"
	if _, err := e.op.PutCompat(e.ctx, bad); !isStatus(err, 400) {
		t.Fatalf("non backed-up package: %v", err)
	}
	if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "tester", Env: api.EnvStg, Role: api.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.op.PutCompat(e.ctx, rule); !isStatus(err, 403) {
		t.Fatalf("not admin everywhere: %v", err)
	}
	if err := e.op.DeleteCompat(e.ctx, "mongodb", "9.0"); !isStatus(err, 403) {
		t.Fatalf("delete not admin everywhere: %v", err)
	}
	// a viewer may still list builds: pkg_versions is read-only
	if err := e.store.SetUserRole(e.ctx, api.UserRole{User: "tester", Env: api.EnvProd, Role: api.RoleViewer}); err != nil {
		t.Fatal(err)
	}
	if _, j := pkgVersions(t, e, "db-pkg", "mysql84"); j.State != api.JobSucceeded {
		t.Fatalf("viewer pkg_versions: %s %s", j.State, j.Message)
	}
	rules, err := e.op.ListCompat(e.ctx)
	if err != nil || len(rules) != 2 {
		t.Fatalf("list: %v %+v", err, rules)
	}
}

// Remove makes fakePkg a pkgjobs.Remover.
func (f *fakePkg) Remove(_ context.Context, names ...string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range names {
		f.calls = append(f.calls, "remove "+n)
		delete(f.installed, n)
	}
	return nil
}

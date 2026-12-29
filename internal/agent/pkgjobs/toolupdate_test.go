package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

type toolPkg struct {
	mu        sync.Mutex
	repos     map[string][]pkgmgr.NEVRA
	installed map[string]pkgmgr.NEVRA
	installs  []string
}

func (f *toolPkg) EnsureRepo(context.Context, string) error { return nil }
func (f *toolPkg) Versions(_ context.Context, repo, name string) ([]pkgmgr.NEVRA, error) {
	var out []pkgmgr.NEVRA
	for _, n := range f.repos[repo] {
		if n.Name == name {
			out = append(out, n)
		}
	}
	return out, nil
}
func (f *toolPkg) Install(_ context.Context, repo string, pkgs ...pkgmgr.NEVRA) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range pkgs {
		f.installs = append(f.installs, repo+" "+p.String())
		f.installed[p.Name] = p
	}
	return nil
}
func (f *toolPkg) Downgrade(ctx context.Context, repo string, pkgs ...pkgmgr.NEVRA) error {
	return f.Install(ctx, repo, pkgs...)
}
func (f *toolPkg) Installed(_ context.Context, name string) (*pkgmgr.NEVRA, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if n, ok := f.installed[name]; ok {
		return &n, nil
	}
	return nil, nil
}

type rules []api.CompatRule

func (r rules) Compat(context.Context) ([]api.CompatRule, error) { return r, nil }

func nv(name, ver string) pkgmgr.NEVRA {
	return pkgmgr.NEVRA{Name: name, Epoch: "2", Version: ver, Release: "1.DBA", Arch: "x86_64"}
}

// versionOut prints what each tool prints for --version, from what is installed.
func versionOut(f *toolPkg) pkgmgr.Runner {
	return func(_ context.Context, name string, _ ...string) ([]byte, error) {
		pkg := map[string]string{"mysqlsh": "mysql-shell", "mongodump": "mongodb-tools", "mongosh": "mongosh"}[name]
		n, _ := f.Installed(context.Background(), pkg)
		if n == nil {
			return nil, errors.New(name + ": not found")
		}
		return []byte(name + " Ver " + n.Version + " for Linux\nmore\n"), nil
	}
}

func toolJob(p string) api.Job {
	return api.Job{ID: "j1", Type: "tool_update", Params: json.RawMessage(p)}
}

func TestToolUpdate(t *testing.T) {
	newHost := func() (*toolPkg, ToolUpdate) {
		f := &toolPkg{
			repos: map[string][]pkgmgr.NEVRA{
				"mysqlsh":          {nv("mysql-shell", "8.4.4"), nv("mysql-shell", "8.4.6"), nv("mysql-shell", "9.1.0")},
				"mongodb-tools100": {nv("mongodb-tools", "100.10.0"), nv("mongodb-tools", "100.14.0")},
				"mongosh2":         {nv("mongosh", "2.3.1"), nv("mongosh", "2.5.0")},
			},
			installed: map[string]pkgmgr.NEVRA{"mysql": nv("mysql", "8.4.6"), "mysql-shell": nv("mysql-shell", "8.4.6")},
		}
		// the seeded rule: mysql-shell >= the server's x.y.z
		h := ToolUpdate{Pkg: f, Compat: rules{{ServerPackage: "mysql", Series: "*", ToolRepo: "mysqlsh", ToolPackage: "mysql-shell"}},
			Locks: map[string]*sync.Mutex{"mysql": {}, "mongodb": {}},
			VersionCmd: map[string][]string{"mysql-shell": {"mysqlsh", "--version"}, "mongodb-tools": {"mongodump", "--version"},
				"mongosh": {"mongosh", "--version"}}}
		h.Exec = versionOut(f)
		return f, h
	}
	ctx := context.Background()
	run := func(h ToolUpdate, params string) (api.ToolUpdateResult, error) {
		var res api.ToolUpdateResult
		if err := h.Precheck(ctx, toolJob(params), func(string, float64) {}); err != nil {
			return res, err
		}
		b, err := h.Run(ctx, toolJob(params), func(string, float64) {})
		if err == nil {
			err = json.Unmarshal(b, &res)
		}
		return res, err
	}

	// all installed tools to the newest: only mysql-shell is here
	f, h := newHost()
	res, err := run(h, `{}`)
	if err != nil || len(res.Tools) != 1 || res.Tools[0].To != "2:9.1.0-1.DBA" || !res.Tools[0].Changed ||
		!strings.Contains(res.Tools[0].Reported, "9.1.0") {
		t.Fatalf("all tools: %v %+v", err, res)
	}
	if strings.Join(f.installs, ",") != "mysqlsh mysql-shell-2:9.1.0-1.DBA.x86_64" {
		t.Fatalf("installs: %v", f.installs)
	}
	// again: nothing to change
	if res, err = run(h, `{}`); err != nil || res.Tools[0].Changed || len(f.installs) != 1 {
		t.Fatalf("second run: %v %+v %v", err, res, f.installs)
	}

	// an exact version, a downgrade only when allowed, never below the server (D15)
	f, h = newHost()
	if _, err := run(h, `{"tool":"mysql-shell","version":"8.4.4","allow_downgrade":true}`); err == nil || !strings.Contains(err.Error(), "D15") {
		t.Fatalf("below the server: %v", err)
	}
	f.installed["mysql-shell"] = nv("mysql-shell", "9.1.0")
	if _, err := run(h, `{"tool":"mysql-shell","version":"8.4.6"}`); err == nil || !strings.Contains(err.Error(), "allow_downgrade") {
		t.Fatalf("downgrade without allow: %v", err)
	}
	if res, err := run(h, `{"tool":"mysql-shell","version":"8.4.6","allow_downgrade":true}`); err != nil || res.Tools[0].To != "2:8.4.6-1.DBA" {
		t.Fatalf("allowed downgrade: %v %+v", err, res)
	}
	// updating everything never goes back
	f.installed["mysql-shell"] = nv("mysql-shell", "9.2.0")
	if res, err := run(h, `{}`); err != nil || len(res.Tools) != 0 {
		t.Fatalf("all tools with a newer installed build: %v %+v", err, res)
	}

	// MongoDB host: both tools; mongosh has no rule and is not a backup tool
	f, h = newHost()
	f.installed = map[string]pkgmgr.NEVRA{"mongodb": nv("mongodb", "8.0.4"), "mongodb-tools": nv("mongodb-tools", "100.10.0"), "mongosh": nv("mongosh", "2.3.1")}
	h.Compat = rules{{ServerPackage: "mongodb", Series: "8.0", ToolRepo: "mongodb-tools100", ToolPackage: "mongodb-tools", MinToolVersion: "100.9.0"}}
	res, err = run(h, `{}`)
	if err != nil || len(res.Tools) != 2 || res.Tools[0].To != "2:100.14.0-1.DBA" || res.Tools[1].To != "2:2.5.0-1.DBA" {
		t.Fatalf("mongodb tools: %v %+v", err, res)
	}

	// errors that name the problem
	_, h = newHost()
	for params, want := range map[string]string{
		`{"tool":"mongosh"}`:                       "not installed",
		`{"tool":"mysqlsh"}`:                       "unknown tool",
		`{"version":"8.4.6"}`:                      "version needs a tool",
		`{"tool":"mysql-shell","version":"7.0.0"}`: "is not in mysqlsh",
	} {
		if _, err := run(h, params); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", params, err, want)
		}
	}

	// a tool that does not report the new version fails the job
	f, h = newHost()
	h.Exec = func(context.Context, string, ...string) ([]byte, error) { return []byte("mysqlsh Ver 8.4.6"), nil }
	if _, err := run(h, `{}`); err == nil || !strings.Contains(err.Error(), "reports") {
		t.Fatalf("stale binary: %v", err)
	}
	_ = f
}

// TestReportsVersion: the version line is found past noise, a hotfix matches its x.y.z.
func TestReportsVersion(t *testing.T) {
	const sh = "Cannot set LC_ALL to locale en_US.UTF-8: No such file or directory\n" +
		"mysqlsh   Ver 26.10.0 for Linux on x86_64 - for MySQL 26.10.0 (MySQL Community Server (GPL))\n"
	for _, c := range []struct {
		out, want string
		ok        bool
		line      string
	}{
		{sh, "26.10.0.1", true, "mysqlsh   Ver 26.10.0 for"},
		{sh, "26.10.0", true, "mysqlsh   Ver 26.10.0 for"},
		{sh, "26.10.1", false, "mysqlsh   Ver 26.10.0 for"},
		{"mysqlsh Ver 8.4.13 for Linux", "8.4.1", false, "mysqlsh Ver 8.4.13"},
		{"2.14.3\n", "2.14.3", true, "2.14.3"},
		{"mongodump version: 100.20.1\ngit version: abc\n", "100.20.1", true, "mongodump version: 100.20.1"},
		{"oops\n", "1.0.0", false, "oops"},
	} {
		line, ok := reportsVersion(c.out, c.want)
		if ok != c.ok || !strings.HasPrefix(line, c.line) {
			t.Errorf("%q want %s: %q %v", c.out, c.want, line, ok)
		}
	}
}

// TestToolUpdateWaitsForBackup: a backup tool is not replaced while the instance is held.
func TestToolUpdateWaitsForBackup(t *testing.T) {
	f := &toolPkg{
		repos:     map[string][]pkgmgr.NEVRA{"mysqlsh": {nv("mysql-shell", "9.1.0")}},
		installed: map[string]pkgmgr.NEVRA{"mysql": nv("mysql", "8.4.6"), "mysql-shell": nv("mysql-shell", "8.4.6")},
	}
	lock := &sync.Mutex{}
	h := ToolUpdate{Pkg: f, Locks: map[string]*sync.Mutex{"mysql": lock}}
	lock.Lock() // a backup is running
	done := make(chan error, 1)
	go func() {
		_, err := h.Run(context.Background(), toolJob(`{"tool":"mysql-shell"}`), func(string, float64) {})
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	f.mu.Lock()
	n := len(f.installs)
	f.mu.Unlock()
	if n != 0 {
		t.Fatal("installed while the instance was held")
	}
	lock.Unlock()
	select {
	case err := <-done:
		if err != nil || len(f.installs) != 1 {
			t.Fatalf("after the backup: %v %v", err, f.installs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not continue after the lock was released")
	}
}

// TestXtrabackupToolRepo: percona-xtrabackup comes from the MySQL major's repository; one left
// on the old major after a MySQL major upgrade moves its repository on update.
func TestXtrabackupToolRepo(t *testing.T) {
	ctx := context.Background()
	f := &agentPkg{toolPkg: toolPkg{
		repos: map[string][]pkgmgr.NEVRA{
			"xtrabackup84": {nv("percona-xtrabackup", "8.4.0.7"), nv("percona-xtrabackup", "8.4.0.8")},
			"xtrabackup97": {nv("percona-xtrabackup", "9.7.2.3")},
		},
		installed: map[string]pkgmgr.NEVRA{"mysql": nv("mysql", "8.4.6")},
	}}
	run := func(h ToolUpdate, params string) error {
		if err := h.Precheck(ctx, toolJob(params), func(string, float64) {}); err != nil {
			return err
		}
		_, err := h.Run(ctx, toolJob(params), func(string, float64) {})
		return err
	}
	install := ToolUpdate{Pkg: f, Install: true}
	if err := run(install, `{"tool":"percona-xtrabackup"}`); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.installs, ",") != "xtrabackup84 percona-xtrabackup-2:8.4.0.8-1.DBA.x86_64" || len(f.switches) != 0 {
		t.Fatalf("install on MySQL 8.4: %v %v", f.installs, f.switches)
	}
	// MySQL went to 9.7: updating XtraBackup switches xtrabackup84 → xtrabackup97
	f.installed["mysql"] = nv("mysql", "9.7.1")
	if err := run(ToolUpdate{Pkg: f}, `{"tool":"percona-xtrabackup"}`); err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.switches, ",") != "xtrabackup84>xtrabackup97" || f.installs[len(f.installs)-1] != "xtrabackup97 percona-xtrabackup-2:9.7.2.3-1.DBA.x86_64" {
		t.Fatalf("update after the MySQL major: %v %v", f.switches, f.installs)
	}
}

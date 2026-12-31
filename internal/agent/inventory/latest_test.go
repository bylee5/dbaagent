package inventory

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

type fakePkg struct {
	installed map[string]*pkgmgr.NEVRA
	versions  map[string][]pkgmgr.NEVRA // repo → builds
	fail      bool
	calls     int
}

func (f *fakePkg) EnsureRepo(context.Context, string) error { return nil }
func (f *fakePkg) Versions(_ context.Context, repo, name string) ([]pkgmgr.NEVRA, error) {
	f.calls++
	if f.fail {
		return nil, errors.New("repository unreachable")
	}
	return f.versions[repo], nil
}
func (f *fakePkg) Install(context.Context, string, ...pkgmgr.NEVRA) error   { return nil }
func (f *fakePkg) Downgrade(context.Context, string, ...pkgmgr.NEVRA) error { return nil }
func (f *fakePkg) Installed(_ context.Context, name string) (*pkgmgr.NEVRA, error) {
	return f.installed[name], nil
}

func nevra(name, ver string) pkgmgr.NEVRA {
	return pkgmgr.NEVRA{Name: name, Epoch: "2", Version: ver, Release: "1.DBA", Arch: "x86_64"}
}

func TestRepoOf(t *testing.T) {
	for _, c := range []struct{ name, ver, want string }{
		{"mysql", "8.4.4", "mysql84"}, {"mysql", "26.10.0", "mysql2610"}, {"mongodb", "8.0.4", "mongodb80"},
		{"dba-agent", "0.1.1", "dba-agent1"}, {"mysql-shell", "8.4.4", "mysqlsh"}, {"mongosh", "2.3.1", "mongosh2"}, {"node-exporter", "1.8.0", "node-exporter1"}, {"mysqld-exporter", "0.16.0", "mysqld-exporter0"}, {"unknown", "1.0", ""}, {"mysql", "8", ""},
	} {
		if got := RepoOf(c.name, nevra(c.name, c.ver)); got != c.want {
			t.Errorf("RepoOf(%s %s) = %q, want %q", c.name, c.ver, got, c.want)
		}
	}
}

func TestLatestCachesAndRetries(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	f := &fakePkg{
		installed: map[string]*pkgmgr.NEVRA{"mysql": ptr(nevra("mysql", "8.4.4")), "dba-agent": ptr(nevra("dba-agent", "0.1.1")),
			"mysql-shell": ptr(nevra("mysql-shell", "8.4.4"))},
		versions: map[string][]pkgmgr.NEVRA{
			"mysql84":    {nevra("mysql", "8.4.3"), nevra("mysql", "8.4.10"), nevra("mysql", "8.4.5")},
			"dba-agent1": {nevra("dba-agent", "0.1.1"), nevra("dba-agent", "0.2.0")},
			"mysqlsh":    {nevra("mysql-shell", "9.1.0")},
			// not installed: reported as available (node-exporter on every host, mysqld-exporter
			// with mysql); mongodb's tools are not looked up without mongodb
			"node-exporter1":   {nevra("node-exporter", "1.9.1")},
			"mysqld-exporter0": {nevra("mysqld-exporter", "0.21.0")},
		},
	}
	l := &Latest{Pkg: f, Now: func() time.Time { return now }}
	c := Collector{Pkg: f, Latest: l, GOOS: "linux"}
	latest := func(inv api.Inventory) map[string]string {
		out := map[string]string{}
		for _, p := range inv.Packages {
			out[p.Name] = p.Latest
		}
		return out
	}

	inv := c.Collect(context.Background())
	got := latest(inv)
	if got["mysql"] != "2:8.4.10-1.DBA" || got["dba-agent"] != "2:0.2.0-1.DBA" || got["mysql-shell"] != "2:9.1.0-1.DBA" {
		t.Fatalf("latest = %v", got)
	}
	want := []api.AvailablePackage{{Name: "node-exporter", Repo: "node-exporter1", Latest: "2:1.9.1-1.DBA", Versions: []string{"2:1.9.1-1.DBA"}, VersionsAt: now},
		{Name: "mysqld-exporter", Repo: "mysqld-exporter0", Latest: "2:0.21.0-1.DBA", Versions: []string{"2:0.21.0-1.DBA"}, VersionsAt: now}}
	if !reflect.DeepEqual(inv.Available, want) {
		t.Fatalf("available = %+v, want %+v", inv.Available, want)
	}
	for _, p := range inv.Packages {
		if p.Name == "mysql" && (!reflect.DeepEqual(p.Versions, []string{"2:8.4.3-1.DBA", "2:8.4.5-1.DBA", "2:8.4.10-1.DBA"}) || !p.VersionsAt.Equal(now)) {
			t.Fatalf("mysql versions = %v at %v, want oldest first", p.Versions, p.VersionsAt)
		}
	}
	if f.calls != 11 {
		t.Fatalf("calls = %d, want 11 (mysql, dba-agent, mysql-shell, percona-xtrabackup, pt-binlog-backfill, mysqltop, node-exporter, mysqld-exporter, datadog-agent, aws-cli-v2, amazon-cloudwatch-agent)", f.calls)
	}

	// within 6 hours: from memory, even when the repository is gone
	f.fail = true
	now = now.Add(5 * time.Hour)
	if got := latest(c.Collect(context.Background())); got["mysql"] != "2:8.4.10-1.DBA" || f.calls != 11 {
		t.Fatalf("cached: latest = %v, calls = %d", got, f.calls)
	}
	// after 6 hours it asks again; a failure keeps the old answer and retries in 30 minutes
	now = now.Add(2 * time.Hour)
	if got := latest(c.Collect(context.Background())); got["mysql"] != "2:8.4.10-1.DBA" || f.calls != 22 {
		t.Fatalf("failed refresh: latest = %v, calls = %d", got, f.calls)
	}
	now = now.Add(10 * time.Minute)
	c.Collect(context.Background())
	if f.calls != 22 {
		t.Fatalf("asked again before the retry: calls = %d", f.calls)
	}
	f.fail = false
	f.versions["mysql84"] = append(f.versions["mysql84"], nevra("mysql", "8.4.11"))
	now = now.Add(25 * time.Minute)
	if got := latest(c.Collect(context.Background())); got["mysql"] != "2:8.4.11-1.DBA" || f.calls != 33 {
		t.Fatalf("after retry: latest = %v, calls = %d", got, f.calls)
	}
}

func ptr[T any](v T) *T { return &v }

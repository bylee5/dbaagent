package configwatch

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

func writeFile(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogTargets(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root+"/etc/datadog-agent/datadog.yaml", "api_key: k\n")
	writeFile(t, root+"/etc/datadog-agent/conf.d/mysql.d/conf.yaml", "instances: []\n")
	writeFile(t, root+"/etc/datadog-agent/conf.d/top.yaml", "a: 1\n")
	writeFile(t, root+"/etc/datadog-agent/conf.d/mysql.d/conf.yaml.example", "no\n")
	writeFile(t, root+"/etc/my.cnf.d/a.cnf", "[x]\n")
	writeFile(t, root+"/etc/my.cnf.d/b.cnf", "[y]\n")
	pol := api.ConfPolicy{ExtraPaths: []string{"/etc/my.cnf.d/*.cnf", "/home/x/.my.cnf", "/etc/dba-agent/secrets/mysql.cnf"}, ExtraKeys: []string{"dsn"}}
	c := Catalog{Root: root, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Policy: func() api.ConfPolicy { return pol },
		Installed: func(_ context.Context, p string) bool { return p == "datadog-agent" || p == "mysql" }}
	got := map[string]File{}
	for _, f := range c.Targets(context.Background()) {
		got[strings.TrimPrefix(filepath.ToSlash(f.Path), filepath.ToSlash(root))] = f
	}
	want := []string{"/etc/datadog-agent/datadog.yaml", "/etc/datadog-agent/conf.d/mysql.d/conf.yaml", "/etc/datadog-agent/conf.d/top.yaml",
		"/etc/my.cnf.d/a.cnf", "/etc/my.cnf.d/b.cnf"}
	if len(got) != len(want) {
		t.Fatalf("targets %v", got)
	}
	for _, p := range want {
		if _, ok := got[p]; !ok {
			t.Fatalf("%s missing from %v", p, got)
		}
	}
	if f := got["/etc/my.cnf.d/a.cnf"]; f.Package != catalog.ExtraPackage || f.Format != catalog.FormatINI || f.Engine != "" {
		t.Fatalf("extra %+v", f)
	}
	dd := got["/etc/datadog-agent/datadog.yaml"]
	if dd.Package != "datadog-agent" || !contains(dd.Secrets, "api_key") || !contains(dd.Secrets, "dsn") {
		t.Fatalf("datadog %+v", dd)
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

func TestPackagesHoldAndRemoval(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	dir := filepath.Dir(f.path)
	env := filepath.Join(dir, "mysqld-exporter.env")
	writeFile(t, env, "DATA_SOURCE_PASSWORD=x\nOPTS=--a\n")
	installed := true
	f.w.Targets = func(context.Context) []File {
		if !installed {
			return nil
		}
		return []File{{Package: "mysqld-exporter", Path: env, Format: catalog.FormatEnv, Secrets: catalog.DefaultSecrets}}
	}
	f.write(t, "[mysqld]\nport=3306\n")
	f.w.CheckAll(ctx)
	if len(f.reports) != 2 {
		t.Fatalf("reports %+v", f.reports)
	}
	var ex api.ConfigChange
	for _, r := range f.reports {
		if r.Path == env {
			ex = r
		}
	}
	if ex.Package != "mysqld-exporter" || ex.Engine != "" || ex.Format != "env" || ex.Change != api.ConfigInitial ||
		!strings.HasPrefix(ex.NewKey, "backups/stg/db1/conf/mysqld-exporter/") {
		t.Fatalf("exporter %+v", ex)
	}
	if s := f.snapshot(t, ex.NewKey); strings.Contains(s.Content, "=x") || s.Package != "mysqld-exporter" || s.Format != "env" {
		t.Fatalf("copy %+v", s)
	}
	// the engine file keeps its old place and form
	if s := f.snapshot(t, prefix+"current.json"); s.Package != "" || s.Engine != "mysql" {
		t.Fatalf("engine copy %+v", s)
	}

	// a job holding the exporter package owns its change; the engine file is not checked
	release := f.w.Hold(ctx, "mysqld-exporter", "j-9")
	writeFile(t, env, "DATA_SOURCE_PASSWORD=x\nOPTS=--b\n")
	f.now = f.now.Add(time.Minute)
	release()
	last := f.reports[len(f.reports)-1]
	if last.Path != env || last.JobID != "j-9" || last.Change != api.ConfigModified || len(f.reports) != 3 {
		t.Fatalf("held %+v", f.reports)
	}

	// the package goes with its files: deleted
	installed = false
	if err := os.Remove(env); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	f.w.CheckAll(ctx)
	if last := f.reports[len(f.reports)-1]; last.Path != env || last.Change != api.ConfigDeleted || last.Package != "mysqld-exporter" {
		t.Fatalf("removed %+v", f.reports)
	}
	n := len(f.reports)
	f.w.CheckAll(ctx)
	if len(f.reports) != n {
		t.Fatal("deleted reported twice")
	}

	// manual conf backups copy every watched file
	installed = true
	writeFile(t, env, "OPTS=--c\n")
	cs, err := f.w.Snapshots(ctx, nil, api.ConfManual, "cb-1")
	if err != nil || len(cs) != 2 {
		t.Fatalf("snapshots %+v %v", cs, err)
	}
	refs := f.w.Refs(ctx, []string{"mysql", "mysqld-exporter"})
	if len(refs) != 2 || refs[0].Package == refs[1].Package {
		t.Fatalf("refs %+v", refs)
	}
}

func TestStateMovesToPaths(t *testing.T) {
	f := setup(t)
	state := filepath.Join(filepath.Dir(f.path), "config-watch.json")
	f.write(t, "[mysqld]\nport=3306\n")
	r := f.check(t)
	// a state file of an older agent: keyed by engine
	raw, _ := os.ReadFile(state)
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	old, _ := json.Marshal(map[string]json.RawMessage{"mysql": m[f.path]})
	if err := os.WriteFile(state, old, 0o600); err != nil {
		t.Fatal(err)
	}
	w := f.watcher(f.s3.Store(t, "b"), state)
	n := len(f.reports)
	got, err := w.Check(context.Background(), "mysql")
	if err != nil || got != r || len(f.reports) != n {
		t.Fatalf("after the move %+v %v, reports %d→%d", got, err, n, len(f.reports))
	}
}

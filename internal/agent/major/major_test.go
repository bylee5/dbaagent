package major

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// fakePkg is a package manager with repositories, an installed set and a configured repository
// per family.
type fakePkg struct {
	repos     map[string][]pkgmgr.NEVRA // repo -> builds
	installed map[string]pkgmgr.NEVRA
	conf      map[string]string // family -> configured repo
	failIn    string            // Install from this repo fails
	log       []string
}

func build(name, ver string) pkgmgr.NEVRA {
	return pkgmgr.NEVRA{Name: name, Epoch: "2", Version: ver, Release: "1.DBA", Arch: "x86_64"}
}

func (f *fakePkg) EnsureRepo(context.Context, string) error { return nil }
func (f *fakePkg) Versions(_ context.Context, repo, name string) ([]pkgmgr.NEVRA, error) {
	var out []pkgmgr.NEVRA
	for _, b := range f.repos[repo] {
		if b.Name == name {
			out = append(out, b)
		}
	}
	return out, nil
}
func (f *fakePkg) Install(_ context.Context, repo string, pkgs ...pkgmgr.NEVRA) error {
	f.log = append(f.log, "install "+repo+" "+pkgs[0].String())
	if repo == f.failIn {
		return errors.New("dnf failed")
	}
	for _, p := range pkgs {
		f.installed[p.Name] = p
	}
	return nil
}
func (f *fakePkg) Downgrade(ctx context.Context, repo string, pkgs ...pkgmgr.NEVRA) error {
	return f.Install(ctx, repo, pkgs...)
}
func (f *fakePkg) Installed(_ context.Context, name string) (*pkgmgr.NEVRA, error) {
	if b, ok := f.installed[name]; ok {
		return &b, nil
	}
	return nil, nil
}
func (f *fakePkg) Remove(_ context.Context, names ...string) error {
	for _, n := range names {
		f.log = append(f.log, "remove "+n)
		delete(f.installed, n)
	}
	return nil
}
func (f *fakePkg) SwitchRepo(_ context.Context, from, to string) (pkgmgr.Switch, error) {
	fam := strings.TrimRight(to, "0123456789")
	f.log = append(f.log, "switch "+from+" "+to)
	f.conf[fam] = to
	return pkgmgr.Switch{
		Undo: func() error { f.log = append(f.log, "undo "+to); f.conf[fam] = from; return nil },
		Done: func() { f.log = append(f.log, "done "+from) },
	}, nil
}

type fakeSys struct {
	active map[string]bool
	fail   map[string]bool // starting fails
	log    []string
}

func (s *fakeSys) Available() error                                       { return nil }
func (s *fakeSys) Launch(context.Context, string, string, []string) error { return nil }
func (s *fakeSys) UnitState(context.Context, string) (bool, bool, error)  { return false, false, nil }
func (s *fakeSys) UnitLog(context.Context, string) string                 { return "" }
func (s *fakeSys) RestartAgent(context.Context) error                     { return nil }
func (s *fakeSys) EnableNow(ctx context.Context, u string) error          { return s.Control(ctx, "start", u) }
func (s *fakeSys) DisableNow(ctx context.Context, u string) error         { return s.Control(ctx, "stop", u) }
func (s *fakeSys) UnitStatus(_ context.Context, u string) (bool, bool)    { return s.active[u], true }
func (s *fakeSys) Control(_ context.Context, action, u string) error {
	s.log = append(s.log, action+" "+u)
	switch action {
	case "stop":
		s.active[u] = false
	case "start", "restart":
		if s.fail[u] {
			return errors.New("start failed")
		}
		s.active[u] = true
	}
	return nil
}

// fakeEngine records what the handler asked of it.
type fakeEngine struct {
	block   string
	restore bool
	err     error
	got     *Target
}

func (e *fakeEngine) MajorCheck(_ context.Context, t Target, add Add) {
	if e.block != "" {
		add(api.FindingBlock, "config", e.block)
	} else {
		add(api.FindingOK, "config", "fine")
	}
}
func (e *fakeEngine) MajorUpgrade(_ context.Context, t Target, _ jobrunner.Progress) (bool, error) {
	e.got = &t
	return e.restore, e.err
}

func job(id string, p api.MajorParams) api.Job {
	b, _ := json.Marshal(p)
	return api.Job{ID: id, Params: b}
}

func nop(string, float64) {}

func newHandler(t *testing.T) (Handler, *fakePkg, *fakeSys, *fakeEngine) {
	pm := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"mysql84": {build("mysql", "8.4.13")}, "mysql97": {build("mysql", "9.7.0"), build("mysql", "9.7.1")},
			"mysql2610": {build("mysql", "26.10.0")},
			"mongosh2":  {build("mongosh", "2.14.0")}, "mongosh3": {build("mongosh", "3.0.1")},
			"node-exporter1": {build("node-exporter", "1.9.1")}, "node-exporter2": {build("node-exporter", "2.0.0")},
		},
		installed: map[string]pkgmgr.NEVRA{"mysql": build("mysql", "8.4.13"), "mongosh": build("mongosh", "2.14.0"),
			"node-exporter": build("node-exporter", "1.9.1")},
		conf: map[string]string{},
	}
	sys := &fakeSys{active: map[string]bool{"node_exporter.service": true}, fail: map[string]bool{}}
	eng := &fakeEngine{}
	h := Handler{Pkg: pm, Sys: sys, Engines: map[string]Engine{"mysql": eng}, TmpDir: t.TempDir(),
		FreeBytes: func(string) (uint64, error) { return 10 << 30, nil }}
	return h, pm, sys, eng
}

func result(t *testing.T, raw json.RawMessage) api.MajorResult {
	t.Helper()
	var r api.MajorResult
	if err := json.Unmarshal(raw, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestUpgradeCheck(t *testing.T) {
	ctx := context.Background()
	h, pm, _, eng := newHandler(t)
	h.Check = true
	// a good path: ok, nothing installed
	raw, err := h.Run(ctx, job("j1", api.MajorParams{Program: "mysql", Repo: "mysql97"}), nop)
	if err != nil {
		t.Fatal(err)
	}
	r := result(t, raw)
	if !r.OK || r.From != "2:8.4.13-1.DBA" || r.To != "2:9.7.1-1.DBA" || r.FromRepo != "mysql84" || len(pm.log) != 0 {
		t.Fatalf("%+v %v", r, pm.log)
	}
	// two majors at once: blocked by the path, the check still succeeds
	raw, err = h.Run(ctx, job("j2", api.MajorParams{Program: "mysql", Repo: "mysql2610"}), nop)
	if err != nil || result(t, raw).OK || result(t, raw).Findings[0].Code != "path" {
		t.Fatalf("path: %s %v", raw, err)
	}
	// the engine's own finding
	eng.block = "unknown variable 'query_cache_size'"
	raw, _ = h.Run(ctx, job("j3", api.MajorParams{Program: "mysql", Repo: "mysql97", Version: "9.7.0"}), nop)
	if r := result(t, raw); r.OK || r.To != "2:9.7.0-1.DBA" {
		t.Fatalf("engine block: %+v", r)
	}
	// low disk
	eng.block = ""
	h.FreeBytes = func(string) (uint64, error) { return 1 << 20, nil }
	raw, _ = h.Run(ctx, job("j4", api.MajorParams{Program: "mysql", Repo: "mysql97"}), nop)
	if result(t, raw).OK {
		t.Fatal("disk")
	}
	// dba-agent is not supported, a missing version is a block
	if err := h.Precheck(ctx, job("j5", api.MajorParams{Program: "dba-agent", Repo: "dba-agent2"}), nop); err == nil {
		t.Fatal("dba-agent")
	}
	h.FreeBytes = nil
	raw, _ = h.Run(ctx, job("j6", api.MajorParams{Program: "mongosh", Repo: "mongosh3", Version: "3.9.9"}), nop)
	if r := result(t, raw); r.OK || r.Findings[len(r.Findings)-1].Code != "target" {
		t.Fatalf("missing version: %+v", r)
	}
}

func TestMajorUpgradeEngine(t *testing.T) {
	ctx := context.Background()
	h, pm, _, eng := newHandler(t)
	j := job("j1", api.MajorParams{Program: "mysql", Repo: "mysql97"})
	// blocked checks: PRECHECK fails, the engine is not called
	eng.block = "bad option"
	if err := h.Precheck(ctx, j, nop); err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("precheck: %v", err)
	}
	eng.block = ""
	if err := h.Precheck(ctx, j, nop); err != nil {
		t.Fatal(err)
	}
	raw, err := h.Run(ctx, j, nop)
	if err != nil || !result(t, raw).Changed || eng.got == nil || eng.got.ToRepo != "mysql97" || eng.got.To.Version != "9.7.1" {
		t.Fatalf("run: %s %v %+v", raw, err, eng.got)
	}
	// a failure after the data changed asks for a restore
	eng.err, eng.restore = errors.New("mysqld 9.7.1 does not start"), true
	raw, err = h.Run(ctx, j, nop)
	if err == nil || !strings.Contains(err.Error(), "restore from the backup") || !result(t, raw).Restore {
		t.Fatalf("restore: %s %v", raw, err)
	}
	// postcheck wants the target repository's build
	if err := h.Postcheck(ctx, j, nop); err == nil {
		t.Fatal("postcheck with 8.4 installed")
	}
	pm.installed["mysql"] = build("mysql", "9.7.1")
	if err := h.Postcheck(ctx, j, nop); err != nil {
		t.Fatal(err)
	}
}

func TestMajorUpgradeToolAndExporter(t *testing.T) {
	ctx := context.Background()
	h, pm, sys, _ := newHandler(t)
	// a tool: switch, install, done
	raw, err := h.Run(ctx, job("j1", api.MajorParams{Program: "mongosh", Repo: "mongosh3"}), nop)
	if err != nil || !result(t, raw).Changed || pm.installed["mongosh"].Version != "3.0.1" {
		t.Fatalf("tool: %s %v", raw, err)
	}
	if strings.Join(pm.log, ";") != "switch mongosh2 mongosh3;install mongosh3 mongosh-2:3.0.1-1.DBA.x86_64;done mongosh2" {
		t.Fatalf("tool log: %v", pm.log)
	}
	// an exporter that does not come up: back to the old repository and build, running
	pm.log, sys.log = nil, nil
	sys.fail["node_exporter.service"] = true
	_, err = h.Run(ctx, job("j2", api.MajorParams{Program: "node_exporter", Repo: "node-exporter2"}), nop)
	if err == nil || pm.installed["node-exporter"].Version != "1.9.1" || pm.conf["node-exporter"] != "node-exporter1" {
		t.Fatalf("exporter rollback: %v %v %v", err, pm.installed["node-exporter"], pm.conf)
	}
	if !strings.Contains(strings.Join(pm.log, ";"), "undo node-exporter2;install node-exporter1") {
		t.Fatalf("exporter log: %v", pm.log)
	}
	// it starts: upgraded and running
	sys.fail["node_exporter.service"] = false
	sys.active["node_exporter.service"] = true // it was left stopped by the failed starts
	pm.log = nil
	if _, err := h.Run(ctx, job("j3", api.MajorParams{Program: "node_exporter", Repo: "node-exporter2"}), nop); err != nil ||
		pm.installed["node-exporter"].Version != "2.0.0" || !sys.active["node_exporter.service"] {
		t.Fatalf("exporter: %v", err)
	}
	// a failed install puts the repository back and leaves the old build
	pm.installed["mongosh"], pm.failIn, pm.log = build("mongosh", "2.14.0"), "mongosh3", nil
	if _, err := h.Run(ctx, job("j4", api.MajorParams{Program: "mongosh", Repo: "mongosh3"}), nop); err == nil ||
		pm.installed["mongosh"].Version != "2.14.0" || pm.conf["mongosh"] != "mongosh2" {
		t.Fatalf("failed install: %v %v", err, pm.log)
	}
}

func TestReplace(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cnf := filepath.Join(dir, "my.cnf")
	if err := os.WriteFile(cnf, []byte("[mysqld]\nport=3306\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	pm := &fakePkg{repos: map[string][]pkgmgr.NEVRA{}, installed: map[string]pkgmgr.NEVRA{"mysql": build("mysql", "8.4.13")}, conf: map[string]string{}}
	tg := Target{Package: "mysql", From: build("mysql", "8.4.13"), To: build("mysql", "9.7.1"), FromRepo: "mysql84", ToRepo: "mysql97", Dir: filepath.Join(dir, "job")}
	// the package's removal deletes the file and the new package writes its defaults
	pm2 := &removingPkg{fakePkg: pm, file: cnf}
	sw, err := Replace(ctx, pm2, tg, []string{cnf, filepath.Join(dir, "absent.cnf")}, nop)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(cnf); string(b) != "[mysqld]\nport=3306\n" {
		t.Fatalf("my.cnf: %q", b)
	}
	if b, _ := os.ReadFile(cnf + ".rpmnew"); string(b) != "# 9.7 defaults\n" {
		t.Fatalf("rpmnew: %q", b)
	}
	if fi, _ := os.Stat(cnf); fi.Mode().Perm() != 0o640 && fi.Mode().Perm() != 0o666 { // windows has no 0640
		t.Fatalf("mode %v", fi.Mode())
	}
	if pm.installed["mysql"].Version != "9.7.1" || pm.conf["mysql"] != "mysql97" {
		t.Fatalf("installed %v %v", pm.installed, pm.conf)
	}
	// back: old repository and build, old file
	if err := sw.Back(ctx); err != nil {
		t.Fatal(err)
	}
	if pm.installed["mysql"].Version != "8.4.13" || pm.conf["mysql"] != "mysql84" {
		t.Fatalf("back %v %v", pm.installed, pm.conf)
	}
	if b, _ := os.ReadFile(cnf); string(b) != "[mysqld]\nport=3306\n" {
		t.Fatalf("my.cnf after back: %q", b)
	}
	// a failed install of the target reinstalls the old build
	pm.failIn = "mysql97"
	pm.log = nil
	if _, err := Replace(ctx, pm2, tg, []string{cnf}, nop); err == nil || pm.installed["mysql"].Version != "8.4.13" || pm.conf["mysql"] != "mysql84" {
		t.Fatalf("failed install: %v %v %v", err, pm.installed, pm.log)
	}
}

// removingPkg deletes the configuration file on remove and writes defaults on install, as rpm
// does with an unchanged %config file.
type removingPkg struct {
	*fakePkg
	file string
}

func (p *removingPkg) Remove(ctx context.Context, names ...string) error {
	_ = os.Remove(p.file)
	return p.fakePkg.Remove(ctx, names...)
}

func (p *removingPkg) Install(ctx context.Context, repo string, pkgs ...pkgmgr.NEVRA) error {
	if err := p.fakePkg.Install(ctx, repo, pkgs...); err != nil {
		return err
	}
	if repo == "mysql97" {
		return os.WriteFile(p.file, []byte("# 9.7 defaults\n"), 0o644)
	}
	return os.WriteFile(p.file, []byte("# 8.4 defaults\n"), 0o644)
}

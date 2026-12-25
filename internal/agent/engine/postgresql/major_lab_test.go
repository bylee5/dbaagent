package postgresql

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/major"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// The major upgrade lab test runs pg_upgrade --link between two real majors in the postgres:17
// image with PostgreSQL 16 copied in (docs/postgresql.md 15.3):
//
//	docker create --name pg16src postgres:16 && docker cp pg16src:/usr/lib/postgresql/16 ./pg16 && docker rm pg16src
//	docker run -d --name dbaagent-test-pgmajor --entrypoint sleep postgres:17 infinity
//	docker cp ./pg16 dbaagent-test-pgmajor:/usr/lib/postgresql/16
//	GOOS=linux go test -c -o pgtest ./internal/agent/engine/postgresql/
//	docker cp pgtest dbaagent-test-pgmajor:/pgtest
//	docker exec -e DBA_TEST_PG_MAJOR=/usr/lib/postgresql/16/bin,/usr/lib/postgresql/17/bin dbaagent-test-pgmajor /pgtest -test.run TestLabMajor -test.v

// labSwitchSys is labSys whose bin directory moves with the installed package.
type labSwitchSys struct{ *labSys }

// labMajorPkg is the installed major: Install of the target moves the service to its bin.
type labMajorPkg struct {
	pkgmgr.Provider
	mu       sync.Mutex
	version  string
	bins     map[string]string // major -> bin directory
	sys      *labSys
	removed  []string
	failNext bool
}

func (p *labMajorPkg) Versions(_ context.Context, _, name string) ([]pkgmgr.NEVRA, error) {
	return []pkgmgr.NEVRA{{Name: name, Version: p.version, Release: "1", Arch: "x86_64"}}, nil
}
func (p *labMajorPkg) Installed(_ context.Context, name string) (*pkgmgr.NEVRA, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return &pkgmgr.NEVRA{Name: name, Version: p.version, Release: "1", Arch: "x86_64"}, nil
}
func (p *labMajorPkg) Install(_ context.Context, _ string, pkgs ...pkgmgr.NEVRA) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failNext {
		p.failNext = false
		return fmt.Errorf("dnf: injected failure")
	}
	for _, n := range pkgs {
		p.version = n.Version
		p.sys.bin = p.bins[Major(n.Version)]
	}
	return nil
}
func (p *labMajorPkg) Remove(_ context.Context, names ...string) error {
	p.removed = append(p.removed, names...)
	return nil
}
func (p *labMajorPkg) SwitchRepo(context.Context, string, string) (pkgmgr.Switch, error) {
	return pkgmgr.Switch{Undo: func() error { return nil }, Done: func() {}}, nil
}

func pgVersion(t *testing.T, bin string) string {
	out, err := exec.Command(filepath.Join(bin, "postgres"), "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	v := strings.TrimSpace(strings.TrimPrefix(string(out), "postgres (PostgreSQL) "))
	if i := strings.IndexByte(v, ' '); i > 0 {
		v = v[:i]
	}
	return v
}

func TestLabMajor(t *testing.T) {
	env := os.Getenv("DBA_TEST_PG_MAJOR")
	oldBin, newBin, ok := strings.Cut(env, ",")
	if !ok {
		t.Skip("DBA_TEST_PG_MAJOR (old,new bin directories) not set: runs in the postgres container")
	}
	ctx := context.Background()
	root := "/opt/pgmajor"
	os.RemoveAll(root)
	os.MkdirAll(filepath.Join(root, "etc", "conf.d"), 0o755)
	etc := filepath.Join(root, "etc")
	datadir := "/var/lib/postgresql/majordata"
	for _, d := range []string{datadir, datadir + ".new", "/var/lib/postgresql/.dba-major"} {
		os.RemoveAll(d)
	}
	if olds, _ := filepath.Glob(datadir + ".old-*"); len(olds) > 0 {
		for _, d := range olds {
			os.RemoveAll(d)
		}
	}
	conf := filepath.Join(etc, "postgresql.conf")
	os.WriteFile(conf, []byte(fmt.Sprintf("data_directory = '%s'\nlisten_addresses = '127.0.0.1'\nport = 5432\n"+
		"unix_socket_directories = '/var/run/postgresql'\ninclude_dir = 'conf.d'\n", datadir)), 0o644)
	os.WriteFile(filepath.Join(etc, "pg_hba.conf"), []byte("local all all peer\nhost all all 127.0.0.1/32 scram-sha-256\n"), 0o644)
	os.MkdirAll("/var/run/postgresql", 0o775)
	exec.Command("chown", "postgres:postgres", "/var/run/postgresql").Run()
	expEnv := filepath.Join(etc, "postgres-exporter.env")
	os.WriteFile(expEnv, []byte("DATA_SOURCE_NAME=\"postgresql://exporter:CHANGE_ME@127.0.0.1:5432/postgres?sslmode=disable\"\n"), 0o640)
	tmp := filepath.Join(root, "tmp")
	os.MkdirAll(tmp, 0o700)

	from, to := pgVersion(t, oldBin), pgVersion(t, newBin)
	sys := &labSys{bin: oldBin, conf: conf, datadir: datadir}
	pkg := &labMajorPkg{version: from, bins: map[string]string{Major(from): oldBin, Major(to): newBin}, sys: sys}
	e := &Engine{Pkg: pkg, Sys: labSwitchSys{sys}, Escrow: &labEscrow{m: map[string][]string{}}, TmpDir: tmp, Lock: &sync.Mutex{},
		ProbeExporter: func(context.Context) error { return nil }, StartWait: 5 * time.Minute,
		Paths: Paths{Conf: conf, ConfDir: filepath.Join(etc, "conf.d"), Secrets: filepath.Join(root, "secrets", "postgresql.pgpass"),
			ExporterEnv: expEnv, BinDir: oldBin, Archive: "/var/lib/postgresql/wal_archive_major", OSUser: "postgres", Host: "127.0.0.1"}}
	prog := func(m string, f float64) { t.Logf("%3.0f%% %s", f*100, m) }
	defer func() { sys.pgctl(context.Background(), "stop", "-m", "immediate") }()

	// a managed server of the old major, with data
	b, _ := json.Marshal(api.InstallParams{Engine: api.EnginePostgreSQL, Repo: "postgresql" + Major(from), NoBinlog: true})
	ij := api.Job{ID: "install-major", Type: "install", Params: b}
	inst := Install{Engine: e}
	if err := inst.Precheck(ctx, ij, prog); err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Run(ctx, ij, prog); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Query(ctx, "CREATE DATABASE shop"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.psql(ctx, "5432", "shop", "CREATE TABLE t (id int primary key, v text); INSERT INTO t SELECT g, md5(g::text) FROM generate_series(1, 5000) g;"); err != nil {
		t.Fatal(err)
	}
	sysID := func() string {
		id, err := e.SystemID(ctx, datadir)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	oldID := sysID()

	analyzed := false
	h := MajorUp{Engine: e, Analyze: func(string, string) { analyzed = true }}
	target := func() major.Target {
		dir := filepath.Join(tmp, "major")
		os.MkdirAll(dir, 0o700)
		return major.Target{Program: api.EnginePostgreSQL, Package: ServerPackage,
			From:     pkgmgr.NEVRA{Name: ServerPackage, Version: from, Release: "1", Arch: "x86_64"},
			To:       pkgmgr.NEVRA{Name: ServerPackage, Version: to, Release: "1", Arch: "x86_64"},
			FromRepo: "postgresql" + Major(from), ToRepo: "postgresql" + Major(to), Dir: dir}
	}

	// checks: an extension other than plpgsql blocks
	findings := func() map[string]string {
		m := map[string]string{}
		h.MajorCheck(ctx, target(), func(level, code, msg string) {
			m[code] = level
			t.Logf("check %s %s: %s", level, code, msg)
		})
		return m
	}
	h.NewBin = func(context.Context, major.Target, string) (string, error) { return newBin, nil }
	if _, err := e.psql(ctx, "5432", "shop", "CREATE EXTENSION pg_trgm"); err != nil {
		t.Fatal(err)
	}
	if f := findings(); f["extensions"] != api.FindingBlock || f["replication"] != api.FindingOK || f["running"] != api.FindingOK {
		t.Fatalf("findings with pg_trgm: %v", f)
	}
	if _, err := e.psql(ctx, "5432", "shop", "DROP EXTENSION pg_trgm"); err != nil {
		t.Fatal(err)
	}
	for code, level := range findings() {
		if level == api.FindingBlock {
			t.Fatalf("block %s", code)
		}
	}

	// 1) the package swap fails after pg_upgrade --link: the old cluster comes back as it was
	pkg.failNext = true
	if restore, err := h.MajorUpgrade(ctx, target(), prog); err == nil || restore || !strings.Contains(err.Error(), "the old server runs again") {
		t.Fatalf("injected dnf failure: restore %v err %v", restore, err)
	} else {
		t.Logf("expected failure: %v", err)
	}
	if v, err := e.Query(ctx, "SHOW server_version"); err != nil || Major(v) != Major(from) {
		t.Fatalf("after the failure: %q %v", v, err)
	}
	if n, err := e.psql(ctx, "5432", "shop", "SELECT count(*) FROM t"); err != nil || n != "5000" {
		t.Fatalf("rows after the failure: %q %v", n, err)
	}
	if _, err := os.Stat(datadir + ".new"); err == nil || sysID() != oldID {
		t.Fatal("the new cluster was left or the old one changed")
	}

	// 2) the upgrade
	if restore, err := h.MajorUpgrade(ctx, target(), prog); err != nil {
		t.Fatalf("upgrade: restore %v: %v", restore, err)
	}
	if v, err := e.Query(ctx, "SHOW server_version"); err != nil || Major(v) != Major(to) {
		t.Fatalf("after the upgrade: %q %v", v, err)
	}
	if n, err := e.psql(ctx, "5432", "shop", "SELECT count(*) FROM t WHERE v = md5(id::text)"); err != nil || n != "5000" {
		t.Fatalf("rows after the upgrade: %q %v", n, err)
	}
	if sysID() == oldID {
		t.Fatal("the system identifier did not change")
	}
	if olds, _ := filepath.Glob(datadir + ".old-*"); len(olds) != 1 || !analyzed {
		t.Fatalf("old cluster dirs %v, analyze %v", olds, analyzed)
	}
	if _, err := os.Stat("/var/lib/postgresql/.dba-major"); err == nil {
		t.Fatal("work directory left")
	}
	if cs, err := e.Query(ctx, "SHOW data_checksums"); err != nil || cs != "on" {
		t.Fatalf("checksums %q %v", cs, err)
	}
	t.Logf("PostgreSQL %s → %s, removed %v", from, to, pkg.removed)
}

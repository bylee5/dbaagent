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

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/credrotate"
	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// The lab test runs inside a Debian postgres image as root (docs/postgresql.md 12):
//
//	docker run -d --name dbaagent-test-pg --entrypoint sleep postgres:17 infinity
//	GOOS=linux go test -c -o pgtest ./internal/agent/engine/postgresql/
//	docker cp pgtest dbaagent-test-pg:/pgtest
//	docker exec -e DBA_TEST_PG_LAB=/usr/lib/postgresql/17/bin dbaagent-test-pg /pgtest -test.run TestLab -test.v
//
// The fake service manager runs pg_ctl as postgres; the "package" is the image's server.

type labSys struct {
	pkgjobs.System
	bin, conf, datadir string
}

func (s labSys) pgctl(ctx context.Context, args ...string) error {
	argv := append([]string{"-u", "postgres", "--", filepath.Join(s.bin, "pg_ctl"), "-D", s.datadir}, args...)
	out, err := exec.CommandContext(ctx, "runuser", argv...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("pg_ctl %v: %v: %s", args, err, out)
	}
	return nil
}

func (s labSys) start(ctx context.Context) error {
	if ents, _ := os.ReadDir(s.datadir); len(ents) == 0 { // the unit's ExecStartPre
		out, err := exec.CommandContext(ctx, "runuser", "-u", "postgres", "--", filepath.Join(s.bin, "initdb"), "-D", s.datadir,
			"--encoding=UTF8", "--locale=C.UTF-8", "--data-checksums", "--auth-local=peer", "--auth-host=scram-sha-256").CombinedOutput()
		if err != nil {
			return fmt.Errorf("initdb: %v: %s", err, out)
		}
	}
	return s.pgctl(ctx, "start", "-w", "-t", "600", "-l", "/var/lib/postgresql/server.log", "-o", "-c config_file="+s.conf)
}

func (s labSys) Control(ctx context.Context, action, unit string) error {
	if unit != Unit {
		return nil
	}
	switch action {
	case "start":
		return s.start(ctx)
	case "stop":
		return s.pgctl(ctx, "stop", "-w", "-m", "fast")
	case "restart":
		if err := s.pgctl(ctx, "stop", "-w", "-m", "fast"); err != nil {
			return err
		}
		return s.start(ctx)
	}
	return fmt.Errorf("action %s", action)
}

func (s labSys) EnableNow(ctx context.Context, unit string) error {
	if unit != Unit {
		return nil
	}
	if s.UnitActive(ctx) {
		return nil
	}
	return s.start(ctx)
}

func (s labSys) UnitActive(ctx context.Context) bool { return s.pgctl(ctx, "status") == nil }

func (s labSys) UnitStatus(ctx context.Context, unit string) (bool, bool) {
	return unit != Unit || s.UnitActive(ctx), true
}

type labPkg struct {
	pkgmgr.Provider
	version string
}

func (p labPkg) Versions(_ context.Context, _, name string) ([]pkgmgr.NEVRA, error) {
	return []pkgmgr.NEVRA{{Name: name, Version: p.version, Release: "1", Arch: "x86_64"}}, nil
}
func (labPkg) Install(context.Context, string, ...pkgmgr.NEVRA) error { return nil }
func (p labPkg) Installed(_ context.Context, name string) (*pkgmgr.NEVRA, error) {
	return &pkgmgr.NEVRA{Name: name, Version: p.version, Release: "1", Arch: "x86_64"}, nil
}

type labEscrow struct {
	mu sync.Mutex
	m  map[string][]string
}

func (e *labEscrow) PutSecret(_ context.Context, name, value string) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.m[name] = append(e.m[name], value)
	return len(e.m[name]), nil
}

func (e *labEscrow) GetSecret(_ context.Context, name string, version int) (api.SecretValue, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	vs := e.m[name]
	if len(vs) == 0 {
		return api.SecretValue{}, fmt.Errorf("no %s", name)
	}
	if version == 0 {
		version = len(vs)
	}
	return api.SecretValue{Name: name, Version: version, Value: vs[version-1]}, nil
}

func TestLab(t *testing.T) {
	bin := os.Getenv("DBA_TEST_PG_LAB")
	if bin == "" {
		t.Skip("DBA_TEST_PG_LAB (the PostgreSQL bin directory) not set: runs in the postgres container")
	}
	ctx := context.Background()
	root := "/opt/pglab" // readable by postgres (t.TempDir is root's only)
	os.RemoveAll(root)
	os.MkdirAll(root, 0o755)
	etc := filepath.Join(root, "etc")
	datadir := "/var/lib/postgresql/labdata"
	archive := "/var/lib/postgresql/wal_archive"
	for _, d := range []string{datadir, archive, datadir + ".before-restore-x"} {
		os.RemoveAll(d)
	}
	os.MkdirAll(filepath.Join(etc, "conf.d"), 0o755)
	conf := filepath.Join(etc, "postgresql.conf")
	os.WriteFile(conf, []byte(fmt.Sprintf(`data_directory = '%s'
listen_addresses = '127.0.0.1'
port = 5432
unix_socket_directories = '/var/run/postgresql'
logging_collector = on
log_directory = '/var/lib/postgresql/logs'
log_filename = 'postgresql-%%a.log'
log_line_prefix = '%%t:%%r:%%u@%%d:[%%p]: '
include_dir = 'conf.d'
`, datadir)), 0o644)
	os.MkdirAll("/var/run/postgresql", 0o775)
	exec.Command("chown", "postgres:postgres", "/var/run/postgresql").Run()
	expEnv := filepath.Join(etc, "postgres-exporter.env")
	os.WriteFile(expEnv, []byte("DATA_SOURCE_NAME=\"postgresql://exporter:CHANGE_ME@127.0.0.1:5432/postgres?sslmode=disable\"\nOPTIONS=\"--web.listen-address=:9187\"\n"), 0o640)
	tmp := filepath.Join(root, "tmp")
	os.MkdirAll(tmp, 0o700)
	sys := labSys{bin: bin, conf: conf, datadir: datadir}
	esc := &labEscrow{m: map[string][]string{}}
	out, _ := exec.Command(filepath.Join(bin, "postgres"), "--version").Output()
	version := strings.TrimSpace(strings.TrimPrefix(string(out), "postgres (PostgreSQL) "))
	if i := strings.IndexByte(version, ' '); i > 0 {
		version = version[:i]
	}
	e := &Engine{Pkg: labPkg{version: version}, Sys: sys, Escrow: esc, TmpDir: tmp, Lock: &sync.Mutex{},
		ProbeExporter: func(context.Context) error { return nil }, StartWait: 5 * time.Minute,
		Paths: Paths{Conf: conf, ConfDir: filepath.Join(etc, "conf.d"), Secrets: filepath.Join(root, "secrets", "postgresql.pgpass"),
			ExporterEnv: expEnv, BinDir: bin, Archive: archive, OSUser: "postgres", Host: "127.0.0.1"}}
	prog := func(m string, f float64) { t.Logf("%3.0f%% %s", f*100, m) }
	job := func(typ string, p any) api.Job {
		b, _ := json.Marshal(p)
		return api.Job{ID: typ + "-" + time.Now().Format("150405.000"), Type: typ, Params: b}
	}
	defer sys.pgctl(context.Background(), "stop", "-m", "immediate")

	// install
	inst := Install{Engine: e}
	j := job("install", api.InstallParams{Engine: api.EnginePostgreSQL, Repo: "postgresql17"})
	if err := inst.Precheck(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	if _, err := inst.Run(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	if err := inst.Postcheck(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(expEnv); !strings.Contains(string(b), "dba_exporter:") {
		t.Fatalf("exporter env: %s", b)
	}
	q := func(sql string) string {
		t.Helper()
		out, err := e.Query(ctx, sql)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	q("CREATE DATABASE shop")
	if _, err := e.psql(ctx, "5432", "shop", "CREATE TABLE t (id int primary key, at timestamptz default now()); INSERT INTO t SELECT g FROM generate_series(1, 100) g;"); err != nil {
		t.Fatal(err)
	}
	// the server log (docs/postgresql.md 10): a slow statement is a slow row with its prefix fields
	if _, err := e.psql(ctx, "5432", "shop", "SELECT pg_sleep(1.2)"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	lf, err := e.LogFile()
	if err != nil {
		t.Fatal(err)
	}
	lp, err := logparse.NewParser(logparse.Source{Env: "dev", Host: "pg-lab", Engine: "postgresql", Name: api.LogSrcPostgreSQL,
		Format: logparse.FormatPostgreSQL, PGPrefix: e.LogPrefix(), Loc: time.Local})
	if err != nil {
		t.Fatal(err)
	}
	lb, _ := os.ReadFile(lf)
	fr := logparse.NewFramer(logparse.FormatPostgreSQL)
	var frames []logparse.Frame
	for i, l := range strings.Split(string(lb), "\n") {
		if f, ok := fr.Push(l, int64(i)); ok {
			frames = append(frames, f)
		}
	}
	if f, ok := fr.Flush(); ok {
		frames = append(frames, f)
	}
	slow := false
	for _, f := range frames {
		rows, ok := lp.Parse(logparse.Record{Key: "k", Text: f.Text, Time: time.Now()})
		if !ok {
			t.Errorf("log record not parsed: %q", f.Text)
		}
		for _, r := range rows {
			if sr, ok := r.(*logparse.SlowRow); ok && sr.DB == "shop" && sr.User == "dba_agent" && sr.DurationMS >= 1200 {
				slow = true
			}
		}
	}
	if !slow {
		t.Fatalf("no slow row for pg_sleep in %s (prefix %q):\n%s", lf, e.LogPrefix(), lb)
	}
	t.Logf("server log %s: %d records parsed", lf, len(frames))
	count := func(db string) string {
		t.Helper()
		out, err := e.psql(ctx, "5432", db, "SELECT count(*) FROM t")
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	// physical backup to a local directory; the WAL goes to a local "bucket"
	bucketDir := filepath.Join(root, "bucket")
	bucket, _ := s3store.NewLocal(bucketDir)
	openBucket := func(context.Context) (*s3store.Store, error) { return bucket, nil }
	stores := &bstore.Opener{Default: openBucket}
	var recorded []api.Backup
	bk := Backup{Engine: e, Bucket: openBucket, Stores: stores, Env: api.EnvDev, Host: "pg-lab", PartSize: 4 << 20,
		Record: func(b api.Backup) { recorded = append(recorded, b) }}
	ship := &WALShipper{Engine: e, Bucket: openBucket, Env: api.EnvDev, Host: "pg-lab"}
	if err := ship.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(root, "backup")
	phys, err := bk.Do(ctx, api.BackupParams{Engine: api.EnginePostgreSQL, Method: api.MethodPhysical, Location: api.LocationLocal, LocalPath: local}, "j1", prog)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("physical backup %s: %d parts, %d bytes, start %s %s", phys.BackupID, len(phys.Parts), phys.StoredBytes, phys.Position.WALFile, phys.Position.SystemID)
	if phys.Position.WALFile == "" || phys.Position.SystemID == "" || len(phys.Parts) < 1 {
		t.Fatalf("manifest %+v", phys)
	}

	// changes after the backup; until falls between the two batches
	if _, err := e.psql(ctx, "5432", "shop", "INSERT INTO t SELECT g FROM generate_series(101, 150) g;"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	until := time.Now().UTC()
	time.Sleep(2 * time.Second)
	if _, err := e.psql(ctx, "5432", "shop", "INSERT INTO t SELECT g FROM generate_series(151, 300) g;"); err != nil {
		t.Fatal(err)
	}
	// shipped as the 30s loop would, without a switch: the segment holding until is not uploaded
	// yet, and the restore must flush it itself (as on a real server)
	if err := ship.Pass(ctx); err != nil {
		t.Fatal(err)
	}
	objs, _ := bucket.List(ctx, WALPrefix(api.EnvDev, "pg-lab", phys.Position.SystemID))
	t.Logf("%d WAL file(s) shipped before the restore", len(objs))

	// PITR in place
	rs := Restore{Engine: e, Bucket: openBucket, Stores: stores, Env: api.EnvDev, Host: "pg-lab", Ship: ship}
	j = job("restore", api.RestoreParams{Engine: api.EnginePostgreSQL, Mode: api.RestoreInPlace, BackupID: phys.BackupID,
		Until: &until, Location: api.LocationLocal, LocalPath: local})
	if err := rs.Precheck(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	res, err := rs.Run(ctx, j, prog)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("restore: %s", res)
	if err := rs.Postcheck(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	if n := count("shop"); n != "150" {
		t.Fatalf("after PITR to %s: %s rows, want 150", until.Format(time.RFC3339), n)
	}
	if tl := q("SELECT timeline_id FROM pg_control_checkpoint()"); tl == "1" {
		t.Fatal("still timeline 1 after the restore")
	}
	// the new timeline's WAL ships under the same cluster
	q("SELECT pg_switch_wal()")
	if err := ship.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	if lag, ok := ship.Lag(); !ok || lag > time.Minute {
		t.Fatalf("lag %v %v", lag, ok)
	}

	// restore to the backup's end (no until)
	j = job("restore", api.RestoreParams{Engine: api.EnginePostgreSQL, Mode: api.RestoreInPlace, BackupID: phys.BackupID,
		Location: api.LocationLocal, LocalPath: local})
	if _, err := rs.Run(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	if n := count("shop"); n != "100" {
		t.Fatalf("after restoring the backup point: %s rows, want 100", n)
	}

	// logical backup, then partial restore of shop
	lg, err := bk.Do(ctx, api.BackupParams{Engine: api.EnginePostgreSQL, Method: api.MethodLogical, Location: api.LocationLocal, LocalPath: local}, "j2", prog)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("logical backup %s: %d databases", lg.BackupID, len(lg.Databases))
	if _, err := e.psql(ctx, "5432", "shop", "DELETE FROM t WHERE id > 10"); err != nil {
		t.Fatal(err)
	}
	j = job("restore", api.RestoreParams{Engine: api.EnginePostgreSQL, Mode: api.RestorePartial, BackupID: lg.BackupID,
		Include: []string{"shop"}, Location: api.LocationLocal, LocalPath: local})
	if err := rs.Precheck(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	res, err = rs.Run(ctx, j, prog)
	if err != nil {
		t.Fatal(err)
	}
	var rr api.RestoreResult
	json.Unmarshal(res, &rr)
	if n := count("shop"); n != "100" || len(rr.OldDatabases) != 1 || count(rr.OldDatabases[0]) != "10" {
		t.Fatalf("partial: %s rows, old %v", n, rr.OldDatabases)
	}

	// password rotation
	h := credrotate.Handler{Engines: map[string]credrotate.Rotator{api.EnginePostgreSQL: Rotator{Engine: e}}, Escrow: esc,
		Locks: map[string]*sync.Mutex{api.EnginePostgreSQL: e.Lock}}
	oldAgent, _ := Rotator{Engine: e}.Current(ctx, userAgent)
	j = job("credential_rotate", api.CredentialRotateParams{Engine: api.EnginePostgreSQL})
	if err := h.Precheck(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	if res, err = h.Run(ctx, j, prog); err != nil {
		t.Fatal(err)
	}
	t.Logf("rotate: %s", res)
	newAgent, _ := Rotator{Engine: e}.Current(ctx, userAgent)
	if newAgent == oldAgent {
		t.Fatal("dba_agent password unchanged")
	}
	if err := (Rotator{Engine: e}).Check(ctx, userAgent, oldAgent); err == nil {
		t.Fatal("old password still works")
	}
	if v, _ := esc.GetSecret(ctx, SecretName(userAgent), 0); v.Value != newAgent {
		t.Fatal("escrow differs from the file")
	}
	q("SELECT 1")
	// the password never reached the server log in clear text
	logs, _ := filepath.Glob("/var/lib/postgresql/logs/*.log")
	for _, f := range logs {
		b, _ := os.ReadFile(f)
		for _, pw := range []string{oldAgent, newAgent} {
			if strings.Contains(string(b), pw) {
				t.Fatalf("%s holds a password", f)
			}
		}
	}
}

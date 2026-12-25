package mssql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// labServer returns the test SQL Server (DBA_TEST_MSSQL_ADDR host,port and
// DBA_TEST_MSSQL_SA_PASSWORD) or skips. Start it with docs/windows-mssql.md 10.
func labServer(t *testing.T) (addr, saPassword string) {
	t.Helper()
	addr, saPassword = os.Getenv("DBA_TEST_MSSQL_ADDR"), os.Getenv("DBA_TEST_MSSQL_SA_PASSWORD")
	if addr == "" || saPassword == "" {
		t.Skip("DBA_TEST_MSSQL_ADDR and DBA_TEST_MSSQL_SA_PASSWORD not set")
	}
	return addr, saPassword
}

type memEscrow struct {
	mu sync.Mutex
	v  map[string][]string
}

func (m *memEscrow) PutSecret(_ context.Context, name, value string) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.v == nil {
		m.v = map[string][]string{}
	}
	m.v[name] = append(m.v[name], value)
	return len(m.v[name]), nil
}

// adoptLab adopts the lab server into a fresh state directory and returns the engine.
func adoptLab(t *testing.T) (*Engine, *memEscrow) {
	addr, sa := labServer(t)
	dir := t.TempDir()
	key, err := jobkey.Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	esc := &memEscrow{}
	e := &Engine{Server: addr, Secrets: filepath.Join(dir, "secrets", "mssql.cnf"), Escrow: esc, Lock: &sync.Mutex{}}
	sealed, err := jobkey.Seal(key.Recipient(), []byte(`{"user":"sa","password":"`+sa+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(api.MSSQLAdoptParams{Engine: api.EngineMSSQL, Admin: sealed})
	j := api.Job{ID: "j-adopt", Type: "mssql_adopt", Params: params}
	h := Adopt{Engine: e, Key: key}
	ctx := context.Background()
	p := func(string, float64) {}
	if err := h.Precheck(ctx, j, p); err != nil {
		t.Fatal("precheck:", err)
	}
	out, err := h.Run(ctx, j, p)
	if err != nil {
		t.Fatal("run:", err)
	}
	if err := h.Postcheck(ctx, j, p); err != nil {
		t.Fatal("postcheck:", err)
	}
	var r api.MSSQLAdoptResult
	_ = json.Unmarshal(out, &r)
	if r.Login != Login || r.SecretVersion < 1 {
		t.Fatalf("result %s", out)
	}
	t.Logf("adopt: %s", out)
	return e, esc
}

func TestLabAdopt(t *testing.T) {
	e, esc := adoptLab(t)
	if !e.Managed() {
		t.Fatal("not managed after adopt")
	}
	pw := esc.v[SecretName(Login)][0]
	a, err := ReadAccount(e.Secrets)
	if err != nil || a.Password != pw {
		t.Fatalf("account file does not hold the escrowed password: %v", err)
	}
	in := e.Detect(context.Background())
	if in == nil || !in.Active || in.Engine != api.EngineMSSQL || len(in.Databases) == 0 {
		t.Fatalf("detect %+v", in)
	}
	t.Logf("detect: %s %s %s dbs=%d", in.Name, in.Version, in.Edition, len(in.Databases))

	// a wrong admin password changes nothing
	addr, _ := labServer(t)
	key, _ := jobkey.Load(t.TempDir())
	sealed, _ := jobkey.Seal(key.Recipient(), []byte(`{"user":"sa","password":"wrong"}`))
	params, _ := json.Marshal(api.MSSQLAdoptParams{Admin: sealed})
	e2 := &Engine{Server: addr, Secrets: filepath.Join(t.TempDir(), "mssql.cnf"), Escrow: esc}
	if err := (Adopt{Engine: e2, Key: key}).Precheck(context.Background(), api.Job{Params: params}, func(string, float64) {}); err == nil {
		t.Fatal("precheck passed with a wrong password")
	}
	if len(esc.v[SecretName(Login)]) != 1 {
		t.Fatal("escrowed on a failed precheck")
	}
}

// labStaging is the lab container's backup directory as SQL Server and as the agent see it
// (DBA_TEST_MSSQL_BACKUP_DIR server:local, e.g. /var/opt/mssql/backup:C:\...\mssqlbak).
func labStaging(t *testing.T, e *Engine) {
	t.Helper()
	v := os.Getenv("DBA_TEST_MSSQL_BACKUP_DIR")
	srv, local, ok := strings.Cut(v, ":")
	if !ok {
		t.Skip("DBA_TEST_MSSQL_BACKUP_DIR (server:local) not set")
	}
	e.BackupDir, e.LocalDir = srv, local
}

// labDB creates a FULL recovery database with n rows in t1, dropping an older one.
func labDB(t *testing.T, e *Engine, name string, n int) {
	t.Helper()
	ctx := context.Background()
	db, err := e.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// an earlier run's in-place restore left <name>_before_restore_*, holding <name>.mdf
	rows, err := db.QueryContext(ctx, "SELECT name FROM sys.databases WHERE name LIKE "+quoteString(name+"[_]before[_]restore[_]%")+" OR name LIKE "+quoteString(name+"[_]restored[_]%"))
	if err != nil {
		t.Fatal(err)
	}
	var stale []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		stale = append(stale, n)
	}
	rows.Close()
	for _, n := range stale {
		if _, err := db.ExecContext(ctx, "ALTER DATABASE "+quoteName(n)+" SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE "+quoteName(n)); err != nil {
			t.Fatalf("dropping %s: %v", n, err)
		}
	}
	for _, q := range []string{
		"IF DB_ID(" + quoteString(name) + ") IS NOT NULL BEGIN ALTER DATABASE " + quoteName(name) + " SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE " + quoteName(name) + " END",
		"CREATE DATABASE " + quoteName(name),
		"ALTER DATABASE " + quoteName(name) + " SET RECOVERY FULL",
		"CREATE TABLE " + quoteName(name) + ".dbo.t1 (id int PRIMARY KEY, v nvarchar(50), at datetime2 DEFAULT SYSUTCDATETIME())",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	labRows(t, e, name, 1, n)
}

func labRows(t *testing.T, e *Engine, name string, from, to int) {
	t.Helper()
	db, err := e.Open(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := from; i <= to; i++ {
		if _, err := db.Exec("INSERT INTO dbo.t1 (id, v) VALUES (@p1, N'행 ' + CAST(@p1 AS nvarchar(10)))", i); err != nil {
			t.Fatal(err)
		}
	}
}

func labCount(t *testing.T, e *Engine, name string) int {
	t.Helper()
	db, err := e.Open(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM dbo.t1").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// labBackup takes a backup into a local store under dir.
func labBackup(t *testing.T, e *Engine, dir, kind string) (api.Manifest, Backup) {
	t.Helper()
	var recs []api.Backup
	h := Backup{Engine: e, Stores: &bstore.Opener{}, Env: api.EnvDev, Host: "win-db-01", Record: func(b api.Backup) { recs = append(recs, b) }}
	p := api.BackupParams{Engine: api.EngineMSSQL, Kind: kind, Location: api.LocationLocal, LocalPath: dir, LocalKeep: 10, Note: "lab"}
	m, err := h.Do(context.Background(), p, "", func(string, float64) {})
	if err != nil {
		t.Fatal("backup:", err)
	}
	if len(recs) != 1 || recs[0].Status != api.BackupOK {
		t.Fatalf("records %+v", recs)
	}
	return m, h
}

func TestLabBackup(t *testing.T) {
	e, _ := adoptLab(t)
	labStaging(t, e)
	labDB(t, e, "labshop", 100)
	dir := t.TempDir()
	m, _ := labBackup(t, e, dir, api.BackupAuto)
	var shop *api.ManifestDB
	for i := range m.Databases {
		if m.Databases[i].Name == "labshop" {
			shop = &m.Databases[i]
		}
	}
	if shop == nil || shop.Recovery != "FULL" || shop.LastLSN == "" || len(shop.Parts) == 0 || len(shop.Files) != 2 {
		t.Fatalf("labshop in manifest: %+v", shop)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(m.Prefix), "manifest.json")); err != nil {
		t.Fatal(err)
	}
	t.Logf("backup %s: %d dbs, %d bytes, compression %q", m.BackupID, len(m.Databases), m.StoredBytes, m.Compression)
	ents, _ := os.ReadDir(e.LocalDir)
	for _, x := range ents {
		if x.Name() == m.BackupID {
			t.Fatal("staging directory left")
		}
	}
}

// TestLabRestorePITR: a full backup, rows, three log backups with a known time between them,
// then rename and in-place restores to that time and a check that the log chain check stops on
// another tool's log backup.
func TestLabRestorePITR(t *testing.T) {
	e, _ := adoptLab(t)
	labStaging(t, e)
	labDB(t, e, "labpitr", 10)
	dir := t.TempDir()
	// the bucket is a local store here: backups and log backups both go there
	bucket, err := s3store.NewLocal(filepath.Join(dir, "bucket"))
	if err != nil {
		t.Fatal(err)
	}
	open := func(context.Context) (*s3store.Store, error) { return bucket, nil }
	ctx := context.Background()
	h := Backup{Engine: e, Bucket: open, Env: api.EnvDev, Host: "win-db-01"}
	m, err := h.Do(ctx, api.BackupParams{Engine: api.EngineMSSQL, Kind: api.BackupAuto}, "", func(string, float64) {})
	if err != nil {
		t.Fatal(err)
	}
	ship := &LogShipper{Engine: e, Bucket: open, Env: api.EnvDev, Host: "win-db-01", StateFile: filepath.Join(dir, "log.json")}
	labRows(t, e, "labpitr", 11, 20)
	if err := ship.Pass(ctx); err != nil {
		t.Fatal("log 1:", err)
	}
	time.Sleep(2 * time.Second)
	target := time.Now().UTC()
	time.Sleep(2 * time.Second)
	labRows(t, e, "labpitr", 21, 30) // after the target: must not come back
	if err := ship.Pass(ctx); err != nil {
		t.Fatal("log 2:", err)
	}
	if err := ship.Pass(ctx); err != nil {
		t.Fatal("log 3:", err)
	}
	logs, err := ListLogs(ctx, bucket, api.EnvDev, "win-db-01", "labpitr")
	if err != nil || len(logs) < 3 {
		t.Fatalf("log backups %d %v", len(logs), err)
	}
	if lag, ok := ship.Lag(); !ok || lag > time.Minute {
		t.Fatalf("lag %v %v", lag, ok)
	}

	r := Restore{Engine: e, Bucket: open, Env: api.EnvDev, Host: "win-db-01", Ship: ship}
	run := func(mode string, until *time.Time) api.RestoreResult {
		t.Helper()
		params, _ := json.Marshal(api.RestoreParams{Engine: api.EngineMSSQL, Mode: mode, BackupID: m.BackupID, Include: []string{"labpitr"}, Until: until})
		j := api.Job{ID: "j-" + mode, Type: "restore", Params: params}
		p := func(string, float64) {}
		if err := r.Precheck(ctx, j, p); err != nil {
			t.Fatalf("%s precheck: %v", mode, err)
		}
		out, err := r.Run(ctx, j, p)
		if err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if err := r.Postcheck(ctx, j, p); err != nil {
			t.Fatalf("%s postcheck: %v", mode, err)
		}
		var res api.RestoreResult
		_ = json.Unmarshal(out, &res)
		t.Logf("%s: %s", mode, out)
		return res
	}
	res := run(api.RestoreRename, &target)
	if len(res.Databases) != 1 || res.Logs < 2 {
		t.Fatalf("rename result %+v", res)
	}
	if n := labCount(t, e, res.Databases[0]); n != 20 {
		t.Fatalf("rename to the target time: %d rows, want 20", n)
	}
	// new-host refuses an existing database
	params, _ := json.Marshal(api.RestoreParams{Engine: api.EngineMSSQL, Mode: api.RestoreNewHost, BackupID: m.BackupID, Include: []string{"labpitr"}})
	if err := r.Precheck(ctx, api.Job{Params: params}, func(string, float64) {}); err == nil {
		t.Fatal("new-host precheck passed over an existing database")
	}
	res = run(api.RestoreInPlace, &target)
	if n := labCount(t, e, "labpitr"); n != 20 {
		t.Fatalf("in-place to the target time: %d rows, want 20", n)
	}
	if len(res.OldDatabases) != 1 || labCount(t, e, res.OldDatabases[0]) != 30 {
		t.Fatalf("the replaced database was not kept aside: %+v", res.OldDatabases)
	}

	// another tool's log backup stops the shipping of that database
	db, err := e.Open(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("BACKUP LOG [labpitr] TO DISK = N'" + SrvJoin(e.BackupDir, "other.trn") + "' WITH INIT"); err == nil {
		// in-place restored labpitr without a full backup of its own: BACKUP LOG may refuse; take one
	}
	if _, err := db.Exec("BACKUP DATABASE [labpitr] TO DISK = N'" + SrvJoin(e.BackupDir, "other.bak") + "' WITH INIT"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("BACKUP LOG [labpitr] TO DISK = N'" + SrvJoin(e.BackupDir, "other.trn") + "' WITH INIT"); err != nil {
		t.Fatal(err)
	}
	_ = ship.Pass(ctx)
	if why := ship.Broken()["labpitr"]; why == "" {
		t.Fatal("another tool's log backup was not noticed")
	} else {
		t.Logf("broken: %s", why)
	}
}

// TestLabCleanup: restore_cleanup drops a database an in-place restore renamed aside and
// refuses one that only looks like it.
func TestLabCleanup(t *testing.T) {
	e, _ := adoptLab(t)
	ctx := context.Background()
	old := "labclean" + OldSuffix + "20261224010203"
	labDB(t, e, old, 3)
	in := e.Detect(ctx)
	var found *api.OldDir
	for _, d := range OldDatabases([]api.Instance{*in}) {
		if d.Path == old {
			found = &d
		}
	}
	if found == nil || found.MovedAt.Format("150405") != "010203" || found.Bytes == 0 {
		t.Fatalf("old databases: %+v", OldDatabases([]api.Instance{*in}))
	}
	h := Cleanup{Engine: e}
	p := func(string, float64) {}
	bad, _ := json.Marshal(api.RestoreCleanupParams{Paths: []string{"nosuch" + OldSuffix + "20261224010203"}})
	if err := h.Precheck(ctx, api.Job{Params: bad}, p); err == nil {
		t.Fatal("a database that is not there passed")
	}
	dir, _ := json.Marshal(api.RestoreCleanupParams{Paths: []string{"/var/lib/mysql.before-restore-x"}})
	if err := h.Precheck(ctx, api.Job{Params: dir}, p); err == nil {
		t.Fatal("a directory passed without a directory handler")
	}
	good, _ := json.Marshal(api.RestoreCleanupParams{Paths: []string{old}})
	out, err := h.Run(ctx, api.Job{Params: good}, p)
	if err != nil {
		t.Fatal(err)
	}
	var res api.RestoreCleanupResult
	_ = json.Unmarshal(out, &res)
	if len(res.Deleted) != 1 || res.Deleted[0] != old {
		t.Fatalf("result %s", out)
	}
	for _, d := range e.Detect(ctx).Databases {
		if d.Name == old {
			t.Fatal("still there")
		}
	}
}

// TestLabExporter: exporter_install's account: a new escrowed password, the grants the
// standard collector needs, and a configuration whose DSN connects.
func TestLabExporter(t *testing.T) {
	e, esc := adoptLab(t)
	cfg := filepath.Join(t.TempDir(), "sql_exporter.yml")
	x := Exporter{Engine: e, Config: cfg}
	ctx := context.Background()
	for i := 0; i < 2; i++ { // the second run rotates the password of the existing login
		if err := x.SetupExporter(ctx); err != nil {
			t.Fatal(err)
		}
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`data_source_name: '([^']+)'`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("config:\n%s", b)
	}
	vs := esc.v[SecretName(ExporterLogin)]
	if len(vs) != 2 || vs[0] == vs[1] || !strings.Contains(string(m[1]), vs[1]) {
		t.Fatalf("escrowed passwords %d, the newest in the DSN: %v", len(vs), len(vs) > 0 && strings.Contains(string(m[1]), vs[len(vs)-1]))
	}
	db, err := sql.Open("sqlserver", string(m[1]))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.dm_exec_sessions`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("VIEW SERVER STATE as %s: %d %v", ExporterLogin, n, err)
	}
	if _, err := db.ExecContext(ctx, "CREATE DATABASE dba_exporter_must_fail"); err == nil {
		t.Fatal("the exporter login can create databases")
	}
}

// TestLabLogDB: the log sources share one connection; ERRORLOG of a remote server is not read.
func TestLabLogDB(t *testing.T) {
	e, _ := adoptLab(t)
	ctx := context.Background()
	a, err := e.LogDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.LogDB(ctx)
	if err != nil || a != b {
		t.Fatalf("not shared: %v", err)
	}
	if _, _, err := e.ErrorLogs(ctx); !errors.Is(err, ErrRemote) {
		t.Fatalf("remote ERRORLOG: %v", err)
	}
	server := e.Server // the same instance read as a local one: the paths come from SQL Server
	e.Server = ""
	defer func() { e.Server = server }()
	logConns.Delete(e)
	if _, err := e.Open(ctx, ""); err != nil {
		t.Skipf("the account's own address does not answer here: %v", err)
	}
	el, al, err := e.ErrorLogs(ctx)
	if err != nil || !strings.HasSuffix(el, "errorlog") && !strings.HasSuffix(el, "ERRORLOG") {
		t.Fatalf("errorlog %q agent %q: %v", el, al, err)
	}
	t.Logf("errorlog %q agent %q", el, al)
}

// TestLabConfigText: the virtual settings file is sorted INI with the server, database and
// trace flag sections, and the same twice when nothing changed.
func TestLabConfigText(t *testing.T) {
	e, _ := adoptLab(t)
	ctx := context.Background()
	a, err := e.ConfigText(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.ConfigText(ctx)
	if err != nil || string(a) != string(b) {
		t.Fatalf("not stable: %v", err)
	}
	s := string(a)
	for _, want := range []string{"\n[server]\n", "max server memory (MB) = ", "\n[database master]\n", "recovery_model = ", "\n[traceflags]\n"} {
		if !strings.Contains(s, want) {
			t.Fatalf("no %q in\n%s", want, s)
		}
	}
	if strings.Contains(s, "[database tempdb]") {
		t.Fatal("tempdb is listed")
	}
}

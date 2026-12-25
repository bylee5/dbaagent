package e2e

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/engine/mssql"
	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/opclient"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// mssqlLab is the test SQL Server (docs/windows-mssql.md 10); the tests skip without it.
func mssqlLab(t *testing.T) (addr, sa string) {
	t.Helper()
	addr, sa = os.Getenv("DBA_TEST_MSSQL_ADDR"), os.Getenv("DBA_TEST_MSSQL_SA_PASSWORD")
	if addr == "" || sa == "" {
		t.Skip("DBA_TEST_MSSQL_ADDR and DBA_TEST_MSSQL_SA_PASSWORD not set")
	}
	return addr, sa
}

// startMSSQLAgent runs an agent whose SQL Server is the lab server.
func (e *env) startMSSQLAgent(t *testing.T, host string, envName api.Env, addr string) string {
	t.Helper()
	cfg := e.agentConfig(t, host, envName)
	cfg.MSSQL.Server = addr
	secrets := filepath.Join(cfg.StateDir, "secrets")
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(ctx, cfg, logger().With("host", host), agent.Options{GOOS: "linux", SecretsDir: secrets,
			MSSQLFind: func() ([]mssql.Found, error) { return nil, nil }})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return secrets
}

// inventoryOf waits until host's inventory satisfies ok.
func (e *env) inventoryOf(t *testing.T, host string, ok func(*api.Inventory) bool) *api.Inventory {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		as, err := e.op.ListAgents(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range as {
			if a.Hostname == host && a.Inventory != nil && ok(a.Inventory) {
				return a.Inventory
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("inventory of %s never matched", host)
	return nil
}

func mssqlInstance(inv *api.Inventory) *api.Instance {
	for i := range inv.Instances {
		if inv.Instances[i].Engine == api.EngineMSSQL {
			return &inv.Instances[i]
		}
	}
	return nil
}

// adoptMSSQL runs mssql_adopt the way dbactl mssql adopt does.
func (e *env) adoptMSSQL(t *testing.T, host, sa string) api.JobDetail {
	t.Helper()
	inv := e.inventoryOf(t, host, func(i *api.Inventory) bool { return i.JobKey != "" })
	b, _ := json.Marshal(api.MSSQLAdminLogin{User: "sa", Password: sa})
	sealed, err := jobkey.Seal(inv.JobKey, b)
	if err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(api.MSSQLAdoptParams{Engine: api.EngineMSSQL, Admin: sealed})
	j := e.job(t, host, "mssql_adopt", string(params), func(r *api.CreateJobRequest) { r.Confirm = host })
	return e.wait(t, j.ID)
}

func TestMSSQLAdopt(t *testing.T) {
	addr, sa := mssqlLab(t)
	e := startController(t)
	host := "win-db-01"
	e.startMSSQLAgent(t, host, api.EnvProd, addr)
	inv := e.inventoryOf(t, host, func(i *api.Inventory) bool { return mssqlInstance(i) != nil })
	if in := mssqlInstance(inv); in.Managed {
		t.Fatalf("managed before adopt: %+v", in)
	}
	d := e.adoptMSSQL(t, host, sa)
	if d.Job.State != api.JobSucceeded {
		t.Fatalf("adopt %s: %s", d.Job.State, d.Job.Message)
	}
	if string(d.Job.Params) == "" || json.Valid(d.Job.Params) && containsBytes(d.Job.Params, []byte(sa)) {
		t.Fatal("the administrator password is in the stored job params")
	}
	inv = e.inventoryOf(t, host, func(i *api.Inventory) bool {
		in := mssqlInstance(i)
		return in != nil && in.Managed && len(in.Databases) > 0
	})
	in := mssqlInstance(inv)
	t.Logf("instance %s %s %s, %d databases", in.Name, in.Version, in.Edition, len(in.Databases))
	secs, err := e.op.ListSecrets(e.ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range secs {
		found = found || s.Name == mssql.SecretName(mssql.Login)
	}
	if !found {
		t.Fatalf("no escrowed %s: %+v", mssql.SecretName(mssql.Login), secs)
	}
}

func containsBytes(b, sub []byte) bool {
	for i := 0; i+len(sub) <= len(b); i++ {
		if string(b[i:i+len(sub)]) == string(sub) {
			return true
		}
	}
	return false
}

// mssqlLabStaging is the lab container's backup directory (server:local), or skip.
func mssqlLabStaging(t *testing.T) (string, string) {
	t.Helper()
	srv, local, ok := strings.Cut(os.Getenv("DBA_TEST_MSSQL_BACKUP_DIR"), ":")
	if !ok {
		t.Skip("DBA_TEST_MSSQL_BACKUP_DIR (server:local) not set")
	}
	return srv, local
}

// mssqlLabBucket is an S3-compatible bucket for the agent (DBA_TEST_S3_ENDPOINT), or skip.
func mssqlLabBucket(t *testing.T) s3store.Config {
	t.Helper()
	ep := os.Getenv("DBA_TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("DBA_TEST_S3_ENDPOINT not set")
	}
	t.Setenv("AWS_ACCESS_KEY_ID", "test")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test")
	return s3store.Config{Bucket: "dba-backups", Region: "us-east-1", Endpoint: ep}
}

func saExec(t *testing.T, addr, sa string, qs ...string) {
	t.Helper()
	db, err := sql.Open("sqlserver", mssql.DSN(addr, "sa", sa, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range qs {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func saCount(t *testing.T, addr, sa, q string) int {
	t.Helper()
	db, err := sql.Open("sqlserver", mssql.DSN(addr, "sa", sa, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

// TestMSSQLBackupPITR: through the controller, a manual backup, log backups every few seconds
// with PITR on, the PITR range, and a rename restore to a time between the log backups.
func TestMSSQLBackupPITR(t *testing.T) {
	addr, sa := mssqlLab(t)
	srvDir, localDir := mssqlLabStaging(t)
	bucket := mssqlLabBucket(t)
	e := startController(t, func(c *ctrlcfg.Config) { c.Backup = bucket })
	host := "win-db-02"
	cfg := e.agentConfig(t, host, api.EnvDev)
	cfg.MSSQL.Server, cfg.MSSQL.BackupDir, cfg.MSSQL.BackupDirLocal, cfg.MSSQL.LogEvery = addr, srvDir, localDir, 3*time.Second
	cfg.Backup = bucket
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(ctx, cfg, logger().With("host", host), agent.Options{GOOS: "linux", SecretsDir: filepath.Join(cfg.StateDir, "secrets"),
			MSSQLFind: func() ([]mssql.Found, error) { return nil, nil }})
	}()
	t.Cleanup(func() { cancel(); <-done })
	e.inventoryOf(t, host, func(i *api.Inventory) bool { return i.JobKey != "" })
	if _, err := e.op.PutBackupPolicy(e.ctx, func() api.BackupPolicy {
		p := api.DefaultBackupPolicy(api.EnvDev, api.EngineMSSQL)
		p.Hostname, p.PITR = host, true
		return p
	}()); err != nil {
		t.Fatal("policy:", err)
	}

	saExec(t, addr, sa,
		"IF DB_ID('e2eshop') IS NOT NULL BEGIN ALTER DATABASE [e2eshop] SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE [e2eshop] END",
		"CREATE DATABASE [e2eshop]", "ALTER DATABASE [e2eshop] SET RECOVERY FULL",
		"CREATE TABLE e2eshop.dbo.orders (id int PRIMARY KEY)", "INSERT INTO e2eshop.dbo.orders VALUES (1),(2),(3)")
	if d := e.adoptMSSQL(t, host, sa); d.Job.State != api.JobSucceeded {
		t.Fatalf("adopt: %s", d.Job.Message)
	}
	j := e.job(t, host, "backup", `{"engine":"mssql","note":"e2e"}`, nil)
	d := e.waitLong(t, j.ID, 3*time.Minute)
	if d.Job.State != api.JobSucceeded {
		t.Fatalf("backup %s: %s", d.Job.State, d.Job.Message)
	}
	var m api.Manifest
	_ = json.Unmarshal(d.Job.Result, &m)
	var bs []api.Backup
	waitFor(t, func() bool {
		bs, _ = e.op.ListBackups(e.ctx, opclient.BackupQuery{Host: host, Engine: api.EngineMSSQL})
		return len(bs) == 1 && bs[0].Status == api.BackupOK
	})
	if bs[0].Manifest.Method != api.MethodNative || bs[0].Manifest.Kind != api.BackupManual {
		t.Fatalf("backup record %+v", bs[0].Manifest)
	}
	// The scheduler reads the policy within a minute; then log backups start.
	logs := func() int {
		return saCount(t, addr, sa, "SELECT COUNT(*) FROM msdb.dbo.backupset WHERE database_name='e2eshop' AND type='L' AND description LIKE 'dba-agent:%'")
	}
	deadline := time.Now().Add(100 * time.Second)
	for logs() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no log backup of e2eshop")
		}
		time.Sleep(2 * time.Second)
	}
	saExec(t, addr, sa, "INSERT INTO e2eshop.dbo.orders VALUES (4),(5)")
	time.Sleep(8 * time.Second) // log backups take rows 4 and 5
	target := time.Now().UTC()
	time.Sleep(2 * time.Second)
	saExec(t, addr, sa, "INSERT INTO e2eshop.dbo.orders VALUES (6)")
	time.Sleep(8 * time.Second)

	rp := api.RestoreParams{Engine: api.EngineMSSQL, Mode: api.RestoreRename, BackupID: m.BackupID,
		Include: []string{"e2eshop"}, Until: &target}
	// the log backups reach the target on their own schedule: slower when the machine is busy
	deadline = time.Now().Add(2 * time.Minute)
	for {
		pl, err := e.op.RestorePlan(e.ctx, api.RestorePlanRequest{Hostname: host, Restore: rp})
		if err == nil && pl.OK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no log coverage up to the target: %+v %v", pl.Checks, err)
		}
		time.Sleep(3 * time.Second)
	}
	params, _ := json.Marshal(rp)
	j = e.job(t, host, "restore", string(params), nil)
	d = e.waitLong(t, j.ID, 3*time.Minute)
	if d.Job.State != api.JobSucceeded {
		t.Fatalf("restore %s: %s", d.Job.State, d.Job.Message)
	}
	var res api.RestoreResult
	_ = json.Unmarshal(d.Job.Result, &res)
	if len(res.Databases) != 1 || res.Logs == 0 {
		t.Fatalf("restore result %s", d.Job.Result)
	}
	if n := saCount(t, addr, sa, "SELECT COUNT(*) FROM ["+res.Databases[0]+"].dbo.orders"); n != 5 {
		t.Fatalf("restored to the target time: %d rows, want 5", n)
	}
	saExec(t, addr, sa, "DROP DATABASE ["+res.Databases[0]+"]")
	t.Logf("restore: %s", d.Job.Result)
}

// waitLong waits up to d for a job to finish.
func (e *env) waitLong(t *testing.T, id string, d time.Duration) api.JobDetail {
	t.Helper()
	ctx, cancel := context.WithTimeout(e.ctx, d)
	defer cancel()
	jd, err := e.op.WaitJob(ctx, id, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("waiting for %s: %v (last state %s)", id, err, jd.Job.State)
	}
	return jd
}

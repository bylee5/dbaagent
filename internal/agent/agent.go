// Package agent wires the dba-agent loops together: enrollment, heartbeat and job polling.
package agent

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/agent/config"
	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/agent/credrotate"
	"github.com/bylee5/dbaagent/internal/agent/diag"
	"github.com/bylee5/dbaagent/internal/agent/engine"
	mongoeng "github.com/bylee5/dbaagent/internal/agent/engine/mongodb"
	mssqleng "github.com/bylee5/dbaagent/internal/agent/engine/mssql"
	mysqleng "github.com/bylee5/dbaagent/internal/agent/engine/mysql"
	pgeng "github.com/bylee5/dbaagent/internal/agent/engine/postgresql"
	"github.com/bylee5/dbaagent/internal/agent/inventory"
	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/logship"
	"github.com/bylee5/dbaagent/internal/agent/major"
	"github.com/bylee5/dbaagent/internal/agent/masking"
	"github.com/bylee5/dbaagent/internal/agent/metrics"
	"github.com/bylee5/dbaagent/internal/agent/mssqlpatch"
	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/agent/sourceproxy"
	"github.com/bylee5/dbaagent/internal/agent/winpkg"
	"github.com/bylee5/dbaagent/internal/agent/winupdate"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/buildinfo"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// outageLogEvery is how often a lasting controller outage is summarized in the log.
const outageLogEvery = 10 * time.Minute

// Options replaces parts of the agent (tests).
type Options struct {
	// Packages is the package manager; nil uses dnf on Linux and none elsewhere.
	Packages pkgmgr.Provider
	// System is the service manager; nil uses systemd on Linux and none elsewhere.
	System pkgjobs.System
	// Probe replaces the exporter /metrics check (tests).
	Probe func(ctx context.Context, port int) error
	// Version replaces buildinfo.Version (tests that simulate an agent update).
	Version string
	// MySQLPaths replaces the MySQL file locations (tests).
	MySQLPaths *mysqleng.Paths
	// MongoPaths replaces the MongoDB file locations (tests).
	MongoPaths *mongoeng.Paths
	// PGPaths overrides the PostgreSQL package paths (tests).
	PGPaths *pgeng.Paths
	// ToolExec runs the tools' --version after tool_update and datadog-agent health (tests);
	// nil runs them.
	ToolExec pkgmgr.Runner
	// DatadogConfig replaces datadog.yaml's path and leaves its owner alone (tests).
	DatadogConfig string
	// MSSQLFind replaces the SQL Server instance discovery (tests).
	MSSQLFind func() ([]mssqleng.Found, error)
	// SecretsDir replaces config.SecretsDir (tests).
	SecretsDir string
	// GOOS is the OS the agent acts as; empty: runtime.GOOS. The end-to-end tests run the
	// Linux agent on Windows development PCs with it.
	GOOS string
}

// Run enrolls if needed, then heartbeats and executes jobs until ctx is canceled.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	return RunWith(ctx, cfg, log, Options{})
}

// RunWith is Run with replaced parts.
func RunWith(ctx context.Context, cfg config.Config, log *slog.Logger, opt Options) error {
	out := newOutage(log, outageLogEvery)
	goos := runtime.GOOS
	if opt.GOOS != "" {
		goos = opt.GOOS
	}
	version := buildinfo.Version
	if opt.Version != "" {
		version = opt.Version
	}
	// exitForRestart ends the process with code 1: the Windows service's recovery actions start
	// it again (docs/windows-mssql.md 3.3)
	exitForRestart := func() { os.Exit(1) }
	if goos == "windows" {
		winupdate.Guard(ctx, cfg.StateDir, version, time.Now, exitForRestart, log)
	}
	if !client.Enrolled(cfg.StateDir) {
		if err := enroll(ctx, cfg, out, log); err != nil {
			return err
		}
	}
	c, err := client.Load(cfg)
	if err != nil {
		return err
	}
	log = log.With("agent", c.AgentID)
	out.log = log

	runner, err := jobrunner.New(c, filepath.Join(cfg.StateDir, "state.db"), log)
	if err != nil {
		return err
	}
	defer runner.Close()
	runner.Register("noop", jobrunner.Noop{})
	pkg, sys := opt.Packages, opt.System
	var msEngine *mssqleng.Engine // set in the SQL Server block below
	// credential_rotate (docs/credential-rotate.md): the engines' accounts and instance locks
	rotators, rotLocks := map[string]credrotate.Rotator{}, map[string]*sync.Mutex{}
	if goos == "windows" && pkg == nil && cfg.RepoBaseURL != "" {
		// the rpmbuilder windows/<ID>/ repositories (docs/windows-mssql.md 4.1)
		pkg = winpkg.New(winpkg.Provider{RepoBaseURL: cfg.RepoBaseURL, WorkDir: filepath.Join(cfg.StateDir, "pkg"), Running: version,
			MSSQL: func(context.Context) string {
				if msEngine == nil {
					return ""
				}
				f, err := msEngine.Pick()
				if err != nil {
					return ""
				}
				return f.Version
			}})
		if sys == nil {
			sys = winpkg.Services{}
		}
	}
	if runtime.GOOS == "linux" { // dnf and systemd are real only on Linux, whatever Options.GOOS says
		if pkg == nil {
			pkg = pkgmgr.NewDnf(cfg.RepoBaseURL, filepath.Join(cfg.StateDir, "tmp"))
		}
		if sys == nil {
			sys = pkgjobs.Systemd{Service: "dba-agent.service"}
		}
	}
	run := opt.ToolExec
	if run == nil {
		run = pkgmgr.ExecRunner
	}
	dd := pkgjobs.Datadog{Path: catalog.DatadogConfig, Owner: "dd-agent", Fetch: c.DatadogConfig, Run: run}
	if opt.DatadogConfig != "" {
		dd.Path, dd.Owner = opt.DatadogConfig, ""
	}
	stopped := pkgjobs.NewStopped(cfg.StateDir) // services stopped on purpose (docs/server-edit.md 4.4)
	monitors := map[string]pkgjobs.Monitor{"datadog-agent": dd,
		"amazon-cloudwatch-agent": pkgjobs.CloudWatch{Dir: catalog.CloudWatchDir, Source: catalog.CloudWatchConfig, Run: run}}
	if goos == "windows" {
		runner.Register("agent_update", winupdate.Update{RepoBaseURL: cfg.RepoBaseURL, StateDir: cfg.StateDir, Running: version,
			Exit: exitForRestart})
	}
	if pkg != nil {
		runner.Register("pkg_versions", pkgjobs.PkgVersions{Pkg: pkg, Compat: c})
		if cmd, ok := pkg.(pkgjobs.InstallCommander); ok && sys != nil {
			runner.Register("agent_update", pkgjobs.AgentUpdate{Pkg: pkg, Cmd: cmd, Sys: sys, Running: version})
		}
		if sys != nil {
			runner.Register("exporter_install", pkgjobs.Exporter{Pkg: pkg, Sys: sys, Probe: opt.Probe, Monitors: monitors, Stopped: stopped})
			runner.Register("exporter_update", pkgjobs.Exporter{Update: true, Pkg: pkg, Sys: sys, Probe: opt.Probe, Monitors: monitors, Stopped: stopped})
		}
	}
	m := metrics.New(version, func() time.Time { return c.Certificate().NotAfter })
	var engines []func(context.Context) *api.Instance
	var ship *mysqleng.Shipper
	var oplogShip *mongoeng.Shipper
	var walShip *pgeng.WALShipper   // PostgreSQL WAL (docs/postgresql.md 7.3)
	var msShip *mssqleng.LogShipper // SQL Server log backups (docs/windows-mssql.md 5.2)
	var scheds []*backupScheduler
	var diagRuns []func(context.Context) // diag policy fetches and trigger watchers
	var logs *logship.Manager            // log analysis (docs/log-collection.md 4)
	for _, b := range loadLastBackups(cfg.StateDir) {
		m.BackupDone(b.Manifest.Engine, b.Manifest.StartedAt, b.Manifest.FinishedAt, b.Manifest.StoredBytes)
	}
	for _, s := range loadRestoreTests(cfg.StateDir) {
		r := s.Result
		m.RestoreTested(r.Engine, r.Source, seconds(r.Seconds), seconds(r.RTOTarget), s.FinishedAt)
	}
	bucket := &bucketOpener{cfg: cfg.Backup}
	source := &sourceOpener{ctx: ctx, up: c, cfg: cfg.Backup}
	box, err := newOutbox(filepath.Join(cfg.StateDir, "outbox"), func(b api.Backup) string { return b.ID }, c.PutBackup, log)
	if err != nil {
		return err
	}
	record := func(b api.Backup) {
		box.Record(b)
		if b.Status == api.BackupOK {
			m.BackupDone(b.Manifest.Engine, b.Manifest.StartedAt, b.Manifest.FinishedAt, b.Manifest.StoredBytes)
			saveLastBackup(cfg.StateDir, b)
		}
	}
	// stores: the bucket, named storages and local directories (docs/backup-redesign.md 8);
	// recordCopies reports a backup whose copies changed (no new backup: no metrics)
	stores := &bstore.Opener{Default: bucket.open}
	recordCopies := box.Record
	storeJobs := bstore.Jobs{Stores: stores, Env: cfg.Env, Host: cfg.Hostname, Record: recordCopies}
	runner.Register("backup_delete", bstore.Delete{Jobs: storeJobs})
	runner.Register("backup_copy", bstore.CopyJob{Jobs: storeJobs})
	runner.Register("storage_check", bstore.Check{Jobs: storeJobs})
	cfgBox, err := newOutbox(filepath.Join(cfg.StateDir, "outbox-config"), func(ch api.ConfigChange) string {
		return ch.DetectedAt.UTC().Format("20060102T150405.000000000Z") + "-" + configfile.SHA256(ch.Path)[:12]
	}, c.PostConfigChange, log)
	if err != nil {
		return err
	}
	// conf backup (docs/conf-backup-redesign.md): the server's policy turns the automatic copies
	// on and off; manual conf backups and the copies backups are taken with work either way
	confPol := &confPolicy{env: cfg.Env, host: cfg.Hostname, file: confPolicyFile(cfg.StateDir), fetch: c.ConfPolicy, log: log}
	// the copies go where the policy says (docs/conf-backup-redesign.md 8): the bucket, a named
	// storage, a local directory (no bucket needed) or both
	watch := &configwatch.Watcher{Bucket: bucket.open, Stores: confStores(stores), Env: cfg.Env, Host: cfg.Hostname,
		StateFile: configwatch.DefaultStateFile(cfg.StateDir), Report: cfgBox.Record,
		Checked: m.ConfigChecked, Changed: m.ConfigChanged, Off: m.ConfigOff, Policy: confPol.Get, Every: cfg.ConfigEvery, Log: log}
	if pkg != nil { // the other packages' conf files (docs/conf-backup-redesign.md 3)
		watch.Targets = configwatch.Catalog{Policy: confPol.Get, Log: log, Installed: func(ctx context.Context, name string) bool {
			n, err := pkg.Installed(ctx, name)
			return err == nil && n != nil
		}}.Targets
	}
	runner.Around = func(ctx context.Context, j api.Job) func() {
		if pkgs := heldPackages(j); len(pkgs) > 0 {
			return watch.HoldPackages(ctx, pkgs, j.ID)
		}
		return nil
	}
	runner.Register("conf_backup", confBackupJob{w: watch})
	runner.Register("conf_delete", confDeleteJob{w: watch, stores: stores, env: cfg.Env, host: cfg.Hostname})
	var units unitControl
	if sys != nil {
		units = sys
	}
	runner.Register("conf_restore", confRestoreJob{w: watch, sys: units})
	// the jobs that hold an instance, by engine: Linux engines and SQL Server fill them
	backup, restore := engine.ByEngine{}, engine.ByEngine{}
	maskers := map[string]masking.Masker{} // docs/masking.md 4
	newScheduler := func(eng string, managed func() bool, do func(context.Context, api.BackupParams, string, jobrunner.Progress) (api.Manifest, error)) *backupScheduler {
		// a server stopped on purpose has no backups until it is started again
		running := func() bool { return managed() && !stopped.Has(eng) }
		sc := &backupScheduler{engine: eng, env: cfg.Env, fetch: c.BackupPolicy,
			managed: running, file: policyFile(cfg.StateDir, eng), log: log,
			run: func(ctx context.Context, p api.BackupPolicy, level string) error {
				bp := scheduledParams(p, level)
				if bp.LocationOf() != api.LocationLocal && bp.Resolved == nil && !cfg.Backup.Enabled() {
					return errors.New("no backup bucket in agent.yaml")
				}
				_, err := do(ctx, bp, "", func(string, float64) {})
				return err
			}}
		scheds = append(scheds, sc)
		return sc
	}
	configApply := configByEngine{} // docs/config-apply.md: one handler per engine
	runner.Register("config_apply", configApply)
	// the job key opens what the controller seals for this agent (secrets in job params)
	key, err := jobkey.Load(cfg.StateDir)
	if err != nil {
		return err
	}
	if pkg != nil && sys != nil {
		paths := mysqleng.DefaultPaths
		if opt.MySQLPaths != nil {
			paths = *opt.MySQLPaths
		}
		tmp := filepath.Join(cfg.StateDir, "tmp")
		if err := os.MkdirAll(tmp, 0o700); err != nil {
			return err
		}
		install, update := engine.ByEngine{}, engine.ByEngine{}
		schedule := newScheduler

		my := &mysqleng.Engine{Pkg: pkg, Sys: sys, Escrow: c, Compat: c, Paths: paths, TmpDir: tmp, Lock: &sync.Mutex{}}
		install[api.EngineMySQL] = mysqleng.Install{Engine: my}
		ship = &mysqleng.Shipper{Engine: my, Bucket: bucket.open, Env: cfg.Env, Host: cfg.Hostname,
			StateFile: filepath.Join(cfg.StateDir, "binlog-shipped.json"), Log: log}
		update[api.EngineMySQL] = mysqleng.Update{Engine: my, Pause: ship.Pause}
		myBackup := mysqleng.Backup{Engine: my, Bucket: bucket.open, Stores: stores, RecordCopy: recordCopies, Log: log,
			Env: cfg.Env, Host: cfg.Hostname, Record: record, Config: configRef(watch, api.EngineMySQL), ConfSet: confSetRef(watch, api.EngineMySQL), ShellHome: filepath.Join(cfg.StateDir, "mysqlsh")}
		backup[api.EngineMySQL] = myBackup
		ship.Enabled = schedule(api.EngineMySQL, my.Managed, myBackup.Do).pitr
		maskers[api.EngineMySQL] = my
		restore[api.EngineMySQL] = mysqleng.Restore{Engine: my, Bucket: bucket.open, Stores: stores, Source: source.open,
			Env: cfg.Env, Host: cfg.Hostname, ShellHome: filepath.Join(cfg.StateDir, "mysqlsh"), Ship: ship}
		engines = append(engines, my.Detect)

		mpaths := mongoeng.DefaultPaths
		if opt.MongoPaths != nil {
			mpaths = *opt.MongoPaths
		}
		mg := &mongoeng.Engine{Pkg: pkg, Sys: sys, Escrow: c, Compat: c, Paths: mpaths, TmpDir: tmp, Lock: &sync.Mutex{}}
		install[api.EngineMongoDB] = mongoeng.Install{Engine: mg}
		oplogShip = &mongoeng.Shipper{Engine: mg, Bucket: bucket.open, Env: cfg.Env, Host: cfg.Hostname,
			StateFile: filepath.Join(cfg.StateDir, "oplog-shipped.json"), Every: cfg.OplogEvery, Log: log}
		update[api.EngineMongoDB] = mongoeng.Update{Engine: mg, Pause: oplogShip.Pause}
		mgBackup := mongoeng.Backup{Engine: mg, Bucket: bucket.open, Stores: stores, RecordCopy: recordCopies, Log: log,
			Env: cfg.Env, Host: cfg.Hostname, Record: record,
			Config: configRef(watch, api.EngineMongoDB), ConfSet: confSetRef(watch, api.EngineMongoDB)}
		backup[api.EngineMongoDB] = mgBackup
		oplogShip.Enabled = schedule(api.EngineMongoDB, mg.Managed, mgBackup.Do).pitr
		maskers[api.EngineMongoDB] = mg
		restore[api.EngineMongoDB] = mongoeng.Restore{Engine: mg, Bucket: bucket.open, Stores: stores, Source: source.open, Env: cfg.Env, Host: cfg.Hostname, Ship: oplogShip}
		engines = append(engines, mg.Detect)
		rotators[api.EngineMySQL], rotLocks[api.EngineMySQL] = mysqleng.Rotator{Engine: my}, my.Lock
		configApply[api.EngineMySQL], configApply[api.EngineMongoDB] = mysqleng.ConfigApply{Engine: my}, mongoeng.ConfigApply{Engine: mg}
		rotators[api.EngineMongoDB], rotLocks[api.EngineMongoDB] = mongoeng.Rotator{Engine: mg}, mg.Lock
		// replica setup and switchover (docs/ha.md 6, 7): MySQL here, PostgreSQL below
		replJobs := map[string]byEngine{
			"repl_account":       {api.EngineMySQL: mysqleng.ReplAccount{Engine: my, Key: key}},
			"replica_start":      {api.EngineMySQL: mysqleng.ReplicaStart{Engine: my, Key: key}},
			"switchover_demote":  {api.EngineMySQL: mysqleng.SwitchoverDemote{Engine: my, Key: key}},
			"switchover_promote": {api.EngineMySQL: mysqleng.SwitchoverPromote{Engine: my, Key: key}},
			"switchover_revert":  {api.EngineMySQL: mysqleng.SwitchoverRevert{Engine: my, Key: key}},
			"failover_backfill":  {api.EngineMySQL: mysqleng.FailoverBackfill{Engine: my, Key: key}},
		}
		// MongoDB member add (docs/ha.md 6.2)
		runner.Register("rs_join", mongoeng.RSJoin{Engine: mg, Key: key})
		runner.Register("rs_member_add", mongoeng.RSMemberAdd{Engine: mg})
		runner.Register("rs_stepdown", mongoeng.RSStepDown{Engine: mg})
		runner.Register("rs_member_remove", mongoeng.RSMemberRemove{Engine: mg})

		// PostgreSQL (docs/postgresql.md): its conf files are backed up from the catalog list
		ppaths := pgeng.DefaultPaths
		if opt.PGPaths != nil {
			ppaths = *opt.PGPaths
		}
		pg := &pgeng.Engine{Pkg: pkg, Sys: sys, Escrow: c, Paths: ppaths, TmpDir: tmp, Lock: &sync.Mutex{}}
		install[api.EnginePostgreSQL] = pgeng.Install{Engine: pg}
		walShip = &pgeng.WALShipper{Engine: pg, Bucket: bucket.open, Env: cfg.Env, Host: cfg.Hostname, Log: log}
		update[api.EnginePostgreSQL] = pgeng.Update{Engine: pg, Pause: walShip.Pause}
		pgBackup := pgeng.Backup{Engine: pg, Bucket: bucket.open, Stores: stores, RecordCopy: recordCopies, Log: log,
			Env: cfg.Env, Host: cfg.Hostname, Record: record, ConfSet: confSetRef(watch, api.EnginePostgreSQL)}
		backup[api.EnginePostgreSQL] = pgBackup
		walShip.Enabled = schedule(api.EnginePostgreSQL, pg.Managed, pgBackup.Do).pitr
		maskers[api.EnginePostgreSQL] = pg
		restore[api.EnginePostgreSQL] = pgeng.Restore{Engine: pg, Bucket: bucket.open, Stores: stores, Source: source.open,
			Env: cfg.Env, Host: cfg.Hostname, Ship: walShip}
		engines = append(engines, pg.Detect)
		replJobs["repl_account"][api.EnginePostgreSQL] = pgeng.ReplAccount{Engine: pg, Key: key}
		replJobs["replica_start"][api.EnginePostgreSQL] = pgeng.ReplicaStart{Engine: pg, Key: key}
		replJobs["switchover_demote"][api.EnginePostgreSQL] = pgeng.SwitchoverDemote{Engine: pg, Key: key}
		replJobs["switchover_promote"][api.EnginePostgreSQL] = pgeng.SwitchoverPromote{Engine: pg, Key: key}
		replJobs["switchover_revert"][api.EnginePostgreSQL] = pgeng.SwitchoverRevert{Engine: pg, Key: key}
		for typ, h := range replJobs {
			runner.Register(typ, h)
		}
		rotators[api.EnginePostgreSQL], rotLocks[api.EnginePostgreSQL] = pgeng.Rotator{Engine: pg}, pg.Lock
		configApply[api.EnginePostgreSQL] = pgeng.ConfigApply{Engine: pg}

		if watch != nil {
			watch.Files = []configwatch.File{{Engine: api.EngineMySQL, Path: paths.MyCnf, Managed: my.Managed},
				{Engine: api.EngineMongoDB, Path: mpaths.Conf, Managed: mg.Managed}}
		}

		// the tools that come with the engines; backup tools change under the instance lock
		locks := map[string]*sync.Mutex{api.EngineMySQL: my.Lock, api.EngineMongoDB: mg.Lock, api.EnginePostgreSQL: pg.Lock}
		runner.Register("conf_restore", confRestoreJob{w: watch, sys: units, Locks: locks})
		tools := pkgjobs.ToolUpdate{Pkg: pkg, Compat: c, Exec: opt.ToolExec, Locks: locks,
			VersionCmd: map[string][]string{
				"mysql-shell":   {paths.Mysqlsh, "--version"},
				"mongodb-tools": {filepath.Join(mpaths.ToolsBin, "mongodump"), "--version"},
				"mongosh":       {"mongosh", "--version"},
				"mysqltop":      {"/usr/local/bin/mysqltop", "--version"},
				"mongodbtop":    {"/usr/local/bin/mongodbtop", "--version"},
				"postgresqltop": {"/usr/local/bin/postgresqltop", "--version"},
				"aws-cli-v2":    {"/usr/local/bin/aws", "--version"},
			}}
		runner.Register("tool_update", tools)
		tools.Install = true
		runner.Register("tool_install", tools)

		// server changes (docs/server-edit.md 6): exporters that need a DB account are pointed
		// at the server by their engine; stops are recorded so they raise no alert
		runner.Register("exporter_install", pkgjobs.Exporter{Pkg: pkg, Sys: sys, Probe: opt.Probe,
			DB: map[string]pkgjobs.DBExporter{api.EngineMySQL: my, api.EngineMongoDB: mg, api.EnginePostgreSQL: pg}, Monitors: monitors, Stopped: stopped})
		runner.Register("service", pkgjobs.Service{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks, Probe: opt.Probe,
			Monitors: monitors, Alive: map[string]func(context.Context) error{api.EngineMySQL: my.Ping, api.EngineMongoDB: mg.Ping}})
		runner.Register("tool_remove", pkgjobs.Remove{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks})
		runner.Register("exporter_remove", pkgjobs.Remove{Exporter: true, Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks})
		runner.Register("engine_remove", pkgjobs.EngineRemove{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks,
			Configs: map[string]string{api.EngineMySQL: paths.MyCnf, api.EngineMongoDB: mpaths.Conf, api.EnginePostgreSQL: ppaths.Conf},
			Kept: map[string][]string{api.EngineMySQL: {"/data/mysql", paths.Secrets},
				api.EngineMongoDB:    {"/data/mongodb", "/etc/mongodb/keyfile", mpaths.Secrets},
				api.EnginePostgreSQL: {"/data/postgresql", ppaths.Secrets}}})

		// major upgrades (docs/major-upgrade.md): upgrade_check only reads
		mj := major.Handler{Pkg: pkg, Sys: sys, Compat: c, Locks: locks, Probe: opt.Probe, TmpDir: tmp,
			FreeBytes: major.FreeBytes, Engines: map[string]major.Engine{
				api.EngineMySQL:      mysqleng.Major{Engine: my, Pause: ship.Pause},
				api.EngineMongoDB:    mongoeng.Major{Engine: mg, Pause: oplogShip.Pause},
				api.EnginePostgreSQL: pgeng.MajorUp{Engine: pg, Pause: walShip.Pause, Forget: walShip.ForgetSystemID}}}
		runner.Register("major_upgrade", mj)
		mj.Check = true
		runner.Register("upgrade_check", mj)
		runner.Register("mongodb_fcv", mongoeng.FCV{Engine: mg})

		// log analysis (docs/log-collection.md 4): file locations come from the engines' conf files
		logFiles := func(src string) (string, error) {
			switch api.LogSourceEngine(src) {
			case api.EngineMySQL:
				if !my.Managed() {
					return "", logship.ErrNoEngine
				}
				if src == api.LogSrcMySQLBinlog {
					return my.BinlogIndex()
				}
				fs, err := my.LogFiles()
				if err != nil {
					return "", err
				}
				return fs[src], nil
			case api.EngineMongoDB:
				if !mg.Managed() {
					return "", logship.ErrNoEngine
				}
				if src == api.LogSrcMongoOplog {
					return "", nil // read with the admin connection
				}
				return mg.LogFile()
			case api.EnginePostgreSQL:
				if !pg.Managed() {
					return "", logship.ErrNoEngine
				}
				return pg.LogFile()
			}
			return "", logship.ErrNoEngine
		}
		auditVars := my.AuditVars // called only while a MySQL log source runs
		_, jerr := exec.LookPath("journalctl")
		if logs, err = logship.New(logship.Options{Env: cfg.Env, Host: cfg.Hostname, StateDir: cfg.StateDir, Client: c,
			Files: logFiles, Journal: jerr == nil, Log: log, Register: m.Register, Backup: cfg.Backup, Mongo: mg.AdminClient, AuditVars: auditVars,
			PGPrefix: pg.LogPrefix, PGLocation: pg.LogLocation}); err != nil {
			log.Error("log analysis off: cannot open its state", "err", err)
			logs = nil
		}
		runner.Register(api.JobLogSourceCheck, logship.CheckJob{M: logs})
		runner.Register(api.JobLogSourceBrowse, logship.BrowseJob{M: logs})

		// diagnostic captures (docs/diag.md): bundles go to the controller through their outbox
		diagDir := filepath.Join(cfg.StateDir, "outbox-diag")
		diagBox, err := newOutbox(diagDir, func(d api.DiagCapture) string { return d.ID }, c.PostDiagCapture, log)
		if err != nil {
			return err
		}
		capt := &diag.Capturer{Env: cfg.Env, Host: cfg.Hostname, StateDir: cfg.StateDir, Log: log, Done: m.DiagCaptured,
			Report: func(d api.DiagCapture) { diagBox.Record(d); pruneDiagBox(diagDir, log) }}
		ready := func(eng string, managed func() bool) func() bool {
			return func() bool { return managed() && !stopped.Has(eng) }
		}
		diagEngines := map[string]*diag.Engine{
			api.EngineMySQL: {Name: api.EngineMySQL, Process: "mysqld", Ready: ready(api.EngineMySQL, my.Managed),
				Connect: diag.MySQL{Open: my.OpenDB}.Connect},
			api.EngineMongoDB: {Name: api.EngineMongoDB, Process: "mongod", Ready: ready(api.EngineMongoDB, mg.Managed),
				Connect: diag.Mongo{Open: mg.AdminClient}.Connect},
			api.EnginePostgreSQL: {Name: api.EnginePostgreSQL, Process: "postgres", Ready: ready(api.EnginePostgreSQL, pg.Managed),
				Connect: diag.Postgres{Rows: pg.DiagRows}.Connect},
		}
		diagPolicies := map[string]*diag.Policy{}
		for _, eng := range []string{api.EngineMySQL, api.EngineMongoDB, api.EnginePostgreSQL} {
			pol := &diag.Policy{Default: api.DefaultDiagPolicy(cfg.Env, cfg.Hostname, eng), File: diag.PolicyFile(cfg.StateDir, eng),
				Fetch: func(ctx context.Context) (api.DiagPolicy, error) { return c.DiagPolicy(ctx, eng) }, Log: log}
			diagPolicies[eng] = pol
			w := &diag.Watcher{Engine: diagEngines[eng], Policy: pol, Cap: capt, Up: m.DiagTriggerUp, Log: log}
			diagRuns = append(diagRuns, pol.Loop, w.Run)
		}
		diagRuns = append(diagRuns, func(ctx context.Context) { diagBox.loop(ctx, time.Minute) })
		runner.Register("diag_capture", diag.Job{Cap: capt, Engines: diagEngines, Policies: diagPolicies})

		// the jobs that hold the instance and may change its configuration file
		runner.Register("install", install)
		runner.Register("update", update)
	}

	// SQL Server (docs/windows-mssql.md 5): Windows hosts, or a test server set in agent.yaml
	if goos == "windows" || cfg.MSSQL.Server != "" {
		secrets := config.SecretsDir
		if opt.SecretsDir != "" {
			secrets = opt.SecretsDir
		}
		find := opt.MSSQLFind
		if find == nil {
			find = mssqleng.FindInstances
		}
		ms := &mssqleng.Engine{Instance: cfg.MSSQL.Instance, Server: cfg.MSSQL.Server, Secrets: filepath.Join(secrets, "mssql.cnf"),
			Escrow: c, Lock: &sync.Mutex{}, Find: find, BackupDir: cfg.MSSQL.BackupDir, LocalDir: cfg.MSSQL.BackupDirLocal}
		if cfg.RepoBaseURL != "" { // the patches that fit the instance (docs/mssql-patch.md 4.1)
			ms.Patches = (&mssqlpatch.Cache{Repo: mssqlpatch.Repo{BaseURL: cfg.RepoBaseURL}}).Patches
		}
		msEngine = ms
		runner.Register("mssql_adopt", mssqleng.Adopt{Engine: ms, Key: key})
		if goos == "windows" { // CU and GDR with Microsoft's installer (docs/mssql-patch.md 4.3)
			runner.Register("mssql_patch", mssqleng.Patch{Engine: ms, Repo: mssqlpatch.Repo{BaseURL: cfg.RepoBaseURL},
				Dir: filepath.Join(cfg.StateDir, "patch"), Services: msServices(sys)})
			// a new instance from the install media (docs/mssql-install.md 4)
			runner.Register("mssql_install", mssqleng.Install{Engine: ms, Repo: mssqlpatch.Repo{BaseURL: cfg.RepoBaseURL},
				Dir: filepath.Join(cfg.StateDir, "install"), Services: msServices(sys)})
		}
		if pkg != nil && sys != nil { // the Windows packages (docs/windows-mssql.md 4)
			msLocks := map[string]*sync.Mutex{api.EngineMSSQL: ms.Lock}
			runner.Register("exporter_install", pkgjobs.Exporter{Pkg: pkg, Sys: sys, Probe: opt.Probe,
				DB: map[string]pkgjobs.DBExporter{api.EngineMSSQL: mssqleng.Exporter{Engine: ms, Sys: sys}}, Monitors: monitors, Stopped: stopped})
			runner.Register("service", pkgjobs.Service{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: msLocks, Probe: opt.Probe,
				Monitors: monitors})
			runner.Register("exporter_remove", pkgjobs.Remove{Exporter: true, Pkg: pkg, Sys: sys, Stopped: stopped, Locks: msLocks})
			runner.Register("tool_remove", pkgjobs.Remove{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: msLocks})
			tools := pkgjobs.ToolUpdate{Pkg: pkg, Compat: c, Exec: opt.ToolExec, Locks: msLocks,
				VersionCmd: map[string][]string{"mssqltop": {filepath.Join(os.Getenv("ProgramFiles"), "mssqltop", "mssqltop.exe"), "--version"}}}
			runner.Register("tool_update", tools)
			tools.Install = true
			runner.Register("tool_install", tools)
		}
		engines = append(engines, ms.Detect)
		configApply[api.EngineMSSQL] = mssqleng.ConfigApply{Engine: ms, Services: msServices(sys)}
		maskers[api.EngineMSSQL] = ms
		rotators[api.EngineMSSQL], rotLocks[api.EngineMSSQL] = mssqleng.Rotator{X: mssqleng.Exporter{Engine: ms, Sys: sys}}, ms.Lock
		msShip = &mssqleng.LogShipper{Engine: ms, Bucket: bucket.open, Env: cfg.Env, Host: cfg.Hostname,
			StateFile: filepath.Join(cfg.StateDir, "mssql-log-shipped.json"), Log: log}
		msBackup := mssqleng.Backup{Engine: ms, Bucket: bucket.open, Stores: stores, Env: cfg.Env, Host: cfg.Hostname,
			Record: record, RecordCopy: recordCopies, ConfSet: confSetRef(watch, api.EngineMSSQL), Log: log}
		backup[api.EngineMSSQL] = msBackup
		if watch != nil { // the settings as a virtual file in the file backup (docs/windows-mssql.md 5.4)
			watch.Files = append(watch.Files, configwatch.File{Engine: api.EngineMSSQL, Path: mssqleng.ConfigFile,
				Managed: ms.Managed, Read: ms.ConfigText})
		}
		msShip.Enabled = newScheduler(api.EngineMSSQL, ms.Managed, msBackup.Do).pitr
		restore[api.EngineMSSQL] = mssqleng.Restore{Engine: ms, Bucket: bucket.open, Stores: stores, Source: source.open,
			Env: cfg.Env, Host: cfg.Hostname, Ship: msShip}

		// log collection (docs/windows-mssql.md 7): ERRORLOG and SQLAGENT.OUT as files, the XE
		// slow session and a running audit through SQL Server, and the Windows event log
		if logs == nil {
			msFiles := func(src string) (string, error) {
				if api.LogSourceEngine(src) != api.EngineMSSQL || !ms.Managed() {
					return "", logship.ErrNoEngine
				}
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				el, al, err := ms.ErrorLogs(ctx)
				if errors.Is(err, mssqleng.ErrRemote) {
					return "", logship.ErrNoEngine
				}
				switch {
				case err != nil:
					return "", err
				case src == api.LogSrcMSSQLError:
					return el, nil
				case src == api.LogSrcMSSQLAgent && al != "":
					return al, nil
				}
				return "", logship.ErrNoEngine
			}
			msDB := func(ctx context.Context) (*sql.DB, error) {
				if !ms.Managed() {
					return nil, logship.ErrNoEngine
				}
				return ms.LogDB(ctx)
			}
			if logs, err = logship.New(logship.Options{Env: cfg.Env, Host: cfg.Hostname, StateDir: cfg.StateDir, Client: c,
				Files: msFiles, MSSQL: msDB, EventLog: goos == "windows", Log: log, Register: m.Register,
				Backup: cfg.Backup}); err != nil {
				log.Error("log collection off: cannot open its state", "err", err)
				logs = nil
			}
			runner.Register(api.JobLogSourceCheck, logship.CheckJob{M: logs})
			runner.Register(api.JobLogSourceBrowse, logship.BrowseJob{M: logs})
		}
	}
	if len(backup) > 0 {
		runner.Register("backup", backup)
		runner.Register("restore", masking.Handler{Restore: restore, Maskers: maskers})
		runner.Register("restore_test", restoreTest{restore: restore, host: cfg.Hostname, stateDir: cfg.StateDir,
			done: m.RestoreTested, log: log, now: time.Now})
	}

	if len(rotators) > 0 {
		runner.Register("credential_rotate", credrotate.Handler{Engines: rotators, Escrow: c, Locks: rotLocks})
		runner.Register("secret_restore", credrotate.Restore{Engines: rotators, Escrow: c, Locks: rotLocks})
		runner.Register("credential_reset", credrotate.Reset{Engines: rotators, Escrow: c, Locks: rotLocks})
	}

	out.onState = m.Contact
	if ship != nil {
		m.PITRLag(api.EngineMySQL, ship.Lag)
	}
	if oplogShip != nil {
		m.PITRLag(api.EngineMongoDB, oplogShip.Lag)
	}
	if walShip != nil {
		m.PITRLag(api.EnginePostgreSQL, walShip.Lag)
	}
	if msShip != nil {
		m.PITRLag(api.EngineMSSQL, msShip.Lag)
		m.LogChainBroken(msShip.Broken)
	}
	metricsPort := 0
	var metricsLn net.Listener
	if cfg.MetricsListen != "" {
		if metricsLn, metricsPort, err = metrics.Listen(cfg.MetricsListen); err != nil {
			// not fatal: jobs and backups matter more than metrics; Prometheus shows the target down
			log.Error("metrics listener", "addr", cfg.MetricsListen, "err", err)
		}
	}
	oldDirs := &bstore.OldDirs{}
	findOld := oldDirs.Find
	if msEngine != nil { // and the databases in-place restores renamed aside
		findOld = func(ins []api.Instance) []api.OldDir { return append(oldDirs.Find(ins), mssqleng.OldDatabases(ins)...) }
	}
	col := inventory.Collector{GOOS: goos, Pkg: pkg, MetricsPort: metricsPort, Engines: engines, Stopped: stopped.Has, OldDirs: findOld,
		JobKey: key.Recipient()}
	if goos == "windows" {
		col.Reboot = mssqlpatch.RebootPending
	}
	if watch != nil {
		col.ConfFiles = watch.Candidates
	}
	var cleanup jobrunner.Handler = bstore.Cleanup{Dirs: oldDirs, Instances: func(ctx context.Context) []api.Instance {
		var out []api.Instance
		for _, detect := range engines {
			if in := detect(ctx); in != nil {
				out = append(out, *in)
			}
		}
		return out
	}}
	if msEngine != nil {
		cleanup = mssqleng.Cleanup{Engine: msEngine, Next: cleanup}
	}
	runner.Register("restore_cleanup", cleanup)
	if pkg != nil {
		col.Latest = &inventory.Latest{Pkg: pkg}
	}
	if sys != nil {
		col.Units = sys
	}
	invNow := make(chan struct{}, 1)
	runner.OnDone = func(jobType string, st api.JobState) {
		m.JobDone(jobType, string(st))
		select { // jobs change packages and services: report the inventory soon
		case invNow <- struct{}{}:
		default:
		}
	}

	// When polling stops for good (certificate revoked or superseded) the heartbeat must stop
	// too; otherwise Run would wait for it forever and the agent would hang without working.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	if metricsLn != nil {
		wg.Add(1)
		go func() { defer wg.Done(); m.Serve(ctx, metricsLn, log) }()
	}
	wg.Add(5)
	go func() { defer wg.Done(); box.loop(ctx, time.Minute) }()
	go func() { defer wg.Done(); cfgBox.loop(ctx, time.Minute) }()
	if watch != nil {
		wg.Add(2)
		go func() { defer wg.Done(); confPol.loop(ctx) }()
		go func() { defer wg.Done(); watch.Run(ctx) }()
	}
	if ship != nil {
		wg.Add(1)
		go func() { defer wg.Done(); ship.Run(ctx, 30*time.Second) }()
	}
	if oplogShip != nil {
		wg.Add(1)
		go func() { defer wg.Done(); oplogShip.Run(ctx, 30*time.Second) }()
	}
	if walShip != nil {
		wg.Add(1)
		go func() { defer wg.Done(); walShip.Run(ctx, 30*time.Second) }()
	}
	if msShip != nil { // a log backup every 5 minutes: the RPO (docs/windows-mssql.md 5.2)
		wg.Add(1)
		go func() { defer wg.Done(); msShip.Run(ctx, cfg.MSSQL.LogEveryOr(5*time.Minute)) }()
	}
	for _, sc := range scheds {
		wg.Add(1)
		go func() { defer wg.Done(); sc.loop(ctx) }()
	}
	for _, run := range diagRuns {
		wg.Add(1)
		go func() { defer wg.Done(); run(ctx) }()
	}
	if logs != nil {
		wg.Add(1)
		go func() { defer wg.Done(); logs.Run(ctx) }()
	}
	go func() { defer wg.Done(); inventoryLoop(ctx, c, col, cfg.InventoryInterval, invNow, log) }()
	go func() { defer wg.Done(); heartbeatLoop(ctx, c, runner, version, goos, cfg.HeartbeatInterval, out, log) }()
	go func() { defer wg.Done(); renewLoop(ctx, c, cfg.CertRenewCheck, out, log) }()
	// after the heartbeat starts: a resumed agent_update may wait for dnf to finish
	runner.Recover(ctx)
	err = pollLoop(ctx, c, runner, cfg.PollWait, out)
	cancel()
	wg.Wait()
	return err
}

// enroll retries inside the process while the controller is unreachable, instead of exiting
// and letting systemd restart the agent every few seconds. A refusal by the controller
// (used token, wrong hostname/env, CA mismatch) and an empty bootstrap_token are final and
// are returned.
func enroll(ctx context.Context, cfg config.Config, out *outage, log *slog.Logger) error {
	log.Info("not enrolled; enrolling", "controller", cfg.ControllerURL, "host", cfg.Hostname, "env", cfg.Env)
	b := newBackoff(5*time.Second, 5*time.Minute)
	for {
		err := client.Enroll(ctx, cfg)
		if err == nil {
			out.ok()
			log.Info("enrolled; bootstrap_token is no longer needed and can be removed from agent.yaml")
			return nil
		}
		if errors.Is(err, client.ErrEnrollRejected) || errors.Is(err, client.ErrNoToken) || ctx.Err() != nil {
			return err
		}
		out.fail("enroll", err)
		if !sleep(ctx, b.next()) {
			return ctx.Err()
		}
	}
}

func heartbeatLoop(ctx context.Context, c *client.Client, r *jobrunner.Runner, version, goos string, every time.Duration, out *outage, log *slog.Logger) {
	send := func() {
		resp, err := c.Heartbeat(ctx, api.HeartbeatRequest{
			AgentVersion: version, OS: goos, Arch: runtime.GOARCH, RunningJobs: r.Running(),
		})
		switch {
		case err == nil:
		case ctx.Err() != nil:
			return
		case errors.Is(err, client.ErrUnauthorized):
			// not an outage: the controller answered. pollLoop sees the same answer and stops Run.
			log.Error("controller rejected the agent certificate", "err", err)
			return
		default:
			out.fail("heartbeat", err)
			return
		}
		out.ok()
		if skew := time.Since(resp.ServerTime); skew > time.Minute || skew < -time.Minute {
			log.Warn("clock skew with controller", "skew", skew.Round(time.Second).String())
		}
	}
	send()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			send()
		}
	}
}

// pollLoop runs one job at a time. Per-instance locking (DESIGN 5.2) comes with engine handlers.
func pollLoop(ctx context.Context, c *client.Client, r *jobrunner.Runner, wait time.Duration, out *outage) error {
	b := newBackoff(time.Second, time.Minute)
	for ctx.Err() == nil {
		j, err := c.NextJob(ctx, wait)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if errors.Is(err, client.ErrUnauthorized) {
				return err // revoked or superseded certificate: a human must re-enroll
			}
			out.fail("poll", err)
			sleep(ctx, b.next())
			continue
		}
		b.reset()
		out.ok()
		if j != nil {
			r.Execute(ctx, *j)
		}
	}
	return ctx.Err()
}

// renewWarnLeft is the remaining lifetime below which a failed renewal is logged every time:
// an agent whose certificate expires must be re-enrolled with a new bootstrap token.
const renewWarnLeft = 7 * 24 * time.Hour

// needsRenewal reports whether less than a third of the certificate's lifetime is left.
func needsRenewal(notBefore, notAfter, now time.Time) bool {
	return notAfter.Sub(now) < notAfter.Sub(notBefore)/3
}

// renewLoop renews the client certificate before it expires (DESIGN 3.1). With the default
// 90-day certificate it renews when 30 days are left, so an outage of weeks is survived.
func renewLoop(ctx context.Context, c *client.Client, every time.Duration, out *outage, log *slog.Logger) {
	b := newBackoff(time.Minute, every)
	wait := time.Duration(0)
	for sleep(ctx, wait) {
		wait = every
		leaf := c.Certificate()
		if !needsRenewal(leaf.NotBefore, leaf.NotAfter, time.Now()) {
			b.reset()
			continue
		}
		err := c.Renew(ctx)
		switch {
		case err == nil:
			b.reset()
			log.Info("client certificate renewed", "not_after", c.Certificate().NotAfter)
			continue
		case ctx.Err() != nil:
			return
		case errors.Is(err, client.ErrUnauthorized):
			return // pollLoop stops the agent
		}
		left := time.Until(leaf.NotAfter)
		if left < renewWarnLeft {
			log.Error("client certificate renewal failed; it expires soon and the agent will then need a new bootstrap token",
				"err", err, "expires_in", left.Round(time.Minute).String())
		} else {
			out.fail("cert renew", err)
		}
		wait = min(b.next(), every)
	}
}

// inventoryRefresh resends an unchanged inventory so the controller's inventory_at stays recent.
const inventoryRefresh = time.Hour

// inventoryLoop sends the inventory at start, after every job and every interval, whenever it
// changed (and hourly regardless).
func inventoryLoop(ctx context.Context, c *client.Client, col inventory.Collector, every time.Duration, now <-chan struct{}, log *slog.Logger) {
	var last []byte
	var lastSent time.Time
	send := func() {
		inv := col.Collect(ctx)
		b, _ := json.Marshal(inv)
		if bytes.Equal(b, last) && time.Since(lastSent) < inventoryRefresh {
			return
		}
		if err := c.PutInventory(ctx, inv); err != nil {
			if ctx.Err() == nil {
				log.Debug("inventory not sent; retrying later", "err", err)
			}
			return
		}
		last, lastSent = b, time.Now()
	}
	send()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-now:
		}
		send()
	}
}

// sourceOpener starts the source proxy on first use (DESIGN 3.4) and grants a job its source.
type sourceOpener struct {
	ctx context.Context // the agent's: the proxy lives as long as the agent
	up  sourceproxy.Upstream
	cfg s3store.Config
	mu  sync.Mutex
	px  *sourceproxy.Proxy
}

func (s *sourceOpener) open(ctx context.Context, jobID string) (*s3store.Store, []string, func(), error) {
	s.mu.Lock()
	if s.px == nil {
		bucket := s.cfg.Bucket
		if bucket == "" {
			bucket = "source"
		}
		region := s.cfg.Region
		if region == "" {
			region = "us-east-1"
		}
		px, err := sourceproxy.Start(s.ctx, s.up, bucket, region)
		if err != nil {
			s.mu.Unlock()
			return nil, nil, nil, err
		}
		s.px = px
	}
	px := s.px
	s.mu.Unlock()
	acc, release := px.Grant(jobID)
	st, err := acc.Store(ctx)
	if err != nil {
		release()
		return nil, nil, nil, err
	}
	return st, acc.Env(), release, nil
}

// scheduledParams are the params of a scheduled backup of level (full or incremental).
func scheduledParams(p api.BackupPolicy, level string) api.BackupParams {
	return api.BackupParams{Engine: p.Engine, Threads: p.Threads, Kind: api.BackupAuto, Method: p.Method, Level: level,
		Location: p.Location, Storage: p.Storage, Resolved: p.Resolved, LocalPath: p.LocalPath, LocalKeep: p.LocalKeep,
		LocalMaxGB: p.LocalMaxGB, IncrMax: p.IncrMax}
}

// bucketOpener connects to the backup bucket on first use and keeps the client.
type bucketOpener struct {
	cfg s3store.Config
	mu  sync.Mutex
	st  *s3store.Store
}

func (b *bucketOpener) open(ctx context.Context) (*s3store.Store, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.st != nil {
		return b.st, nil
	}
	if !b.cfg.Enabled() {
		return nil, errors.New("no backup bucket in agent.yaml (backup.bucket)")
	}
	st, err := s3store.New(ctx, b.cfg)
	if err != nil {
		return nil, err
	}
	b.st = st
	return st, nil
}

// configRef gives a backup the copy of the configuration file it was taken with (DESIGN 8.2):
// the latest automatic copy while the conf policy is on, else a copy taken now and kept with the
// backup (docs/conf-backup-redesign.md 4.3).
func configRef(w *configwatch.Watcher, engine string) func(context.Context) (string, string) {
	if w == nil {
		return nil
	}
	return func(ctx context.Context) (string, string) {
		if !w.Enabled() {
			r, _, err := w.Snapshot(ctx, engine, api.ConfBackup, "")
			if err != nil {
				w.Log.Warn("config copy for the backup manifest", "engine", engine, "err", err)
			}
			return r.SHA256, r.Key
		}
		r, err := w.Check(ctx, engine)
		if err != nil {
			w.Log.Warn("config check for the backup manifest", "engine", engine, "err", err)
		}
		return r.SHA256, r.Key
	}
}

// confSetRef gives a backup the copies of its engine's and exporter's conf files
// (docs/conf-backup-redesign.md 4.3): the latest automatic copies while the conf policy is on,
// else copies taken now and kept with the backup.
func confSetRef(w *configwatch.Watcher, engine string) func(context.Context) []api.ConfRef {
	if w == nil {
		return nil
	}
	pkgs := []string{engine}
	for _, e := range catalog.Exporters {
		if e.Engine == engine {
			pkgs = append(pkgs, e.Package)
		}
	}
	return func(ctx context.Context) []api.ConfRef {
		if w.Enabled() {
			return w.Refs(ctx, pkgs)
		}
		in := map[string]bool{}
		for _, p := range pkgs {
			in[p] = true
		}
		cs, err := w.Snapshots(ctx, func(f configwatch.File) bool {
			p := f.Package
			if p == "" {
				p = f.Engine
			}
			return in[p]
		}, api.ConfBackup, "")
		if err != nil {
			w.Log.Warn("conf copies for the backup manifest", "engine", engine, "err", err)
		}
		var out []api.ConfRef
		for _, c := range cs {
			p := c.File.Package
			if p == "" {
				p = c.File.Engine
			}
			out = append(out, api.ConfRef{Package: p, Path: c.File.Path, Key: c.Ref.Key, SHA256: c.Ref.SHA256})
		}
		return out
	}
}

// heldPackages are the packages whose conf files a job may change: their changes found while it
// runs, or right after, are the job's (docs/conf-backup-redesign.md 4.1). Backups and the jobs
// that only read are not listed: a change made by hand meanwhile stays by hand.
func heldPackages(j api.Job) []string {
	var p struct {
		Engine   string `json:"engine"`
		Exporter string `json:"exporter"`
		Program  string `json:"program"`
		Tool     string `json:"tool"`
		Package  string `json:"package"`
	}
	_ = json.Unmarshal(j.Params, &p)
	pkgOf := func(name string) string {
		if e, ok := catalog.ExporterByName(name); ok {
			return e.Package
		}
		return name
	}
	var out []string
	add := func(name string) {
		if name != "" {
			out = append(out, pkgOf(name))
		}
	}
	switch j.Type {
	case "install", "update", "restore", "restore_test", "major_upgrade", "engine_remove":
		add(p.Engine)
		add(p.Program)
	case "exporter_install", "exporter_update", "exporter_remove":
		add(p.Exporter)
		add(p.Program)
	case "tool_install", "tool_update", "tool_remove":
		add(p.Tool)
		add(p.Program)
	case "agent_update":
		add(catalog.AgentPackage)
	case "config_apply", "replica_start", "rs_join", "switchover_demote", "switchover_promote", "switchover_revert": // docs/config-apply.md: the file it changes is the job's
		add(p.Engine)
	case "conf_restore": // the copy it writes is the job's (docs/conf-backup-redesign.md 13)
		if p.Package != "" {
			out = append(out, p.Package)
		}
	}
	return out
}

// msServices is the service control config_apply restarts SQL Server with: only the Windows
// service manager (a test server set in agent.yaml has none).
func msServices(sys pkgjobs.System) mssqleng.ServiceControl {
	if s, ok := sys.(winpkg.Services); ok {
		return s
	}
	return nil
}

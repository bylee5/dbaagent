// Package agent wires the dba-agent loops together: enrollment, heartbeat and job polling.
package agent

import (
	"bytes"
	"context"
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
	"github.com/bylee5/dbaagent/internal/agent/diag"
	"github.com/bylee5/dbaagent/internal/agent/engine"
	mongoeng "github.com/bylee5/dbaagent/internal/agent/engine/mongodb"
	mysqleng "github.com/bylee5/dbaagent/internal/agent/engine/mysql"
	"github.com/bylee5/dbaagent/internal/agent/inventory"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/logship"
	"github.com/bylee5/dbaagent/internal/agent/major"
	"github.com/bylee5/dbaagent/internal/agent/metrics"
	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/agent/sourceproxy"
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
	// ToolExec runs the tools' --version after tool_update and datadog-agent health (tests);
	// nil runs them.
	ToolExec pkgmgr.Runner
	// DatadogConfig replaces datadog.yaml's path and leaves its owner alone (tests).
	DatadogConfig string
}

// Run enrolls if needed, then heartbeats and executes jobs until ctx is canceled.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	return RunWith(ctx, cfg, log, Options{})
}

// RunWith is Run with replaced parts.
func RunWith(ctx context.Context, cfg config.Config, log *slog.Logger, opt Options) error {
	out := newOutage(log, outageLogEvery)
	version := buildinfo.Version
	if opt.Version != "" {
		version = opt.Version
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
	if runtime.GOOS == "linux" {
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
	monitors := map[string]pkgjobs.Monitor{"datadog-agent": dd}
	if pkg != nil {
		runner.Register("pkg_versions", pkgjobs.PkgVersions{Pkg: pkg, Compat: c})
		if cmd, ok := pkg.(pkgjobs.InstallCommander); ok && sys != nil {
			runner.Register("agent_update", pkgjobs.AgentUpdate{Pkg: pkg, Cmd: cmd, Sys: sys, Running: version})
		}
		if sys != nil {
			runner.Register("exporter_install", pkgjobs.Exporter{Pkg: pkg, Sys: sys, Probe: opt.Probe, Monitors: monitors})
			runner.Register("exporter_update", pkgjobs.Exporter{Update: true, Pkg: pkg, Sys: sys, Probe: opt.Probe, Monitors: monitors})
		}
	}
	m := metrics.New(version, func() time.Time { return c.Certificate().NotAfter })
	var engines []func(context.Context) *api.Instance
	var ship *mysqleng.Shipper
	var oplogShip *mongoeng.Shipper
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
	stopped := pkgjobs.NewStopped(cfg.StateDir) // services stopped on purpose (docs/server-edit.md 4.4)
	if pkg != nil && sys != nil {
		paths := mysqleng.DefaultPaths
		if opt.MySQLPaths != nil {
			paths = *opt.MySQLPaths
		}
		tmp := filepath.Join(cfg.StateDir, "tmp")
		if err := os.MkdirAll(tmp, 0o700); err != nil {
			return err
		}
		install, update, backup, restore := engine.ByEngine{}, engine.ByEngine{}, engine.ByEngine{}, engine.ByEngine{}
		schedule := func(eng string, managed func() bool, do func(context.Context, api.BackupParams, string, jobrunner.Progress) (api.Manifest, error)) *backupScheduler {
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

		my := &mysqleng.Engine{Pkg: pkg, Sys: sys, Escrow: c, Compat: c, Paths: paths, TmpDir: tmp, Lock: &sync.Mutex{}}
		install[api.EngineMySQL] = mysqleng.Install{Engine: my}
		ship = &mysqleng.Shipper{Engine: my, Bucket: bucket.open, Env: cfg.Env, Host: cfg.Hostname,
			StateFile: filepath.Join(cfg.StateDir, "binlog-shipped.json"), Log: log}
		update[api.EngineMySQL] = mysqleng.Update{Engine: my, Pause: ship.Pause}
		myBackup := mysqleng.Backup{Engine: my, Bucket: bucket.open, Stores: stores, RecordCopy: recordCopies, Log: log,
			Env: cfg.Env, Host: cfg.Hostname, Record: record, Config: configRef(watch, api.EngineMySQL), ConfSet: confSetRef(watch, api.EngineMySQL), ShellHome: filepath.Join(cfg.StateDir, "mysqlsh")}
		backup[api.EngineMySQL] = myBackup
		ship.Enabled = schedule(api.EngineMySQL, my.Managed, myBackup.Do).pitr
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
		restore[api.EngineMongoDB] = mongoeng.Restore{Engine: mg, Bucket: bucket.open, Stores: stores, Source: source.open, Env: cfg.Env, Host: cfg.Hostname, Ship: oplogShip}
		engines = append(engines, mg.Detect)

		if watch != nil {
			watch.Files = []configwatch.File{{Engine: api.EngineMySQL, Path: paths.MyCnf, Managed: my.Managed},
				{Engine: api.EngineMongoDB, Path: mpaths.Conf, Managed: mg.Managed}}
		}

		// the tools that come with the engines; backup tools change under the instance lock
		locks := map[string]*sync.Mutex{api.EngineMySQL: my.Lock, api.EngineMongoDB: mg.Lock}
		runner.Register("conf_restore", confRestoreJob{w: watch, sys: units, Locks: locks})
		tools := pkgjobs.ToolUpdate{Pkg: pkg, Compat: c, Exec: opt.ToolExec, Locks: locks,
			VersionCmd: map[string][]string{
				"mysql-shell":   {paths.Mysqlsh, "--version"},
				"mongodb-tools": {filepath.Join(mpaths.ToolsBin, "mongodump"), "--version"},
				"mongosh":       {"mongosh", "--version"},
				"mysqltop":      {"/usr/local/bin/mysqltop", "--version"},
				"mongodbtop":    {"/usr/local/bin/mongodbtop", "--version"},
			}}
		runner.Register("tool_update", tools)
		tools.Install = true
		runner.Register("tool_install", tools)

		// server changes (docs/server-edit.md 6): exporters that need a DB account are pointed
		// at the server by their engine; stops are recorded so they raise no alert
		runner.Register("exporter_install", pkgjobs.Exporter{Pkg: pkg, Sys: sys, Probe: opt.Probe,
			DB: map[string]pkgjobs.DBExporter{api.EngineMySQL: my, api.EngineMongoDB: mg}, Monitors: monitors})
		runner.Register("service", pkgjobs.Service{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks, Probe: opt.Probe,
			Monitors: monitors})
		runner.Register("tool_remove", pkgjobs.Remove{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks})
		runner.Register("exporter_remove", pkgjobs.Remove{Exporter: true, Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks})
		runner.Register("engine_remove", pkgjobs.EngineRemove{Pkg: pkg, Sys: sys, Stopped: stopped, Locks: locks,
			Configs: map[string]string{api.EngineMySQL: paths.MyCnf, api.EngineMongoDB: mpaths.Conf},
			Kept: map[string][]string{api.EngineMySQL: {"/data/mysql", paths.Secrets},
				api.EngineMongoDB: {"/data/mongodb", "/etc/mongodb/keyfile", mpaths.Secrets}}})

		// major upgrades (docs/major-upgrade.md): upgrade_check only reads
		mj := major.Handler{Pkg: pkg, Sys: sys, Compat: c, Locks: locks, Probe: opt.Probe, TmpDir: tmp,
			FreeBytes: major.FreeBytes, Engines: map[string]major.Engine{
				api.EngineMySQL:   mysqleng.Major{Engine: my, Pause: ship.Pause},
				api.EngineMongoDB: mongoeng.Major{Engine: mg, Pause: oplogShip.Pause}}}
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
			}
			return "", logship.ErrNoEngine
		}
		auditVars := my.AuditVars // called only while a MySQL log source runs
		_, jerr := exec.LookPath("journalctl")
		if logs, err = logship.New(logship.Options{Env: cfg.Env, Host: cfg.Hostname, StateDir: cfg.StateDir, Client: c,
			Files: logFiles, Journal: jerr == nil, Log: log, Register: m.Register, Backup: cfg.Backup, Mongo: mg.AdminClient, AuditVars: auditVars}); err != nil {
			log.Error("log analysis off: cannot open its state", "err", err)
			logs = nil
		}
		runner.Register(api.JobLogSourceCheck, logship.CheckJob{M: logs})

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
		}
		diagPolicies := map[string]*diag.Policy{}
		for _, eng := range []string{api.EngineMySQL, api.EngineMongoDB} {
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
		runner.Register("backup", backup)
		runner.Register("restore", restore)
		runner.Register("restore_test", restoreTest{restore: restore, host: cfg.Hostname, stateDir: cfg.StateDir,
			done: m.RestoreTested, log: log, now: time.Now})
	}

	out.onState = m.Contact
	if ship != nil {
		m.PITRLag(api.EngineMySQL, ship.Lag)
	}
	if oplogShip != nil {
		m.PITRLag(api.EngineMongoDB, oplogShip.Lag)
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
	col := inventory.Collector{Pkg: pkg, MetricsPort: metricsPort, Engines: engines, Stopped: stopped.Has, OldDirs: oldDirs.Find}
	if watch != nil {
		col.ConfFiles = watch.Candidates
	}
	runner.Register("restore_cleanup", bstore.Cleanup{Dirs: oldDirs, Instances: func(ctx context.Context) []api.Instance {
		var out []api.Instance
		for _, detect := range engines {
			if in := detect(ctx); in != nil {
				out = append(out, *in)
			}
		}
		return out
	}})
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
	go func() { defer wg.Done(); heartbeatLoop(ctx, c, runner, version, cfg.HeartbeatInterval, out, log) }()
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

func heartbeatLoop(ctx context.Context, c *client.Client, r *jobrunner.Runner, version string, every time.Duration, out *outage, log *slog.Logger) {
	send := func() {
		resp, err := c.Heartbeat(ctx, api.HeartbeatRequest{
			AgentVersion: version, OS: runtime.GOOS, Arch: runtime.GOARCH, RunningJobs: r.Running(),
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
	case "conf_restore": // the copy it writes is the job's (docs/conf-backup-redesign.md 13)
		if p.Package != "" {
			out = append(out, p.Package)
		}
	}
	return out
}

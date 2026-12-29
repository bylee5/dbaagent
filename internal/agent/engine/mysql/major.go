package mysql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/major"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Major is the MySQL part of major_upgrade and upgrade_check (docs/major-upgrade.md 4.2, 5.1).
type Major struct {
	*Engine
	// Pause pauses binlog shipping while the server is down; nil does nothing.
	Pause func() (resume func())
}

var _ major.Engine = Major{}

// MajorCheck: the server runs, the backup tool fits the target (D15), MySQL Shell's upgrade
// checker finds no error and the target mysqld accepts my.cnf.
func (h Major) MajorCheck(ctx context.Context, t major.Target, add major.Add) {
	if !h.managed() {
		add(api.FindingBlock, "managed", fmt.Sprintf("MySQL is not managed by the agent (%s is missing)", h.Paths.Secrets))
		return
	}
	if active, _ := h.Sys.UnitStatus(ctx, Unit); !active {
		add(api.FindingBlock, "running", Unit+" is not running: start it, the checks need the server")
		return
	}
	db, err := h.open()
	if err == nil {
		pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err = db.PingContext(pctx)
		cancel()
		db.Close()
	}
	if err != nil {
		add(api.FindingBlock, "running", "connecting as "+userAgent+": "+err.Error())
		return
	}
	add(api.FindingOK, "running", Unit+" runs")

	_, tool, err := h.toolFor(ctx, t.To)
	switch {
	case err != nil:
		add(api.FindingBlock, "tool_compat", err.Error())
	case tool != nil:
		add(api.FindingOK, "tool_compat", tool.String()+" is installed first (D15)")
	default:
		add(api.FindingOK, "tool_compat", "the installed backup tool fits "+t.To.Version)
	}

	switch {
	case !exists(h.Paths.Mysqlsh):
		add(api.FindingWarn, "upgrade_checker", "MySQL Shell is not installed: the upgrade checker does not run (install mysql-shell to run it)")
	case tool != nil:
		add(api.FindingWarn, "upgrade_checker", fmt.Sprintf("the installed MySQL Shell is older than %s: major_upgrade runs the checker after installing %s", t.To.Version, tool.Version))
	default:
		h.upgradeChecker(ctx, t.To.Version, add)
	}
	h.configCheck(ctx, t, add)
	h.xtrabackupCheck(ctx, t, add)
}

// xtrabackupTarget is the XtraBackup move a major upgrade makes: from the installed build's
// repository to the target major's, newest build. ok is false when XtraBackup is not
// installed or already fits.
func (h Major) xtrabackupTarget(ctx context.Context, to pkgmgr.NEVRA) (from, want *pkgmgr.NEVRA, fromRepo, toRepo string, ok bool, err error) {
	xb, _ := catalog.PhysicalTool(api.EngineMySQL)
	inst, err := h.Pkg.Installed(ctx, xb.Package)
	if err != nil || inst == nil {
		return nil, nil, "", "", false, err
	}
	fromRepo, toRepo = catalog.RepoOfInstalled(xb.Package, inst.Version, xb.Repo), xb.RepoFor(to.Version)
	if fromRepo == toRepo {
		return nil, nil, "", "", false, nil
	}
	vs, err := h.Pkg.Versions(ctx, toRepo, xb.Package)
	if err != nil {
		return inst, nil, fromRepo, toRepo, true, fmt.Errorf("%s: %w", toRepo, err)
	}
	if len(vs) == 0 {
		return inst, nil, fromRepo, toRepo, true, fmt.Errorf("%s has no %s build", toRepo, xb.Package)
	}
	return inst, &vs[len(vs)-1], fromRepo, toRepo, true, nil
}

// xtrabackupCheck: an installed XtraBackup backs up only its own major, so the upgrade moves
// it to the target major's repository; without a build there physical backups fail after it.
func (h Major) xtrabackupCheck(ctx context.Context, t major.Target, add major.Add) {
	_, want, fromRepo, toRepo, ok, err := h.xtrabackupTarget(ctx, t.To)
	switch {
	case !ok:
	case err != nil:
		add(api.FindingWarn, "xtrabackup", fmt.Sprintf("XtraBackup (%s) stays after the upgrade: %v; physical backups fail until %s has a build", fromRepo, err, toRepo))
	default:
		add(api.FindingOK, "xtrabackup", fmt.Sprintf("XtraBackup moves from %s to %s %s after the server", fromRepo, toRepo, want.Version))
	}
}

// moveXtrabackup moves XtraBackup to the new major's repository after the server upgrade. A
// failure leaves the old build and repository and is reported; the server upgrade stands.
func (h Major) moveXtrabackup(ctx context.Context, t major.Target, prog jobrunner.Progress) error {
	from, want, fromRepo, toRepo, ok, err := h.xtrabackupTarget(ctx, t.To)
	if !ok {
		return nil
	}
	if err != nil {
		return err
	}
	sr, isSw := h.Pkg.(pkgmgr.RepoSwitcher)
	if !isSw {
		return errors.New("the package manager cannot switch repositories")
	}
	prog("moving XtraBackup "+from.Version+" ("+fromRepo+") to "+want.Version+" ("+toRepo+")", 0.92)
	sw, err := sr.SwitchRepo(ctx, fromRepo, toRepo)
	if err != nil {
		return err
	}
	if err := h.Pkg.Install(ctx, toRepo, *want); err != nil {
		if uerr := sw.Undo(); uerr != nil {
			err = fmt.Errorf("%w; putting %s back: %v", err, fromRepo, uerr)
		}
		return err
	}
	sw.Done()
	return nil
}

// checkReport is the JSON of util.checkForServerUpgrade.
type checkReport struct {
	ErrorCount   int `json:"errorCount"`
	WarningCount int `json:"warningCount"`
	NoticeCount  int `json:"noticeCount"`
	// Checks are checksPerformed (MySQL Shell 8.0 and later; older shells said checks)
	Checks []struct {
		ID               string `json:"id"`
		Title            string `json:"title"`
		Status           string `json:"status"`
		DetectedProblems []struct {
			Level       string `json:"level"`
			DbObject    string `json:"dbObject"`
			Description string `json:"description"`
		} `json:"detectedProblems"`
	} `json:"checksPerformed"`
}

// upgradeChecker runs MySQL Shell's upgrade checker as dba_agent and adds a finding per check
// that found an error (block) or a warning (warn).
func (h Major) upgradeChecker(ctx context.Context, target string, add major.Add) {
	r, err := h.checkForServerUpgrade(ctx, target)
	if err != nil {
		add(api.FindingBlock, "upgrade_checker", err.Error())
		return
	}
	for _, c := range r.Checks {
		level, n := "", 0
		var objs []string
		for _, p := range c.DetectedProblems {
			switch strings.ToLower(p.Level) {
			case "error":
				level = api.FindingBlock
			case "warning":
				if level == "" {
					level = api.FindingWarn
				}
			default:
				continue
			}
			n++
			if len(objs) < 3 {
				o := p.DbObject
				if p.Description != "" {
					o += ": " + p.Description
				}
				objs = append(objs, o)
			}
		}
		if level == "" {
			continue
		}
		msg := fmt.Sprintf("%s (%s): %d problem(s): %s", c.Title, c.ID, n, strings.Join(objs, "; "))
		if n > len(objs) {
			msg += "; …"
		}
		add(level, "upgrade_checker", msg)
	}
	if r.ErrorCount == 0 {
		add(api.FindingOK, "upgrade_checker", fmt.Sprintf("upgrade checker for %s: %d errors, %d warnings, %d notices", target, r.ErrorCount, r.WarningCount, r.NoticeCount))
	}
}

func (h Major) checkForServerUpgrade(ctx context.Context, target string) (checkReport, error) {
	var r checkReport
	c, err := loadClient(h.Paths.Secrets)
	if err != nil {
		return r, err
	}
	// the password comes from stdin only: no credential store (it wants HOME, which the
	// agent's unit does not set)
	cmd := exec.CommandContext(ctx, h.Paths.Mysqlsh, "--socket="+c.Socket, "--user="+c.User, "--passwords-from-stdin",
		"--credential-store-helper=<disabled>", "--log-level=4", "--", "util", "check-for-server-upgrade",
		"--target-version="+checkerVersion(target), "--output-format=JSON", "--config-path="+h.Paths.MyCnf)
	cmd.Stdin = strings.NewReader(c.Password + "\n")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if h.TmpDir != "" {
		home := filepath.Join(h.TmpDir, "mysqlsh-check")
		if err := os.MkdirAll(home, 0o700); err == nil {
			cmd.Env = append(cmd.Env, "MYSQLSH_USER_CONFIG_HOME="+home)
		}
	}
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	runErr := cmd.Run() // errors found make it exit non-zero: the report still comes
	if err := parseCheckReport(out.Bytes(), &r); err != nil {
		return r, fmt.Errorf("upgrade checker: %v (%v)\n%s", err, runErr, lastLines(redact(stderr.String()+out.String(), c.Password), 10))
	}
	return r, nil
}

// checkerVersion is the target as the checker takes it, MAJOR.MINOR.PATCH: 9.7.4.1 → 9.7.4.
func checkerVersion(v string) string {
	p := strings.SplitN(v, ".", 4)
	if len(p) > 3 {
		p = p[:3]
	}
	return strings.Join(p, ".")
}

// parseCheckReport takes the JSON object out of the Shell's output (it may print lines before).
func parseCheckReport(b []byte, r *checkReport) error {
	i, j := bytes.IndexByte(b, '{'), bytes.LastIndexByte(b, '}')
	if i < 0 || j < i {
		return errors.New("no JSON report")
	}
	return json.Unmarshal(b[i:j+1], r)
}

// configCheck unpacks the target build and asks its mysqld whether my.cnf is valid.
func (h Major) configCheck(ctx context.Context, t major.Target, add major.Add) {
	x, ok := h.Pkg.(pkgmgr.Extractor)
	if !ok || t.Dir == "" {
		add(api.FindingWarn, "config", "the target build cannot be unpacked here: my.cnf is checked after installing it")
		return
	}
	// mysqld --user=mysql reads its messages and plugins as mysql: the scratch directory is
	// traversable, the unpacked build readable
	_ = os.Chmod(t.Dir, 0o711)
	dir := filepath.Join(t.Dir, "build")
	if err := x.Extract(ctx, t.ToRepo, t.To, dir); err != nil {
		add(api.FindingWarn, "config", fmt.Sprintf("unpacking %s: %v; my.cnf is checked after installing it", t.To, err))
		return
	}
	base := filepath.Join(dir, "opt", "mysql")
	// mysqld --validate-config does not load plugins: a library my.cnf loads and the new build
	// lacks only fails at the first start (server_audit.so in 9.7, not in 26.10)
	if b, err := os.ReadFile(h.Paths.MyCnf); err == nil {
		var missing []string
		for _, lib := range pluginLibs(string(b)) {
			if _, err := os.Stat(filepath.Join(base, "lib", "plugin", lib)); err != nil {
				missing = append(missing, lib)
			}
		}
		if len(missing) > 0 {
			add(api.FindingBlock, "plugin", fmt.Sprintf("%s loads %s, which mysqld %s does not have: remove it from plugin-load-add (and its options) before the upgrade",
				h.Paths.MyCnf, strings.Join(missing, ", "), t.To.Version))
			return
		}
	}
	if bad, err := h.validateConfig(ctx, base); err != nil {
		add(api.FindingBlock, "config", fmt.Sprintf("mysqld %s does not accept %s: %s", t.To.Version, h.Paths.MyCnf, err))
		return
	} else if len(bad) > 0 {
		add(api.FindingWarn, "config", fmt.Sprintf("mysqld %s warns about %s: %s", t.To.Version, h.Paths.MyCnf, strings.Join(bad, "; ")))
		return
	}
	add(api.FindingOK, "config", fmt.Sprintf("mysqld %s accepts %s", t.To.Version, h.Paths.MyCnf))
}

// pluginLibs are the libraries of the [mysqld] plugin_load and plugin_load_add options
// ("name=lib.so;lib2.so"), in every [mysqld] section.
func pluginLibs(content string) []string {
	var libs []string
	in := false
	for _, l := range strings.Split(content, "\n") {
		if s, ok := section(l); ok {
			in = s == "mysqld"
			continue
		}
		k, v, ok := cnfLine(l)
		if !ok || !in || (k != "plugin_load" && k != "plugin_load_add" && k != "loose_plugin_load_add") {
			continue
		}
		for _, part := range strings.Split(strings.Trim(v, "\"'"), ";") {
			if _, lib, ok := strings.Cut(part, "="); ok {
				part = lib
			}
			if part = strings.TrimSpace(part); part != "" && !slices.Contains(libs, part) {
				libs = append(libs, part)
			}
		}
	}
	return libs
}

// validateConfig runs mysqld --validate-config of the build under base (/opt/mysql when
// installed) against my.cnf. err carries the [ERROR] lines; warnings are returned.
func (h Major) validateConfig(ctx context.Context, base string) (warnings []string, err error) {
	args := []string{"--defaults-file=" + h.Paths.MyCnf, "--validate-config", "--user=mysql"}
	if base != "/opt/mysql" {
		args = append(args, "--basedir="+base, "--plugin-dir="+filepath.Join(base, "lib", "plugin"),
			"--lc-messages-dir="+filepath.Join(base, "share"))
	}
	cmd := exec.CommandContext(ctx, filepath.Join(base, "bin", "mysqld"), args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, runErr := cmd.CombinedOutput()
	var errs []string
	for _, l := range strings.Split(string(out), "\n") {
		switch {
		case strings.Contains(l, "[ERROR]"):
			errs = append(errs, strings.TrimSpace(l))
		case strings.Contains(l, "[Warning]"):
			warnings = append(warnings, strings.TrimSpace(l))
		}
	}
	if runErr != nil {
		if len(errs) == 0 {
			errs = append(errs, runErr.Error()+": "+lastLines(string(out), 5))
		}
		return warnings, errors.New(strings.Join(errs, "; "))
	}
	return warnings, nil
}

// MajorUpgrade runs docs/major-upgrade.md 5.1. The checks passed in PRECHECK.
func (h Major) MajorUpgrade(ctx context.Context, t major.Target, prog jobrunner.Progress) (restore bool, err error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	opts, err := h.serverOptions()
	if err != nil {
		return false, err
	}
	socket, errLog := opts["socket"], opts["log_error"]

	// 1. the backup tool first (D15), then its checker against the running server
	rule, tool, err := h.toolFor(ctx, t.To)
	if err != nil {
		return false, err
	}
	if tool != nil {
		prog("installing "+tool.String()+" (backup tool, D15)", 0.05)
		if err := h.Pkg.Install(ctx, rule.ToolRepo, *tool); err != nil {
			return false, err
		}
		if exists(h.Paths.Mysqlsh) {
			prog("running the upgrade checker of MySQL Shell "+tool.Version, 0.1)
			var blocks []string
			h.upgradeChecker(ctx, t.To.Version, func(level, code, msg string) {
				if level == api.FindingBlock {
					blocks = append(blocks, msg)
				}
			})
			if len(blocks) > 0 {
				return false, fmt.Errorf("the upgrade checker found errors, the server was not changed:\n%s", strings.Join(blocks, "\n"))
			}
		}
	}

	// 2. a slow shutdown: the new major reads no undo or change buffer of the old
	if h.Pause != nil {
		resume := h.Pause()
		defer resume()
	}
	prog("SET GLOBAL innodb_fast_shutdown = 0", 0.15)
	if err := h.setSlowShutdown(ctx); err != nil {
		return false, err
	}
	prog("stopping mysqld (slow shutdown)", 0.2)
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return false, err
	}

	// 3. the package of the new major, my.cnf kept
	prog("replacing "+t.From.String()+" with "+t.To.String(), 0.35)
	sw, err := major.Replace(ctx, h.Pkg, t, []string{h.Paths.MyCnf}, prog)
	if err != nil {
		return false, h.startOld(ctx, socket, errLog, err)
	}
	back := func(cause error) error {
		if berr := sw.Back(ctx); berr != nil {
			return fmt.Errorf("%w; going back to %s failed: %v", cause, t.From.EVR(), berr)
		}
		return h.startOld(ctx, socket, errLog, cause)
	}
	prog("mysqld --validate-config", 0.5)
	if _, err := h.validateConfig(ctx, "/opt/mysql"); err != nil {
		return false, back(fmt.Errorf("mysqld %s does not accept %s: %w", t.To.Version, h.Paths.MyCnf, err))
	}

	// 4. the first start upgrades the data dictionary and system tables: no way back after it
	offset := fileSize(errLog)
	prog("starting mysqld "+t.To.Version+" (it upgrades the data dictionary)", 0.6)
	if err := h.Sys.EnableNow(ctx, Unit); err != nil {
		return h.upgradedData(errLog, offset), h.failedStart(ctx, t, sw, socket, errLog, offset, err)
	}
	if err := h.waitAlive(ctx, socket, errLog); err != nil {
		return h.upgradedData(errLog, offset), h.failedStart(ctx, t, sw, socket, errLog, offset, err)
	}
	if bad := errorsSince(errLog, offset); len(bad) > 0 {
		sw.Done()
		return true, fmt.Errorf("mysqld %s started with errors in %s:\n%s", t.To.Version, errLog, strings.Join(bad, "\n"))
	}
	sw.Done()
	if err := h.moveXtrabackup(ctx, t, prog); err != nil {
		return true, fmt.Errorf("mysqld %s runs, but XtraBackup stayed on the old major (physical backups fail until it moves: server edit, update percona-xtrabackup): %w", t.To.Version, err)
	}
	if active, _ := h.Sys.UnitStatus(ctx, ExporterUnit); active {
		prog("checking mysqld_exporter", 0.9)
		if err := h.probeExporter(ctx, time.Minute); err != nil {
			prog("mysqld_exporter: "+err.Error(), 0.95)
		}
	}
	return false, nil
}

// setSlowShutdown sets innodb_fast_shutdown=0 as dba_agent.
func (h Major) setSlowShutdown(ctx context.Context) error {
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "SET GLOBAL innodb_fast_shutdown = 0"); err != nil {
		return fmt.Errorf("SET GLOBAL innodb_fast_shutdown = 0: %w", err)
	}
	return nil
}

// startOld starts the old server again after a failure that left it in place.
func (h Major) startOld(ctx context.Context, socket, errLog string, cause error) error {
	// enable too: removing the package disabled the unit (%preun)
	if err := h.Sys.EnableNow(ctx, Unit); err != nil {
		return fmt.Errorf("%w; starting the old server also failed: %v", cause, err)
	}
	if err := h.waitAlive(ctx, socket, errLog); err != nil {
		return fmt.Errorf("%w; the old server does not answer: %v", cause, err)
	}
	return fmt.Errorf("%w; the old server runs again, nothing was changed", cause)
}

// upgradedData reports whether the new mysqld got as far as upgrading the data dictionary.
func (h Major) upgradedData(errLog string, offset int64) bool {
	for _, l := range linesSince(errLog, offset) {
		if strings.Contains(l, "Data dictionary upgrading") || strings.Contains(l, "upgrading from version") ||
			strings.Contains(l, "Server upgrade from") || strings.Contains(l, "MY-013381") {
			return true
		}
	}
	return false
}

// failedStart goes back to the old major when the new one stopped before touching the data.
func (h Major) failedStart(ctx context.Context, t major.Target, sw major.Swap, socket, errLog string, offset int64, cause error) error {
	_ = h.Sys.Control(ctx, "stop", Unit)
	if h.upgradedData(errLog, offset) {
		sw.Done()
		return fmt.Errorf("mysqld %s does not start: %w", t.To.Version, cause)
	}
	if err := sw.Back(ctx); err != nil {
		return fmt.Errorf("mysqld %s does not start: %w; going back to %s failed: %v", t.To.Version, cause, t.From.EVR(), err)
	}
	return h.startOld(ctx, socket, errLog, fmt.Errorf("mysqld %s does not start: %w", t.To.Version, cause))
}

func linesSince(path string, offset int64) []string {
	b, err := os.ReadFile(path)
	if err != nil || offset > int64(len(b)) {
		return nil
	}
	return strings.Split(string(b[offset:]), "\n")
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

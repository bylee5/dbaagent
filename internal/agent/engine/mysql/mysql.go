// Package mysql installs, updates, backs up and restores the MySQL server of an rpmbuilder
// `mysql` package (DESIGN 7.1-7.5): one server per host, /etc/mysql/my.cnf, mysqld.service.
package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql" // driver for database/sql

	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/mycnf"
)

// Names fixed by the rpmbuilder packages.
const (
	ServerPackage   = "mysql"
	Unit            = "mysqld.service"
	ExporterUnit    = "mysqld_exporter.service"
	defaultDatadir  = "/data/mysql/data"
	defaultBinlog   = "/data/mysql/binlog/mysql-bin"
	defaultErrorLog = "/data/mysql/logs/error.log"
	defaultSocket   = "/tmp/mysql.sock"
)

// Accounts the agent creates (DESIGN 7.1). The names are also the escrow names' suffix.
const (
	userAgent    = "dba_agent"
	userExporter = "exporter"
	userRoot     = "root"
)

// SecretName is the escrow name of a MySQL account's password (DESIGN 3.5.6).
func SecretName(user string) string { return "mysql." + user }

// Paths are the files of the MySQL server and of the agent's view of it.
type Paths struct {
	MyCnf       string // server option file (rpmbuilder: /etc/mysql/my.cnf)
	Secrets     string // the agent's [client] file for dba_agent (root 0600, DESIGN 3.5.2)
	ExporterCnf string // mysqld_exporter's [client] file (0640 root:mysqld_exporter)
	BinDir      string // mysql, mysqladmin, mysqlbinlog
	Mysqlsh     string // MySQL Shell
	Xtrabackup  string // Percona XtraBackup (physical backups)
	Xbstream    string
	Backfill    string // pt-binlog-backfill (table point-in-time restores)
}

// DefaultPaths are the rpmbuilder package paths.
var DefaultPaths = Paths{
	MyCnf:       "/etc/mysql/my.cnf",
	Secrets:     "/etc/dba-agent/secrets/mysql.cnf",
	ExporterCnf: "/etc/mysqld-exporter/my.cnf",
	BinDir:      "/opt/mysql/bin",
	Mysqlsh:     "/usr/local/bin/mysqlsh",
	Xtrabackup:  "/usr/local/bin/xtrabackup", // rpmbuilder percona-xtrabackup links /opt/percona-xtrabackup/bin
	Xbstream:    "/usr/local/bin/xbstream",
	Backfill:    "/usr/local/bin/pt-binlog-backfill", // rpmbuilder pt-binlog-backfill links /opt/pt-binlog-backfill/bin
}

// Escrow stores secrets on the controller (implemented by *client.Client).
type Escrow interface {
	PutSecret(ctx context.Context, name, value string) (int, error)
	GetSecret(ctx context.Context, name string, version int) (api.SecretValue, error)
}

// Engine holds what the MySQL job handlers share.
type Engine struct {
	Pkg    pkgmgr.Provider
	Sys    pkgjobs.System
	Escrow Escrow
	Compat pkgjobs.CompatSource
	Paths  Paths
	// TmpDir holds short-lived 0600 option files for the mysql clients.
	TmpDir string
	// ProbeExporter checks mysqld_exporter's /metrics; nil uses HTTP and wants mysql_up 1.
	ProbeExporter func(ctx context.Context) error
	// StartWait bounds the wait for mysqld to answer after a start (default 10m: the first
	// start initializes the data directory).
	StartWait time.Duration
	// Lock is the instance lock (DESIGN 5.2): install, update, backup and restore take it.
	Lock *sync.Mutex
}

func (e *Engine) lock(ctx context.Context) (func(), error) {
	if e.Lock == nil {
		return func() {}, nil
	}
	for {
		if e.Lock.TryLock() {
			return e.Lock.Unlock, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for the instance lock: %w", ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// serverOptions reads [mysqld] of my.cnf with the package defaults filled in.
func (e *Engine) serverOptions() (map[string]string, error) {
	opts, err := readServerOptions(e.Paths.MyCnf)
	if err != nil {
		return nil, err
	}
	def := map[string]string{"datadir": defaultDatadir, "socket": defaultSocket, "port": "3306", "log_error": defaultErrorLog}
	for k, v := range def {
		if opts[k] == "" {
			opts[k] = v
		}
	}
	return opts, nil
}

// Managed reports whether the agent manages a MySQL server on this host.
func (e *Engine) Managed() bool { return e.managed() }

// managed reports whether the agent's account file exists.
func (e *Engine) managed() bool {
	_, err := os.Stat(e.Paths.Secrets)
	return err == nil
}

// Detect reports the MySQL server on the host for the inventory, or nil.
func (e *Engine) Detect(ctx context.Context) *api.Instance {
	if e.Pkg == nil {
		return nil
	}
	n, err := e.Pkg.Installed(ctx, ServerPackage)
	if err != nil || n == nil {
		return nil
	}
	in := &api.Instance{Engine: api.EngineMySQL, Version: n.EVR(), Managed: e.managed()}
	if opts, err := e.serverOptions(); err == nil {
		in.Port, _ = strconv.Atoi(opts["port"])
		in.Datadir = opts["datadir"]
		in.Binlog = binlogOn(opts)
	}
	if e.Sys != nil {
		in.Active, _ = e.Sys.UnitStatus(ctx, Unit)
	}
	if in.Active && in.Managed {
		in.Replication = e.Replication(ctx)
	}
	return in
}

// password returns a random 32-character password of letters and digits: safe in SQL string
// literals and option files without quoting (DESIGN 3.5.1).
func password() (string, error) {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b), nil
}

// optionValue quotes a value for an option file: the temporary root password can hold any
// printable character, including # which would start a comment.
func optionValue(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(v) + `"`
}

// clientFile renders a [client] section.
func clientFile(user, pass, socket string) string {
	return fmt.Sprintf("[client]\nuser=%s\npassword=%s\nsocket=%s\n", user, optionValue(pass), socket)
}

// writePrivate writes content to path (0600, the directory 0700) through a temporary file.
func writePrivate(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// cli runs the mysql client with the credentials in a temporary option file (never in argv,
// DESIGN 3.5.1) and the statements on stdin. extra comes after --defaults-extra-file, which
// must be the first option.
func (e *Engine) cli(ctx context.Context, user, pass, socket string, extra []string, stmts string) (string, error) {
	f, err := os.CreateTemp(e.TmpDir, "mysql-*.cnf")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(clientFile(user, pass, socket)); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	args := append([]string{"--defaults-extra-file=" + f.Name()}, extra...)
	cmd := exec.CommandContext(ctx, filepath.Join(e.Paths.BinDir, "mysql"), args...)
	cmd.Stdin = strings.NewReader(stmts)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("mysql: %v: %s", err, strings.TrimSpace(redact(string(out), pass)))
	}
	return string(out), nil
}

func redact(s string, secrets ...string) string {
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "***")
		}
	}
	return s
}

// loadClient reads the agent's account file.
func loadClient(path string) (mycnf.Client, error) {
	c, err := mycnf.Load(path)
	if err != nil {
		return c, err
	}
	if c.Socket == "" {
		c.Socket = defaultSocket
	}
	return c, nil
}

// OpenDB connects as dba_agent (diagnostic captures).
func (e *Engine) OpenDB() (*sql.DB, error) { return e.open() }

// open connects as dba_agent with the agent's account file.
func (e *Engine) open() (*sql.DB, error) {
	c, err := loadClient(e.Paths.Secrets)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("mysql", c.DSN(""))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(2)
	return db, nil
}

// waitAlive waits until mysqld answers on its socket (mysqladmin ping succeeds even when the
// login is refused) or the unit fails.
func (e *Engine) waitAlive(ctx context.Context, socket, errLog string) error {
	wait := e.StartWait
	if wait <= 0 {
		wait = 10 * time.Minute
	}
	deadline := time.Now().Add(wait)
	for {
		cmd := exec.CommandContext(ctx, filepath.Join(e.Paths.BinDir, "mysqladmin"), "--no-defaults", "--socket="+socket,
			"--connect-timeout=5", "ping")
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		if cmd.Run() == nil {
			return nil
		}
		if e.Sys != nil {
			if active, _ := e.Sys.UnitStatus(ctx, Unit); !active && time.Since(deadline.Add(-wait)) > 15*time.Second {
				return fmt.Errorf("%s is not running:\n%s", Unit, tailFile(errLog, 15))
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("mysqld did not answer within %s:\n%s", wait, tailFile(errLog, 15))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// tailFile returns the last n lines of a file.
func tailFile(path string, n int) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// tempPasswordRE matches the error log line of mysqld --initialize. The message code is used
// instead of the English text so that lc_messages does not matter.
var tempPasswordRE = regexp.MustCompile(`\[MY-010454\].*root@localhost: (\S+)\s*$`)

// TemporaryPassword returns the last temporary root password written to an error log.
func TemporaryPassword(errLog string) (string, error) {
	var pw string
	for _, l := range strings.Split(errLog, "\n") {
		if m := tempPasswordRE.FindStringSubmatch(strings.TrimRight(l, "\r")); m != nil {
			pw = m[1]
		}
	}
	if pw == "" {
		return "", errors.New("no temporary root password in the error log ([MY-010454])")
	}
	return pw, nil
}

// errorsSince returns the [ERROR] lines of the error log after offset (DESIGN 7.3 postcheck).
func errorsSince(path string, offset int64) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return nil
	}
	b, _ := io.ReadAll(f)
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "[ERROR]") {
			out = append(out, l)
		}
	}
	return out
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// latest returns the newest build of name in repo.
func (e *Engine) latest(ctx context.Context, repo, name string) (pkgmgr.NEVRA, error) {
	vs, err := e.Pkg.Versions(ctx, repo, name)
	if err != nil {
		return pkgmgr.NEVRA{}, err
	}
	if len(vs) == 0 {
		return pkgmgr.NEVRA{}, fmt.Errorf("no %s builds in %s", name, repo)
	}
	return vs[len(vs)-1], nil
}

// pick returns the build of version (latest if empty) among the builds of name in repo.
func (e *Engine) pick(ctx context.Context, repo, name, version string) (pkgmgr.NEVRA, error) {
	vs, err := e.Pkg.Versions(ctx, repo, name)
	if err != nil {
		return pkgmgr.NEVRA{}, err
	}
	if len(vs) == 0 {
		return pkgmgr.NEVRA{}, fmt.Errorf("no %s builds in %s", name, repo)
	}
	if version == "" {
		return vs[len(vs)-1], nil
	}
	var found *pkgmgr.NEVRA
	for i := range vs {
		if vs[i].MatchVersion(version) {
			found = &vs[i]
		}
	}
	if found == nil {
		return pkgmgr.NEVRA{}, fmt.Errorf("%s %s is not in %s", name, version, repo)
	}
	return *found, nil
}

// toolFor checks D15 for server and returns the rule and the tool build to install (nil if
// the installed tool is new enough).
//
// The backup tool is optional: installing the engine does not install it (the server edit
// page installs it on its own). When it is not on the host there is nothing to check.
func (e *Engine) toolFor(ctx context.Context, server pkgmgr.NEVRA) (api.CompatRule, *pkgmgr.NEVRA, error) {
	if bt, ok := catalog.BackupTool(api.EngineMySQL); ok {
		inst, err := e.Pkg.Installed(ctx, bt.Package)
		if err != nil {
			return api.CompatRule{}, nil, err
		}
		if inst == nil {
			return api.CompatRule{ToolPackage: bt.Package, ToolRepo: bt.Repo}, nil, nil
		}
	}
	rules, err := e.Compat.Compat(ctx)
	if err != nil {
		return api.CompatRule{}, nil, fmt.Errorf("compatibility rules: %w", err)
	}
	c := pkgjobs.NewCompatChecker(e.Pkg, rules)(server)
	if !c.OK {
		return api.CompatRule{}, nil, fmt.Errorf("no backup tool for %s %s (D15): %s", server.Name, server.Version, c.Reason)
	}
	r, _ := pkgmgr.CompatRule(rules, server.Name, server.Version)
	min := pkgmgr.MinTool(r, server.Version)
	inst, err := e.Pkg.Installed(ctx, r.ToolPackage)
	if err != nil {
		return r, nil, err
	}
	if inst != nil && pkgmgr.Vercmp(inst.Version, min) >= 0 {
		return r, nil, nil
	}
	t, err := e.latest(ctx, r.ToolRepo, r.ToolPackage)
	if err != nil {
		return r, nil, err
	}
	return r, &t, nil
}

// exporterProbe wants mysqld_exporter to answer and to reach MySQL.
func exporterProbe(ctx context.Context) error {
	e, _ := catalog.ExporterByName("mysqld_exporter")
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(e.Port)+"/metrics", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "\nmysql_up 1") {
		return errors.New("mysqld_exporter answers but mysql_up is not 1 (exporter account?)")
	}
	return nil
}

func (e *Engine) probeExporter(ctx context.Context, within time.Duration) error {
	probe := e.ProbeExporter
	if probe == nil {
		probe = exporterProbe
	}
	deadline := time.Now().Add(within)
	for {
		err := probe(ctx)
		if err == nil || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// sameSeries reports whether two versions share major.minor (8.4.13 and 8.4.13.1 do).
func sameSeries(a, b string) bool {
	pa, pb := strings.SplitN(a, ".", 3), strings.SplitN(b, ".", 3)
	return len(pa) >= 2 && len(pb) >= 2 && pa[0] == pb[0] && pa[1] == pb[1]
}

// needBackupTool fails when the engine's backup tool is not installed: installing the engine
// does not install it, the server edit page does (tool_install).
func (e *Engine) needBackupTool(ctx context.Context) error {
	bt, ok := catalog.BackupTool(api.EngineMySQL)
	if !ok {
		return nil
	}
	inst, err := e.Pkg.Installed(ctx, bt.Package)
	if err != nil {
		return err
	}
	if inst == nil {
		return fmt.Errorf("backup tool %s is not installed: install it from the server edit page (tool_install)", bt.Package)
	}
	return nil
}

// Ping connects, when the agent manages the engine, as the agent account (a service start waits for it, docs/server-edit.md 4.4).
func (e *Engine) Ping(ctx context.Context) error {
	if !e.Managed() {
		return nil // no agent account to connect with
	}
	db, err := e.open()
	if err != nil {
		return err
	}
	defer db.Close()
	return db.PingContext(ctx)
}

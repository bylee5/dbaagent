// Package postgresql installs, updates, backs up and restores the PostgreSQL server of an
// rpmbuilder `postgresql` package (docs/postgresql.md): one server per host,
// /etc/postgresql/postgresql.conf with conf.d/, postgresql.service.
package postgresql

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Names fixed by the rpmbuilder packages.
const (
	ServerPackage  = "postgresql"
	Unit           = "postgresql.service"
	ExporterUnit   = "postgres_exporter.service"
	exporterName   = "postgres_exporter"
	defaultDatadir = "/data/postgresql/data"
	defaultLogDir  = "/data/postgresql/logs"
	defaultPort    = "5432"
	// AgentConf is the file in conf.d the agent writes its settings to (docs/postgresql.md PG4).
	AgentConf = "dba-agent.conf"
	// recoveryConf holds a physical restore's recovery settings until the server is promoted.
	recoveryConf = "dba-agent-recovery.conf"
)

// Accounts the agent creates (docs/postgresql.md 4). The names are also the escrow names' suffix.
const (
	userAgent    = "dba_agent"
	userExporter = "dba_exporter"
)

// SecretName is the escrow name of a PostgreSQL account's password.
func SecretName(user string) string { return "postgresql." + user }

// Paths are the files of the PostgreSQL server and of the agent's view of it.
type Paths struct {
	Conf        string // /etc/postgresql/postgresql.conf
	ConfDir     string // its include_dir
	Secrets     string // dba_agent's password file (PGPASSFILE format, root 0600)
	ExporterEnv string // postgres_exporter's environment file (DATA_SOURCE_NAME)
	BinDir      string // psql, pg_dump, pg_basebackup, pg_isready
	Archive     string // where archive_command copies WAL files for the agent to ship
	OSUser      string // the server's operating system user (peer authentication)
	Host        string // where dba_agent connects (127.0.0.1)
	// SocketDir is the Unix socket directory for peer connections; "" reads
	// unix_socket_directories from the configuration (default /tmp).
	SocketDir string
}

// DefaultPaths are the rpmbuilder package paths.
var DefaultPaths = Paths{
	Conf:        "/etc/postgresql/postgresql.conf",
	ConfDir:     "/etc/postgresql/conf.d",
	Secrets:     "/etc/dba-agent/secrets/postgresql.pgpass",
	ExporterEnv: "/etc/postgres-exporter/postgres-exporter.env",
	BinDir:      "/opt/postgresql/bin",
	Archive:     "/data/postgresql/wal_archive",
	OSUser:      "postgres",
	Host:        "127.0.0.1",
}

// Escrow stores secrets on the controller (implemented by *client.Client).
type Escrow interface {
	PutSecret(ctx context.Context, name, value string) (int, error)
	GetSecret(ctx context.Context, name string, version int) (api.SecretValue, error)
}

// Engine holds what the PostgreSQL job handlers share.
type Engine struct {
	Pkg    pkgmgr.Provider
	Sys    pkgjobs.System
	Escrow Escrow
	Paths  Paths
	// TmpDir holds short-lived files (restores' WAL).
	TmpDir string
	// ProbeExporter checks postgres_exporter's /metrics; nil uses HTTP and wants pg_up 1.
	ProbeExporter func(ctx context.Context) error
	// StartWait bounds the wait for the server to answer after a start (default 10m: the first
	// start initializes the data directory, a restore replays WAL).
	StartWait time.Duration
	// Lock is the instance lock (DESIGN 5.2): install, update, backup and restore take it.
	Lock *sync.Mutex
	// AsOSUser runs argv as Paths.OSUser (peer authentication); nil uses runuser.
	AsOSUser func(ctx context.Context, argv []string, stdin string) (string, error)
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

// Managed reports whether the agent manages a PostgreSQL server on this host: its password
// file exists.
func (e *Engine) Managed() bool {
	_, err := os.Stat(e.Paths.Secrets)
	return err == nil
}

// ParseConf reads postgresql.conf settings: name = value, '#' comments, single-quoted values
// with a doubled quote inside. Later lines win, as in the server. Names are lower-cased.
func ParseConf(text string) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" || l[0] == '#' {
			continue
		}
		i := strings.IndexAny(l, "= \t")
		if i <= 0 {
			continue
		}
		name := strings.ToLower(l[:i])
		rest := strings.TrimLeft(l[i:], " \t")
		rest = strings.TrimLeft(strings.TrimPrefix(rest, "="), " \t")
		var val string
		if strings.HasPrefix(rest, "'") {
			var b strings.Builder
			for j := 1; j < len(rest); j++ {
				if rest[j] == '\'' {
					if j+1 < len(rest) && rest[j+1] == '\'' {
						b.WriteByte('\'')
						j++
						continue
					}
					break
				}
				b.WriteByte(rest[j])
			}
			val = b.String()
		} else {
			if k := strings.IndexByte(rest, '#'); k >= 0 {
				rest = rest[:k]
			}
			val = strings.TrimSpace(rest)
		}
		out[name] = val
	}
	return out
}

// quote renders a postgresql.conf value.
func quote(v string) string { return "'" + strings.ReplaceAll(v, "'", "''") + "'" }

// Settings are the server's settings from postgresql.conf and its include_dir (files in name
// order, as the server reads them), with the package defaults filled in.
func (e *Engine) Settings() (map[string]string, error) {
	b, err := os.ReadFile(e.Paths.Conf)
	if err != nil {
		return nil, err
	}
	opts := ParseConf(string(b))
	dir := e.Paths.ConfDir
	if v := opts["include_dir"]; v != "" {
		if filepath.IsAbs(v) {
			dir = v
		} else {
			dir = filepath.Join(filepath.Dir(e.Paths.Conf), v)
		}
	}
	if ents, err := os.ReadDir(dir); err == nil {
		var names []string
		for _, en := range ents {
			if !en.IsDir() && strings.HasSuffix(en.Name(), ".conf") && !strings.HasPrefix(en.Name(), ".") {
				names = append(names, en.Name())
			}
		}
		sort.Strings(names)
		for _, n := range names {
			c, err := os.ReadFile(filepath.Join(dir, n))
			if err != nil {
				return nil, err
			}
			for k, v := range ParseConf(string(c)) {
				opts[k] = v
			}
		}
	}
	def := map[string]string{"data_directory": defaultDatadir, "port": defaultPort, "log_directory": defaultLogDir,
		"log_filename": "postgresql-%Y-%m-%d_%H%M%S.log", "unix_socket_directories": "/tmp"}
	for k, v := range def {
		if opts[k] == "" {
			opts[k] = v
		}
	}
	if !filepath.IsAbs(opts["log_directory"]) {
		opts["log_directory"] = filepath.Join(opts["data_directory"], opts["log_directory"])
	}
	return opts, nil
}

// archiving reports whether the settings archive WAL for PITR.
func archiving(opts map[string]string) bool {
	m := strings.ToLower(opts["archive_mode"])
	return (m == "on" || m == "always") && opts["archive_command"] != ""
}

// Detect reports the PostgreSQL server on the host for the inventory, or nil.
func (e *Engine) Detect(ctx context.Context) *api.Instance {
	if e.Pkg == nil {
		return nil
	}
	n, err := e.Pkg.Installed(ctx, ServerPackage)
	if err != nil || n == nil {
		return nil
	}
	in := &api.Instance{Engine: api.EnginePostgreSQL, Version: n.EVR(), Managed: e.Managed()}
	if opts, err := e.Settings(); err == nil {
		in.Port, _ = strconv.Atoi(opts["port"])
		in.Datadir = opts["data_directory"]
		in.Binlog = archiving(opts)
	}
	if e.Sys != nil {
		in.Active, _ = e.Sys.UnitStatus(ctx, Unit)
	}
	if in.Active && in.Managed {
		in.Replication = e.Replication(ctx)
	}
	return in
}

// password returns a random 32-character password of letters and digits: safe in a pgpass
// line and a connection URI without escaping.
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

const scramIterations = 4096

// scramKeys derives the SCRAM-SHA-256 stored and server keys of a password (RFC 5802, 7677).
func scramKeys(pass string, salt []byte, iter int) (stored, server []byte, err error) {
	salted, err := pbkdf2.Key(sha256.New, pass, salt, iter, sha256.Size)
	if err != nil {
		return nil, nil, err
	}
	mac := func(key []byte, msg string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(msg))
		return h.Sum(nil)
	}
	client := mac(salted, "Client Key")
	s := sha256.Sum256(client)
	return s[:], mac(salted, "Server Key"), nil
}

// ScramVerifier returns the SCRAM-SHA-256 verifier PostgreSQL stores for a password. ALTER ROLE
// with it never puts the password itself in a statement the server may log (PG3).
func ScramVerifier(pass string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	stored, server, err := scramKeys(pass, salt, scramIterations)
	if err != nil {
		return "", err
	}
	enc := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, enc(salt), enc(stored), enc(server)), nil
}

// ident quotes an SQL identifier.
func ident(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// literal quotes an SQL string literal (standard_conforming_strings is on since 9.1).
func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// pgpassLine renders one PGPASSFILE line; ':' and '\' are escaped.
func pgpassLine(host, port, user, pass string) string {
	esc := strings.NewReplacer(`\`, `\\`, `:`, `\:`).Replace
	return fmt.Sprintf("%s:%s:*:%s:%s\n", esc(host), esc(port), esc(user), esc(pass))
}

// PGPass is the agent's account in its password file.
type PGPass struct{ Host, Port, User, Password string }

// readPGPass reads the first line of a PGPASSFILE.
func readPGPass(path string) (PGPass, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return PGPass{}, err
	}
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimRight(l, "\r")
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		var f []string
		var cur strings.Builder
		for i := 0; i < len(l); i++ {
			switch {
			case l[i] == '\\' && i+1 < len(l):
				i++
				cur.WriteByte(l[i])
			case l[i] == ':' && len(f) < 4:
				f = append(f, cur.String())
				cur.Reset()
			default:
				cur.WriteByte(l[i])
			}
		}
		f = append(f, cur.String())
		if len(f) != 5 {
			return PGPass{}, fmt.Errorf("%s: want host:port:database:user:password", path)
		}
		return PGPass{Host: f[0], Port: f[1], User: f[3], Password: f[4]}, nil
	}
	return PGPass{}, fmt.Errorf("%s is empty", path)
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

// writeKeepingOwner rewrites a file a package installed, keeping its owner and mode
// (postgres-exporter.env is 0640 root:postgres_exporter).
func writeKeepingOwner(path, content string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func redact(s string, secrets ...string) string {
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "***")
		}
	}
	return s
}

func (e *Engine) bin(name string) string { return filepath.Join(e.Paths.BinDir, name) }

// env is the environment of the client tools as dba_agent: the password comes from the
// password file, never argv (DESIGN 3.5.1).
func (e *Engine) env(port string) []string {
	host := e.Paths.Host
	if host == "" {
		host = "127.0.0.1"
	}
	return append(os.Environ(), "LC_ALL=C", "PGPASSFILE="+e.Paths.Secrets, "PGHOST="+host, "PGPORT="+port,
		"PGUSER="+userAgent, "PGDATABASE=postgres", "PGCONNECT_TIMEOUT=10", "PGAPPNAME=dba-agent", "PGSSLMODE=disable")
}

// port returns the server's port from its settings.
func (e *Engine) port() (string, error) {
	opts, err := e.Settings()
	if err != nil {
		return "", err
	}
	return opts["port"], nil
}

// Query runs SQL as dba_agent with psql (unaligned, tuples only, stop at the first error) and
// returns its output.
func (e *Engine) Query(ctx context.Context, sql string) (string, error) {
	port, err := e.port()
	if err != nil {
		return "", err
	}
	return e.psql(ctx, port, "postgres", sql)
}

func (e *Engine) psql(ctx context.Context, port, db, sql string) (string, error) {
	cmd := exec.CommandContext(ctx, e.bin("psql"), "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-d", db)
	cmd.Env = e.env(port)
	cmd.Stdin = strings.NewReader(sql)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("psql as %s: %v: %s", userAgent, err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimRight(string(out), "\n"), nil
}

// asPostgres runs SQL as the postgres role over the Unix socket (peer authentication, PG2).
func (e *Engine) asPostgres(ctx context.Context, opts map[string]string, sql string) (string, error) {
	sock := e.Paths.SocketDir
	if sock == "" {
		sock = strings.TrimSpace(strings.Split(opts["unix_socket_directories"], ",")[0])
	}
	argv := []string{e.bin("psql"), "-X", "-q", "-At", "-v", "ON_ERROR_STOP=1", "-h", sock, "-p", opts["port"], "-d", "postgres"}
	run := e.AsOSUser
	if run == nil {
		run = func(ctx context.Context, argv []string, stdin string) (string, error) {
			cmd := exec.CommandContext(ctx, "runuser", append([]string{"-u", e.Paths.OSUser, "--"}, argv...)...)
			cmd.Env = append(os.Environ(), "LC_ALL=C")
			cmd.Stdin = strings.NewReader(stdin)
			out, err := cmd.CombinedOutput()
			if err != nil {
				return string(out), fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out)))
			}
			return string(out), nil
		}
	}
	out, err := run(ctx, argv, sql)
	if err != nil {
		return out, fmt.Errorf("psql as %s (peer): %w", e.Paths.OSUser, err)
	}
	return strings.TrimRight(out, "\n"), nil
}

// waitReady waits until the server accepts connections (pg_isready) or the unit fails.
func (e *Engine) waitReady(ctx context.Context, opts map[string]string) error {
	wait := e.StartWait
	if wait <= 0 {
		wait = 10 * time.Minute
	}
	start := time.Now()
	host := e.Paths.Host
	if host == "" {
		host = "127.0.0.1"
	}
	for {
		cmd := exec.CommandContext(ctx, e.bin("pg_isready"), "-q", "-h", host, "-p", opts["port"], "-t", "5")
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		if cmd.Run() == nil {
			return nil
		}
		if e.Sys != nil && time.Since(start) > 15*time.Second {
			if active, _ := e.Sys.UnitStatus(ctx, Unit); !active {
				return fmt.Errorf("%s is not running:\n%s", Unit, e.logTail(opts, 15))
			}
		}
		if time.Since(start) > wait {
			return fmt.Errorf("PostgreSQL did not accept connections within %s:\n%s", wait, e.logTail(opts, 15))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// LogFile is the server log file written now: the newest file of log_directory named like
// log_filename (docs/postgresql.md 10). It fails while logging_collector is off.
func (e *Engine) LogFile() (string, error) {
	opts, err := e.Settings()
	if err != nil {
		return "", err
	}
	if v := strings.ToLower(opts["logging_collector"]); v != "on" && v != "true" && v != "1" && v != "yes" {
		return "", errors.New("logging_collector is off: the server log is not in files")
	}
	name := opts["log_filename"]
	if i := strings.IndexByte(name, '%'); i >= 0 {
		name = name[:i]
	}
	f := newestLog(opts["log_directory"], name)
	if f == "" {
		return "", fmt.Errorf("no %s*.log in %s: %w", name, opts["log_directory"], os.ErrNotExist)
	}
	return f, nil
}

// LogPrefix is the server's log_line_prefix ("%m [%p] " when not set, the server default).
func (e *Engine) LogPrefix() string {
	opts, err := e.Settings()
	if err != nil {
		return ""
	}
	if p, ok := opts["log_line_prefix"]; ok {
		return p
	}
	return "%m [%p] "
}

// LogLocation is the zone of the server log's times (log_timezone; the agent's own when it is
// not set or not known here).
func (e *Engine) LogLocation() *time.Location {
	if opts, err := e.Settings(); err == nil && opts["log_timezone"] != "" {
		if l, err := time.LoadLocation(opts["log_timezone"]); err == nil {
			return l
		}
	}
	return time.Local
}

// logTail returns the last lines of the newest server log file.
func (e *Engine) logTail(opts map[string]string, n int) string {
	f := newestLog(opts["log_directory"], "")
	if f == "" {
		return "(no server log in " + opts["log_directory"] + ")"
	}
	return tailFile(f, n)
}

func newestLog(dir, prefix string) string {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	var best string
	var at time.Time
	for _, en := range ents {
		if en.IsDir() || !strings.HasSuffix(en.Name(), ".log") || !strings.HasPrefix(en.Name(), prefix) {
			continue
		}
		if fi, err := en.Info(); err == nil && fi.ModTime().After(at) {
			best, at = filepath.Join(dir, en.Name()), fi.ModTime()
		}
	}
	return best
}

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

// Major returns the major version: 19.0 → 19, 19rc2 → 19, 9.6.24 → 9.6.
func Major(version string) string {
	v := version
	if i := strings.IndexByte(v, ':'); i >= 0 {
		v = v[i+1:]
	}
	end := 0
	for end < len(v) && (v[end] >= '0' && v[end] <= '9') {
		end++
	}
	if end == 0 {
		return ""
	}
	maj := v[:end]
	if n, _ := strconv.Atoi(maj); n < 10 && end < len(v) && v[end] == '.' { // 9.6
		rest := v[end+1:]
		k := 0
		for k < len(rest) && rest[k] >= '0' && rest[k] <= '9' {
			k++
		}
		return maj + "." + rest[:k]
	}
	return maj
}

// RepoFor returns the rpmbuilder repository of a server version's major: 19.0 → postgresql19.
func RepoFor(version string) string {
	m := Major(version)
	if m == "" {
		return ""
	}
	return "postgresql" + strings.ReplaceAll(m, ".", "")
}

// exporterProbe wants postgres_exporter to answer and to reach PostgreSQL.
func exporterProbe(ctx context.Context) error {
	x, _ := catalog.ExporterByName(exporterName)
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(x.Port)+"/metrics", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), "\npg_up 1") {
		return errors.New("postgres_exporter answers but pg_up is not 1 (exporter account?)")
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

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

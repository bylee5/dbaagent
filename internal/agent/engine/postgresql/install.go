package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Install installs a PostgreSQL server from an rpmbuilder repository, creates the agent's
// accounts with escrowed passwords, and postgres_exporter (docs/postgresql.md 5).
type Install struct{ *Engine }

// settingRE is a setting name; values are quoted when written.
var settingRE = regexp.MustCompile(`^[a-z_][a-z0-9_.]*$`)

// fixedSettings are written by the agent itself and refused in settings.
var fixedSettings = map[string]bool{"archive_mode": true, "archive_command": true, "restore_command": true,
	"data_directory": true, "hba_file": true, "ident_file": true, "include_dir": true, "config_file": true}

type installPlan struct {
	p      api.InstallParams
	target pkgmgr.NEVRA
	resume bool
}

func (h Install) plan(ctx context.Context, j api.Job) (installPlan, error) {
	var pl installPlan
	if err := json.Unmarshal(j.Params, &pl.p); err != nil {
		return pl, fmt.Errorf("params: %w", err)
	}
	p := &pl.p
	if p.Repo == "" {
		return pl, errors.New("params.repo is required (e.g. postgresql19)")
	}
	if catalog.Family(p.Repo) != "postgresql" {
		return pl, fmt.Errorf("repository %s does not ship postgresql", p.Repo)
	}
	if h.Managed() {
		return pl, fmt.Errorf("PostgreSQL is already installed and managed (%s exists); use update", h.Paths.Secrets)
	}
	for k := range p.Settings {
		if !settingRE.MatchString(k) {
			return pl, fmt.Errorf("settings.%s is not a setting name", k)
		}
		if fixedSettings[k] {
			return pl, fmt.Errorf("settings.%s is set by the agent (no_binlog turns WAL archiving off)", k)
		}
	}
	inst, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil {
		return pl, err
	}
	if pl.target, err = h.pick(ctx, p.Repo, ServerPackage, p.Version); err != nil {
		return pl, err
	}
	if inst != nil {
		if !inst.SameBuild(pl.target) {
			return pl, fmt.Errorf("postgresql %s is already installed (not by the agent); install %s refused", inst.EVR(), pl.target.EVR())
		}
		pl.resume = true
	}
	if ents, err := os.ReadDir(defaultDatadir); err == nil && len(ents) > 0 {
		return pl, fmt.Errorf("data directory %s is not empty: an existing server must be adopted, not installed", defaultDatadir)
	}
	port := defaultPort
	if v := p.Settings["port"]; v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 65535 {
			return pl, fmt.Errorf("settings.port %q is not a port", v)
		}
		port = v
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
		c.Close()
		return pl, fmt.Errorf("port %s is in use", port)
	}
	return pl, nil
}

func (h Install) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	_, err := h.plan(ctx, j)
	return err
}

// logDefaults are the log settings the log collection needs (the rpmbuilder package sets the
// same): files, the prefix it reads, statements slower than a second. The file names stay the
// package's (postgresql-%a.log, a week of files written over).
var logDefaults = [][2]string{{"logging_collector", "on"}, {"log_line_prefix", "%t:%r:%u@%d:[%p]: "},
	{"log_min_duration_statement", "1000"}}

// AgentConfText renders conf.d/dba-agent.conf: the job's settings and, unless noArchive, WAL
// archiving into archiveDir (docs/postgresql.md PG5).
func AgentConfText(settings map[string]string, archiveDir string, noArchive bool, jobID string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# written by dba-agent (install %s): edit with the server edit page or a conf restore\n", jobID)
	keys := make([]string, 0, len(settings))
	for k := range settings {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s = %s\n", k, quote(settings[k]))
	}
	// the server log the agent collects (docs/postgresql.md 10), unless the job sets its own
	for _, d := range logDefaults {
		if _, ok := settings[d[0]]; !ok {
			fmt.Fprintf(&b, "%s = %s\n", d[0], quote(d[1]))
		}
	}
	if noArchive {
		b.WriteString("archive_mode = off\n")
		return b.String()
	}
	if _, ok := settings["wal_level"]; !ok {
		b.WriteString("wal_level = replica\n")
	}
	b.WriteString("archive_mode = on\n")
	// a finished file appears under its own name only once complete: the agent ships what it sees
	cmd := fmt.Sprintf("test ! -f %[1]s/%%f && cp %%p %[1]s/%%f.tmp && mv %[1]s/%%f.tmp %[1]s/%%f", archiveDir)
	fmt.Fprintf(&b, "archive_command = %s\n", quote(cmd))
	if _, ok := settings["archive_timeout"]; !ok {
		b.WriteString("archive_timeout = 300\n")
	}
	return b.String()
}

// osUser returns the uid and gid of the server's operating system user.
func (e *Engine) osUser() (int, int, error) {
	u, err := user.Lookup(e.Paths.OSUser)
	if err != nil {
		return 0, 0, err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	return uid, gid, nil
}

// mkdirOwned makes dir (mode) owned by the server's user.
func (e *Engine) mkdirOwned(dir string, mode os.FileMode) error {
	uid, gid, err := e.osUser()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, mode); err != nil {
		return err
	}
	if err := os.Chmod(dir, mode); err != nil {
		return err
	}
	return os.Chown(dir, uid, gid)
}

func (h Install) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	pl, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	res := api.InstallResult{Engine: api.EnginePostgreSQL, Version: pl.target.EVR(), Binlog: !pl.p.NoBinlog}
	if !pl.resume {
		prog("installing "+pl.target.String(), 0.05)
		if err := h.Pkg.Install(ctx, pl.p.Repo, pl.target); err != nil {
			return nil, err
		}
	}

	// settings before the first start: the start initializes the data directory
	conf := filepath.Join(h.Paths.ConfDir, AgentConf)
	prog("configuring "+conf, 0.15)
	if !pl.p.NoBinlog {
		if err := h.mkdirOwned(h.Paths.Archive, 0o700); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(h.Paths.ConfDir, 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(conf, []byte(AgentConfText(pl.p.Settings, h.Paths.Archive, pl.p.NoBinlog, j.ID)), 0o644); err != nil {
		return nil, err
	}
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}

	prog("starting PostgreSQL (initializes "+opts["data_directory"]+")", 0.25)
	if err := h.Sys.EnableNow(ctx, Unit); err != nil {
		return nil, err
	}
	if err := h.waitReady(ctx, opts); err != nil {
		return nil, err
	}

	// passwords: escrow first, then the database (DESIGN 3.5.1)
	prog("escrowing account passwords", 0.4)
	pw := map[string]string{}
	for _, u := range []string{userAgent, userExporter} {
		if pw[u], err = password(); err != nil {
			return nil, err
		}
		v, err := h.Escrow.PutSecret(ctx, SecretName(u), pw[u])
		if err != nil {
			return nil, fmt.Errorf("escrow %s (nothing was changed in PostgreSQL): %w", SecretName(u), err)
		}
		res.Secrets = append(res.Secrets, fmt.Sprintf("%s@%d", SecretName(u), v))
	}
	prog("creating accounts", 0.5)
	stmts, err := accountSQL(pw, true)
	if err != nil {
		return nil, err
	}
	if _, err := h.asPostgres(ctx, opts, stmts); err != nil {
		return nil, errors.New(redact(err.Error(), pw[userAgent], pw[userExporter]))
	}
	if err := writePrivate(h.Paths.Secrets, pgpassLine(hostOr(h.Paths.Host), opts["port"], userAgent, pw[userAgent])); err != nil {
		return nil, err
	}

	exp, _ := catalog.ExporterByName(exporterName)
	xt, err := h.pick(ctx, exp.Repo, exp.Package, "")
	if err != nil {
		return nil, err
	}
	prog("installing "+xt.String(), 0.8)
	if err := h.Pkg.Install(ctx, exp.Repo, xt); err != nil {
		return nil, err
	}
	if err := h.writeExporter(ctx, opts["port"], pw[userExporter]); err != nil {
		return nil, err
	}
	res.Exporter = xt.EVR()
	return json.Marshal(res)
}

func hostOr(h string) string {
	if h == "" {
		return "127.0.0.1"
	}
	return h
}

func (h Install) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	var p api.InstallParams
	_ = json.Unmarshal(j.Params, &p)
	out, err := h.Query(ctx, "SELECT current_setting('server_version'), current_setting('archive_mode')")
	if err != nil {
		return err
	}
	version, mode, _ := strings.Cut(out, "|")
	if (mode == "off") != p.NoBinlog {
		return fmt.Errorf("archive_mode is %s, want WAL archiving %v", mode, !p.NoBinlog)
	}
	prog("PostgreSQL "+version+" answers as "+userAgent, 0.9)
	if err := h.probeExporter(ctx, 30*time.Second); err != nil {
		return fmt.Errorf("postgres_exporter: %w", err)
	}
	prog("postgres_exporter reports pg_up 1", 1)
	return nil
}

// accountSQL creates the agent's accounts (create) or sets their passwords again (after a
// physical restore brought the source's roles). Passwords go in as SCRAM verifiers (PG3).
func accountSQL(pw map[string]string, create bool) (string, error) {
	va, err := ScramVerifier(pw[userAgent])
	if err != nil {
		return "", err
	}
	ve, err := ScramVerifier(pw[userExporter])
	if err != nil {
		return "", err
	}
	if create {
		return fmt.Sprintf(`SET log_statement = 'none';
CREATE ROLE %s WITH LOGIN SUPERUSER REPLICATION PASSWORD %s;
CREATE ROLE %s WITH LOGIN CONNECTION LIMIT 3 PASSWORD %s;
GRANT pg_monitor TO %s;
`, userAgent, literal(va), userExporter, literal(ve), userExporter), nil
	}
	// the source may lack either role (a backup of a server the agent did not install)
	return fmt.Sprintf(`SET log_statement = 'none';
DO $$BEGIN
IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[1]s') THEN CREATE ROLE %[1]s WITH LOGIN SUPERUSER REPLICATION; END IF;
IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '%[3]s') THEN CREATE ROLE %[3]s WITH LOGIN CONNECTION LIMIT 3; END IF;
END$$;
ALTER ROLE %[1]s WITH LOGIN SUPERUSER REPLICATION PASSWORD %[2]s;
ALTER ROLE %[3]s WITH LOGIN PASSWORD %[4]s;
GRANT pg_monitor TO %[3]s;
`, userAgent, literal(va), userExporter, literal(ve)), nil
}

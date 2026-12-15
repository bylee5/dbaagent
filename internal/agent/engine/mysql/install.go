package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Install installs a MySQL server from an rpmbuilder repository, creates the agent's accounts
// with escrowed passwords, and mysqld_exporter (DESIGN 7.2). The backup tool is installed on
// its own (tool_install).
type Install struct{ *Engine }

// fixedAtInit are options mysqld refuses to change after --initialize.
var fixedAtInit = []string{"lower_case_table_names", "innodb_page_size", "innodb_data_file_path", "innodb_log_group_home_dir"}

type installPlan struct {
	p      api.InstallParams
	target pkgmgr.NEVRA
	rule   api.CompatRule
	tool   *pkgmgr.NEVRA
	resume bool // the package is installed but the accounts were never created
}

func (h Install) plan(ctx context.Context, j api.Job) (installPlan, error) {
	var pl installPlan
	if err := json.Unmarshal(j.Params, &pl.p); err != nil {
		return pl, fmt.Errorf("params: %w", err)
	}
	p := &pl.p
	if p.Repo == "" {
		return pl, errors.New("params.repo is required (e.g. mysql84)")
	}
	if catalog.Family(p.Repo) != "mysql" {
		return pl, fmt.Errorf("repository %s does not ship mysql", p.Repo)
	}
	if h.managed() {
		return pl, fmt.Errorf("MySQL is already installed and managed (%s exists); use update", h.Paths.Secrets)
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
			return pl, fmt.Errorf("mysql %s is already installed (not by the agent); install %s refused", inst.EVR(), pl.target.EVR())
		}
		pl.resume = true // a failed install left the package: go on if the data directory is empty
	}
	if pl.rule, pl.tool, err = h.toolFor(ctx, pl.target); err != nil {
		return pl, err
	}
	datadir := defaultDatadir
	if v := p.Settings["datadir"]; v != "" {
		datadir = v
	}
	if ents, err := os.ReadDir(datadir); err == nil && len(ents) > 0 {
		return pl, fmt.Errorf("data directory %s is not empty: an existing server must be adopted, not installed", datadir)
	}
	port := "3306"
	if v := p.Settings["port"]; v != "" {
		port = v
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
		c.Close()
		return pl, fmt.Errorf("port %s is in use", port)
	}
	if _, ok := p.Settings["disable_log_bin"]; ok && !p.NoBinlog {
		return pl, errors.New("settings.disable_log_bin: use no_binlog to turn the binary log off")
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
	res := api.InstallResult{Engine: api.EngineMySQL, Version: pl.target.EVR(), Binlog: !pl.p.NoBinlog}

	if !pl.resume {
		prog("installing "+pl.target.String(), 0.05)
		if err := h.Pkg.Install(ctx, pl.p.Repo, pl.target); err != nil {
			return nil, err
		}
	}

	// my.cnf before the first start: the start initializes the data directory
	prog("configuring "+h.Paths.MyCnf, 0.15)
	set := map[string]string{}
	for k, v := range pl.p.Settings {
		set[k] = v
	}
	var remove []string
	if !pl.p.NoBinlog {
		remove = []string{"disable_log_bin", "skip_log_bin"}
		if _, ok := set["log_bin"]; !ok {
			set["log_bin"] = defaultBinlog
		}
	}
	b, err := os.ReadFile(h.Paths.MyCnf)
	if err != nil {
		return nil, err
	}
	cnf, err := EditServer(string(b), set, remove, "dba-agent install "+j.ID)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(h.Paths.MyCnf, []byte(cnf), 0o644); err != nil {
		return nil, err
	}
	opts := ServerOptions(cnf)
	if !pl.p.NoBinlog && (strings.ToUpper(opts["gtid_mode"]) != "ON" || strings.ToUpper(opts["enforce_gtid_consistency"]) != "ON") {
		return nil, errors.New("PITR needs gtid_mode=ON and enforce_gtid_consistency=ON in my.cnf (or settings)")
	}
	if opts, err = h.serverOptions(); err != nil {
		return nil, err
	}
	socket, errLog := opts["socket"], opts["log_error"]

	prog("starting mysqld (initializes "+opts["datadir"]+")", 0.25)
	if err := h.Sys.EnableNow(ctx, Unit); err != nil {
		return nil, err
	}
	if err := h.waitAlive(ctx, socket, errLog); err != nil {
		return nil, err
	}
	logText, err := os.ReadFile(errLog)
	if err != nil {
		return nil, err
	}
	temp, err := TemporaryPassword(string(logText))
	if err != nil {
		return nil, err
	}

	// passwords: escrow first, then the database (DESIGN 3.5.1)
	prog("escrowing account passwords", 0.4)
	pw := map[string]string{}
	for _, u := range []string{userRoot, userAgent, userExporter} {
		if pw[u], err = password(); err != nil {
			return nil, err
		}
		v, err := h.Escrow.PutSecret(ctx, SecretName(u), pw[u])
		if err != nil {
			return nil, fmt.Errorf("escrow %s (nothing was changed in MySQL): %w", SecretName(u), err)
		}
		res.Secrets = append(res.Secrets, fmt.Sprintf("%s@%d", SecretName(u), v))
	}

	prog("creating accounts", 0.5)
	stmts := accountSQL(pw)
	if _, err := h.cli(ctx, "root", temp, socket, []string{"--connect-expired-password", "--batch"}, stmts); err != nil {
		return nil, fmt.Errorf("%s (passwords are escrowed; the root password is %s)", redact(err.Error(), pw[userRoot], pw[userAgent], pw[userExporter]), SecretName(userRoot))
	}
	if err := writePrivate(h.Paths.Secrets, clientFile(userAgent, pw[userAgent], socket)); err != nil {
		return nil, err
	}

	// an installed backup tool too old for this server is upgraded (D15); a missing one is not
	// installed: tools are chosen on their own (docs/server-edit.md 3)
	if pl.tool != nil {
		prog("upgrading "+pl.tool.String()+" (backup tool, D15)", 0.65)
		if err := h.Pkg.Install(ctx, pl.rule.ToolRepo, *pl.tool); err != nil {
			return nil, err
		}
	}
	if t, _ := h.Pkg.Installed(ctx, pl.rule.ToolPackage); pl.rule.ToolPackage != "" && t != nil {
		res.Tool = t.EVR()
	}

	exp, _ := catalog.ExporterByName("mysqld_exporter")
	xt, err := h.latest(ctx, exp.Repo, exp.Package)
	if err != nil {
		return nil, err
	}
	prog("installing "+xt.String(), 0.8)
	if err := h.Pkg.Install(ctx, exp.Repo, xt); err != nil {
		return nil, err
	}
	if err := writeKeepingOwner(h.Paths.ExporterCnf, clientFile(userExporter, pw[userExporter], socket)); err != nil {
		return nil, err
	}
	if err := h.Sys.EnableNow(ctx, ExporterUnit); err != nil {
		return nil, err
	}
	if err := h.Sys.Control(ctx, "restart", ExporterUnit); err != nil { // re-read the account file
		return nil, err
	}
	res.Exporter = xt.EVR()
	return json.Marshal(res)
}

func (h Install) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	var p api.InstallParams
	_ = json.Unmarshal(j.Params, &p)
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	var version string
	var logBin int
	if err := db.QueryRowContext(ctx, "SELECT VERSION(), @@log_bin").Scan(&version, &logBin); err != nil {
		return fmt.Errorf("connecting as %s: %w", userAgent, err)
	}
	if (logBin == 1) == p.NoBinlog {
		return fmt.Errorf("log_bin is %d, want %v", logBin, !p.NoBinlog)
	}
	prog("MySQL "+version+" answers as "+userAgent, 0.9)
	if err := h.probeExporter(ctx, 30*time.Second); err != nil {
		return fmt.Errorf("mysqld_exporter: %w", err)
	}
	prog("mysqld_exporter reports mysql_up 1", 1)
	return nil
}

// accountSQL sets the root password and creates the agent's accounts on a freshly
// initialized server (install, and restore's re-initialization with the same passwords).
func accountSQL(pw map[string]string) string {
	return fmt.Sprintf(`ALTER USER 'root'@'localhost' IDENTIFIED BY '%s';
CREATE USER '%s'@'localhost' IDENTIFIED BY '%s';
GRANT ALL PRIVILEGES ON *.* TO '%s'@'localhost' WITH GRANT OPTION;
CREATE USER '%s'@'localhost' IDENTIFIED BY '%s' WITH MAX_USER_CONNECTIONS 3;
GRANT PROCESS, REPLICATION CLIENT, SELECT ON *.* TO '%s'@'localhost';
`, pw[userRoot], userAgent, pw[userAgent], userAgent, userExporter, pw[userExporter], userExporter)
}

// writeKeepingOwner rewrites a file a package installed, keeping its owner and mode
// (/etc/mysqld-exporter/my.cnf is 0640 root:mysqld_exporter).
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

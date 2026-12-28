package mssql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/mssqlpatch"
	"github.com/bylee5/dbaagent/internal/api"
)

// Install is the mssql_install job (docs/mssql-install.md 4): SQL Server 2019 or 2022 from the
// repository's install media, set up to the company standard (3), then dba_agent made as in
// mssql_adopt and sa disabled. It does not undo a failed install.
type Install struct {
	*Engine
	Repo mssqlpatch.Repo
	// Dir holds the configuration file while setup runs (<state>\install: SYSTEM and
	// Administrators only), because it carries the sa password.
	Dir string
	// Services restarts SQL Server for the fixed port; nil: the restart is left to a person.
	Services ServiceControl

	// The rest are Windows by default and fakes in tests.
	Verify        mssqlpatch.Verifier
	Mount         func(ctx context.Context, iso string) (root string, dismount func(), err error)
	Builds        func(ctx context.Context, path string) ([]string, error)
	Exec          func(ctx context.Context, exe string, args ...string) (code int, err error)
	Pending       func() (bool, []string)
	InstallerBusy func() bool
	Free          func(path string) (uint64, error)
	Summary       func(major int) string
	SetPort       func(instance string, port int) error
	Memory        func() (totalMB, cpus int)
	// Configure connects as sa after setup and does the SQL part of CONFIGURE (default
	// configure); Inspect reads the instance as dba_agent for POSTCHECK (default over the
	// account file).
	Configure func(ctx context.Context, addr, saPassword string, res *api.MSSQLInstallResult, prog jobrunner.Progress) error
	Inspect   func(ctx context.Context) (ServerInfo, bool, error) // info, sa disabled
	// Timeout bounds setup (default 2h); Connect bounds the wait for the first sa login
	// (default 5m), Poll its retry interval (default 5s).
	Timeout, Connect, Poll time.Duration
}

// win reuses the patch job's Windows defaults for the same fakes.
func (h Install) win() Patch {
	return Patch{Exec: h.Exec, Pending: h.Pending, InstallerBusy: h.InstallerBusy, Free: h.Free, Summary: h.Summary}
}

func (h Install) mount(ctx context.Context, iso string) (string, func(), error) {
	if h.Mount != nil {
		return h.Mount(ctx, iso)
	}
	return mssqlpatch.MountISO(ctx, iso)
}

func (h Install) builds(ctx context.Context, path string) ([]string, error) {
	if h.Builds != nil {
		return h.Builds(ctx, path)
	}
	return mssqlpatch.FileBuilds(ctx, path)
}

func (h Install) verify(ctx context.Context, path string) error {
	if h.Verify != nil {
		return h.Verify(ctx, path)
	}
	return mssqlpatch.Authenticode(ctx, path)
}

func (h Install) memory() (int, int) {
	if h.Memory != nil {
		return h.Memory()
	}
	return physicalMemoryMB(), runtime.NumCPU()
}

func (h Install) setPort(instance string, port int) error {
	if h.SetPort != nil {
		return h.SetPort(instance, port)
	}
	return setTCPPort(instance, port)
}

func parseInstall(j api.Job) (api.MSSQLInstallParams, error) {
	var p api.MSSQLInstallParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	return p, p.Normalize()
}

// installPlan is what PRECHECK finds and RUN uses.
type installPlan struct {
	media, build string
	size         int64
	patch        *api.MSSQLPatch
	patchSize    int64
}

// plan checks the host and finds the media and the patch (docs/mssql-install.md 4.2 PRECHECK).
func (h Install) plan(ctx context.Context, p api.MSSQLInstallParams) (installPlan, error) {
	var pl installPlan
	if h.Server != "" {
		return pl, errors.New("agent.yaml sets mssql.server: this agent manages a SQL Server elsewhere")
	}
	if h.Find != nil {
		fs, err := h.Find()
		if err != nil {
			return pl, err
		}
		if len(fs) > 0 {
			return pl, fmt.Errorf("SQL Server is already installed (%s): one instance per server", names(fs))
		}
	}
	if on, why := h.win().pending(); on {
		return pl, fmt.Errorf("Windows waits for a restart (%s): restart the server first", strings.Join(why, ", "))
	}
	if h.win().busy() {
		return pl, errors.New("another installer is running (Windows Installer holds Global\\_MSIExecute)")
	}
	var err error
	if pl.media, pl.build, pl.size, err = h.Repo.Media(ctx, p.Major, p.Build, p.Edition); err != nil {
		return pl, err
	}
	if p.Patch != api.InstallPatchNone {
		all, err := h.Repo.List(ctx, api.MSSQLMajorOf(p.Major))
		if err != nil {
			return pl, err
		}
		if pl.patch, err = api.InstallPatch(all, pl.build, p.Patch, p.PatchKB); err != nil {
			return pl, err
		}
		if pl.patch != nil {
			if pl.patchSize, err = h.Repo.Size(ctx, api.MSSQLMajorOf(p.Major), *pl.patch); err != nil {
				return pl, err
			}
		}
	}
	drive := filepath.VolumeName(p.Root) + `\`
	free, err := h.win().free(drive)
	if err != nil {
		return pl, fmt.Errorf("drive %s: %w", drive, err)
	}
	need := uint64(pl.size+pl.patchSize)*2 + 20<<30
	if free < need {
		return pl, fmt.Errorf("%s has %d MB free, the install needs %d MB (2 x media and patch + 20 GB)", drive, free>>20, need>>20)
	}
	return pl, nil
}

func (h Install) Precheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	p, err := parseInstall(j)
	if err != nil {
		return err
	}
	pl, err := h.plan(ctx, p)
	if err != nil {
		return err
	}
	msg := fmt.Sprintf("%s (%d MB)", pl.media, pl.size>>20)
	if pl.patch != nil {
		msg += fmt.Sprintf(" with %s %s → %s", pl.patch.KB, pl.patch.Level, pl.patch.Build)
	}
	prog(msg, 0.02)
	return nil
}

// services are the instance's engine and agent services.
func services(instance string) (engine, agent string) {
	if instance == DefaultInstance {
		return DefaultInstance, "SQLSERVERAGENT"
	}
	return "MSSQL$" + instance, "SQLAgent$" + instance
}

// maxMemory is the standard max server memory: all but max(4 GB, 10%), at least 2 GB; 0 when
// the memory is unknown (setup's recommendation then).
func maxMemory(totalMB int) int {
	if totalMB <= 0 {
		return 0
	}
	return max(2048, totalMB-max(4096, totalMB/10))
}

// installConfig is setup's configuration file without the sa password (docs/mssql-install.md 3).
func installConfig(p api.MSSQLInstallParams, cpus, maxMemMB int, updateSource string) [][2]string {
	svc, agt := services(p.Instance)
	opts := [][2]string{
		{"ACTION", "Install"}, {"FEATURES", "SQLENGINE"}, {"INSTANCENAME", p.Instance}, {"INSTANCEID", p.Instance},
		{"QUIET", "True"}, {"IACCEPTSQLSERVERLICENSETERMS", "True"}, {"SUPPRESSPRIVACYSTATEMENTNOTICE", "True"},
		{"INDICATEPROGRESS", "False"}, {"UpdateEnabled", map[bool]string{true: "True", false: "False"}[updateSource != ""]},
		{"SQLCOLLATION", p.Collation}, {"SECURITYMODE", "SQL"}, {"SQLSYSADMINACCOUNTS", `BUILTIN\Administrators`},
		{"SQLSVCACCOUNT", `NT Service\` + svc}, {"SQLSVCSTARTUPTYPE", "Automatic"}, {"SQLSVCINSTANTFILEINIT", "True"},
		{"AGTSVCACCOUNT", `NT Service\` + agt}, {"AGTSVCSTARTUPTYPE", "Automatic"}, {"BROWSERSVCSTARTUPTYPE", "Disabled"},
		{"TCPENABLED", "1"}, {"NPENABLED", "0"},
		{"INSTALLSQLDATADIR", p.Root}, {"SQLUSERDBDIR", p.Root + `\Data`}, {"SQLUSERDBLOGDIR", p.Root + `\Log`},
		{"SQLBACKUPDIR", p.Root + `\Backup`}, {"SQLTEMPDBDIR", p.Root + `\TempDB`}, {"SQLTEMPDBLOGDIR", p.Root + `\TempDB`},
		{"SQLTEMPDBFILECOUNT", strconv.Itoa(max(1, min(8, cpus)))}, {"SQLTEMPDBFILESIZE", "512"}, {"SQLTEMPDBLOGFILESIZE", "512"},
	}
	if maxMemMB > 0 {
		opts = append(opts, [2]string{"SQLMAXMEMORY", strconv.Itoa(maxMemMB)}, [2]string{"SQLMINMEMORY", "0"},
			[2]string{"USESQLRECOMMENDEDMEMORYLIMITS", "False"})
	} else {
		opts = append(opts, [2]string{"USESQLRECOMMENDEDMEMORYLIMITS", "True"})
	}
	if updateSource != "" {
		opts = append(opts, [2]string{"UpdateSource", updateSource})
	}
	return opts
}

// iniText renders the options; setup reads UTF-16 with a byte order mark.
func iniText(opts [][2]string) string {
	var b strings.Builder
	b.WriteString("; dba-agent mssql_install\r\n[OPTIONS]\r\n")
	for _, o := range opts {
		fmt.Fprintf(&b, "%s=\"%s\"\r\n", o[0], o[1])
	}
	return b.String()
}

func utf16File(s string) []byte {
	u := utf16.Encode([]rune("\ufeff" + s))
	b := make([]byte, 2*len(u))
	for i, c := range u {
		b[2*i], b[2*i+1] = byte(c), byte(c>>8)
	}
	return b
}

func (h Install) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := parseInstall(j)
	if err != nil {
		return nil, err
	}
	if h.Lock != nil {
		h.Lock.Lock()
		defer h.Lock.Unlock()
	}
	pl, err := h.plan(ctx, p)
	if err != nil {
		return nil, err
	}
	res := api.MSSQLInstallResult{Instance: p.Instance, Media: pl.media, MediaBuild: pl.build, Port: p.Port}
	fail := func(err error) (json.RawMessage, error) {
		raw, _ := json.Marshal(res)
		return raw, err
	}
	want := pl.build
	if pl.patch != nil {
		res.PatchKB, want = pl.patch.KB, pl.patch.Build
	}
	if p.Edition == api.EditionDeveloper {
		res.Warnings = append(res.Warnings, "Developer edition: for development and testing only")
	}

	// DOWNLOAD
	work := filepath.Join(p.Root, "install", j.ID)
	defer os.RemoveAll(work)
	prog(fmt.Sprintf("downloading %s (%d MB)", pl.media, pl.size>>20), 0.05)
	iso, err := h.Repo.DownloadMedia(ctx, p.Major, pl.media, work)
	if err != nil {
		return fail(err)
	}
	update := ""
	if pl.patch != nil {
		prog("downloading "+pl.patch.File, 0.15)
		if _, err := h.Repo.Download(ctx, api.MSSQLMajorOf(p.Major), *pl.patch, work, h.Verify); err != nil {
			return fail(err)
		}
		update = filepath.Join(work, pl.patch.KB)
	}

	// SETUP
	prog("mounting "+pl.media, 0.2)
	root, dismount, err := h.mount(ctx, iso)
	if err != nil {
		return fail(err)
	}
	defer dismount()
	setup := filepath.Join(root, "setup.exe")
	if _, err := os.Stat(setup); err != nil {
		return fail(fmt.Errorf("%s has no setup.exe: %w", pl.media, err))
	}
	if err := h.verify(ctx, setup); err != nil {
		return fail(err)
	}
	if bs, err := h.builds(ctx, setup); err != nil {
		return fail(err)
	} else if !slices.Contains(bs, pl.build) {
		return fail(fmt.Errorf("setup.exe of %s is %v, the name says %s", pl.media, bs, pl.build))
	}
	total, cpus := h.memory()
	mem := p.MaxMemoryMB
	if mem == 0 {
		mem = maxMemory(total)
	}
	sa, err := password()
	if err != nil {
		return fail(err)
	}
	if err := os.MkdirAll(h.Dir, 0o700); err != nil {
		return fail(err)
	}
	conf := filepath.Join(h.Dir, j.ID+".ini")
	text := iniText(installConfig(p, cpus, mem, update))
	if err := os.WriteFile(conf, utf16File(text+"SAPWD=\""+sa+"\"\r\n"), 0o600); err != nil {
		return fail(err)
	}
	defer os.Remove(conf)
	prog(fmt.Sprintf("running setup.exe for %s %s %s (can take 30 minutes)", p.Instance, p.Edition, want), 0.25)
	sctx, cancel := context.WithTimeout(ctx, dur(h.Timeout, 2*time.Hour))
	code, err := h.win().exec(sctx, setup, "/ConfigurationFile="+conf)
	cancel()
	os.Remove(conf)
	res.ExitCode = code
	res.Summary = readSummary(h.win().summaryFile(api.MSSQLMajorOf(p.Major)))
	if err != nil {
		return fail(fmt.Errorf("running setup.exe: %w", err))
	}
	if code != 0 && code != 3010 {
		return fail(fmt.Errorf("setup.exe ended with exit code %d: %s", code, oneLine(res.Summary)))
	}

	// CONFIGURE
	prog(fmt.Sprintf("setup exit code %d; TCP port %d", code, p.Port), 0.7)
	if err := h.setPort(p.Instance, p.Port); err != nil {
		return fail(fmt.Errorf("TCP port: %w", err))
	}
	svc, agt := services(p.Instance)
	if h.Services != nil {
		_ = h.Services.Control(ctx, "stop", agt)
		if err := h.Services.Control(ctx, "restart", svc); err != nil {
			return fail(fmt.Errorf("restarting %s for the port: %w", svc, err))
		}
		if err := h.Services.Control(ctx, "start", agt); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("%s did not start: %v", agt, err))
		}
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(p.Port))
	configure := h.configure
	if h.Configure != nil {
		configure = h.Configure
	}
	if err := configure(ctx, addr, sa, &res, prog); err != nil {
		return fail(err)
	}
	if p.Firewall {
		rule := fmt.Sprintf("name=SQL Server (%s) TCP %d", p.Instance, p.Port)
		if c, _ := h.win().exec(ctx, "netsh.exe", "advfirewall", "firewall", "show", "rule", rule); c != 0 {
			if c, err := h.win().exec(ctx, "netsh.exe", "advfirewall", "firewall", "add", "rule", rule, "dir=in", "action=allow",
				"protocol=TCP", "localport="+strconv.Itoa(p.Port)); err != nil || c != 0 {
				res.Warnings = append(res.Warnings, fmt.Sprintf("firewall rule: exit code %d %v", c, err))
			}
		}
	}
	pend, why := h.win().pending()
	res.RebootRequired, res.RebootReasons = code == 3010 || pend, why
	if code == 3010 && !pend {
		res.RebootReasons = append(res.RebootReasons, "setup exit code 3010")
	}
	if err := h.check(ctx, p, want, &res); err != nil {
		return fail(err)
	}
	prog(fmt.Sprintf("SQL Server %s %s on TCP %d", res.Edition, res.Version, p.Port), 0.95)
	return json.Marshal(res)
}

// configure is the SQL part of CONFIGURE: the standard settings, dba_agent, sa disabled.
func (h Install) configure(ctx context.Context, addr, sa string, res *api.MSSQLInstallResult, prog jobrunner.Progress) error {
	deadline := time.Now().Add(dur(h.Connect, 5*time.Minute))
	var db *sql.DB
	for {
		var err error
		if db, err = open(ctx, DSN(addr, "sa", sa, "master")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("connect as sa to %s: %w", addr, redact(err, sa))
		}
		prog("waiting for SQL Server: "+oneLine(redact(err, sa).Error()), 0.72)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(dur(h.Poll, 5*time.Second)):
		}
	}
	defer db.Close()
	prog("sp_configure: backup compression and checksum, cost threshold 50, ad hoc workloads, remote DAC", 0.75)
	if _, err := db.ExecContext(ctx, `EXEC sp_configure 'show advanced options', 1; RECONFIGURE;
EXEC sp_configure 'backup compression default', 1;
EXEC sp_configure 'backup checksum default', 1;
EXEC sp_configure 'cost threshold for parallelism', 50;
EXEC sp_configure 'optimize for ad hoc workloads', 1;
EXEC sp_configure 'remote admin connections', 1;
RECONFIGURE;`); err != nil {
		return fmt.Errorf("sp_configure: %w", err)
	}
	v, _, err := makeAgentLogin(ctx, h.Engine, db, addr, func(m string, f float64) { prog(m, 0.75+f/10) })
	if err != nil {
		return err
	}
	res.Login, res.SecretVersion = Login, v
	acct, err := ReadAccount(h.Secrets)
	if err != nil {
		return err
	}
	agent, err := open(ctx, DSN(addr, Login, acct.Password, "master"))
	if err != nil {
		return fmt.Errorf("connect as %s: %w", Login, err)
	}
	defer agent.Close()
	prog("disabling sa", 0.88)
	if _, err := agent.ExecContext(ctx, `ALTER LOGIN [sa] DISABLE`); err != nil {
		return fmt.Errorf("disabling sa: %w", err)
	}
	res.SADisabled = true
	return nil
}

func (h Install) inspect(ctx context.Context) (ServerInfo, bool, error) {
	if h.Inspect != nil {
		return h.Inspect(ctx)
	}
	db, err := h.Open(ctx, "master")
	if err != nil {
		return ServerInfo{}, false, err
	}
	defer db.Close()
	info, err := Info(ctx, db)
	if err != nil {
		return info, false, err
	}
	var off bool
	err = db.QueryRowContext(ctx, `SELECT is_disabled FROM sys.server_principals WHERE sid = 0x01`).Scan(&off)
	return info, off, err
}

// check is POSTCHECK: as dba_agent, the edition, the build, mixed mode and sa disabled.
func (h Install) check(ctx context.Context, p api.MSSQLInstallParams, want string, res *api.MSSQLInstallResult) error {
	info, saOff, err := h.inspect(ctx)
	if err != nil {
		return fmt.Errorf("connect as %s: %w", Login, err)
	}
	res.Version, res.Edition = info.Version, info.Edition
	var bad []string
	if !strings.HasPrefix(strings.ToLower(info.Edition), p.Edition+" edition") {
		bad = append(bad, fmt.Sprintf("edition %q, not %s (no product key in the media gives Evaluation)", info.Edition, p.Edition))
	}
	if info.Version != want {
		bad = append(bad, fmt.Sprintf("version %s, not %s", info.Version, want))
	}
	if info.IntegratedOnly {
		bad = append(bad, "Windows authentication only, not mixed mode")
	}
	if !saOff {
		bad = append(bad, "sa is enabled")
	}
	if len(bad) > 0 {
		return fmt.Errorf("after the install: %s", strings.Join(bad, "; "))
	}
	return nil
}

func (h Install) Postcheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := parseInstall(j)
	if err != nil {
		return err
	}
	info, saOff, err := h.inspect(ctx)
	if err != nil {
		return fmt.Errorf("connect as %s: %w", Login, err)
	}
	if info.IntegratedOnly || !saOff || !strings.HasPrefix(strings.ToLower(info.Edition), p.Edition) {
		return fmt.Errorf("SQL Server %s %s: mixed mode %v, sa disabled %v", info.Edition, info.Version, !info.IntegratedOnly, saOff)
	}
	return nil
}

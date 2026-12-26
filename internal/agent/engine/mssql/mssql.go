// Package mssql manages a SQL Server instance on a Windows host: finding it, the dba_agent login
// (mssql_adopt), backups, restores and its logs (docs/windows-mssql.md 5).
package mssql

import (
	"bufio"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/microsoft/go-mssqldb" // sqlserver driver

	"github.com/bylee5/dbaagent/internal/agent/secfile"
	"github.com/bylee5/dbaagent/internal/api"
)

// Login is the agent's SQL login (DESIGN 3.5.2).
const Login = "dba_agent"

// SecretName is the escrow name of a login's password.
func SecretName(login string) string { return "mssql." + login }

// DefaultInstance is the service-less name of the default instance.
const DefaultInstance = "MSSQLSERVER"

// Escrow stores secrets on the controller (DESIGN 3.5.1).
type Escrow interface {
	PutSecret(ctx context.Context, name, value string) (int, error)
}

// Found is an instance discovered on the host (the registry on Windows).
type Found struct {
	Name       string // MSSQLSERVER or the instance name
	ID         string // MSSQL16.SQLEXPRESS
	Service    string // MSSQLSERVER or MSSQL$SQLEXPRESS
	Version    string // Setup\\PatchLevel (16.0.1230.4)
	Edition    string
	DataRoot   string
	BackupDir  string
	Port       int  // the static TCP port (IPAll), else the dynamic one
	TCP        bool // TCP/IP is enabled
	Running    bool // the service runs
	ServiceSet bool // Running was read
}

// Engine is the SQL Server instance of the host.
type Engine struct {
	// Instance picks one when Find returns several (agent.yaml mssql.instance).
	Instance string
	// Server overrides the address (host,port or host:port) the agent connects to.
	Server string
	// Secrets is the dba_agent account file (secrets\\mssql.cnf).
	Secrets string
	Escrow  Escrow
	Lock    *sync.Mutex
	// Find lists the instances on the host; nil finds none (non-Windows hosts use Server).
	Find func() ([]Found, error)
	// BackupDir is where BACKUP writes, as SQL Server sees it (agent.yaml mssql.backup_dir);
	// empty: <the instance's BackupDirectory>\dba-agent, which its service account can write.
	BackupDir string
	// LocalDir is the same directory as the agent sees it; empty: BackupDir. They differ only
	// when SQL Server runs elsewhere (a test container with a bind mount).
	LocalDir string
	// Patches lists the repository's patches of a major and when it said so
	// (docs/mssql-patch.md 4.1); nil: not reported.
	Patches func(ctx context.Context, major int) ([]api.MSSQLPatch, time.Time)
}

// Staging returns the backup staging directory as SQL Server and as the agent see it.
func (e *Engine) Staging(f Found) (server, local string, err error) {
	server = e.BackupDir
	if server == "" {
		if f.BackupDir == "" {
			return "", "", errors.New("no backup directory: set mssql.backup_dir in agent.yaml")
		}
		server = SrvJoin(f.BackupDir, "dba-agent")
	}
	local = e.LocalDir
	if local == "" {
		local = server
	}
	return server, local, nil
}

// SrvJoin joins path elements with the separator the server path uses: \ on Windows, / for
// SQL Server on Linux (the test container).
func SrvJoin(dir string, elem ...string) string {
	sep := "\\"
	if !strings.Contains(dir, "\\") && strings.HasPrefix(dir, "/") {
		sep = "/"
	}
	out := strings.TrimRight(dir, "/\\")
	for _, e := range elem {
		out += sep + e
	}
	return out
}

// ErrNoInstance is returned when the host has no SQL Server instance.
var ErrNoInstance = errors.New("no SQL Server instance on this host")

// Pick returns the instance to manage (docs/windows-mssql.md 5.1, one per host).
func (e *Engine) Pick() (Found, error) {
	var fs []Found
	if e.Find != nil {
		var err error
		if fs, err = e.Find(); err != nil {
			return Found{}, err
		}
	}
	if len(fs) == 0 {
		if e.Server != "" { // a test container or a remote address set by hand
			return Found{Name: e.Instance, Running: true}, nil
		}
		return Found{}, ErrNoInstance
	}
	if e.Instance != "" {
		for _, f := range fs {
			if strings.EqualFold(f.Name, e.Instance) {
				return f, nil
			}
		}
		return Found{}, fmt.Errorf("mssql.instance %q not found (have %s)", e.Instance, names(fs))
	}
	if len(fs) > 1 {
		return Found{}, fmt.Errorf("%d SQL Server instances (%s): set mssql.instance in agent.yaml", len(fs), names(fs))
	}
	return fs[0], nil
}

func names(fs []Found) string {
	var n []string
	for _, f := range fs {
		n = append(n, f.Name)
	}
	sort.Strings(n)
	return strings.Join(n, ", ")
}

// Address is where to connect: Server, else the instance's TCP port on localhost.
func (e *Engine) Address(f Found) (string, error) {
	if e.Server != "" {
		return e.Server, nil
	}
	if !f.TCP || f.Port == 0 {
		return "", fmt.Errorf("instance %s does not listen on TCP: enable TCP/IP in SQL Server Configuration Manager", f.Name)
	}
	return net.JoinHostPort("localhost", strconv.Itoa(f.Port)), nil
}

// DSN builds a go-mssqldb URL. Loopback connections trust the instance's self-signed
// certificate; others verify it.
func DSN(addr, user, password, database string) string {
	host, port := addr, ""
	if h, p, ok := strings.Cut(addr, ","); ok { // SQL Server style host,port
		host, port = h, p
	} else if h, p, err := net.SplitHostPort(addr); err == nil {
		host, port = h, p
	}
	u := url.URL{Scheme: "sqlserver", User: url.UserPassword(user, password), Host: host}
	if port != "" {
		u.Host = net.JoinHostPort(host, port)
	}
	q := url.Values{}
	if database != "" {
		q.Set("database", database)
	}
	q.Set("app name", "dba-agent")
	q.Set("encrypt", "true")
	if loopback(host) {
		q.Set("TrustServerCertificate", "true")
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Account is a login read from the account file.
type Account struct {
	User, Password, Server string
}

// ReadAccount reads the [dba_agent] section of path.
func ReadAccount(path string) (Account, error) {
	f, err := os.Open(path)
	if err != nil {
		return Account{}, err
	}
	defer f.Close()
	var a Account
	sec := ""
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line[0] == ';' || line[0] == '#' {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec = line[1 : len(line)-1]
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || sec != Login {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "user":
			a.User = v
		case "password":
			a.Password = v
		case "server":
			a.Server = v
		}
	}
	if err := sc.Err(); err != nil {
		return Account{}, err
	}
	if a.User == "" || a.Password == "" {
		return Account{}, fmt.Errorf("%s: no user or password in [%s]", path, Login)
	}
	return a, nil
}

// WriteAccount writes the account file readable by SYSTEM and Administrators only.
func WriteAccount(path string, a Account) error {
	body := fmt.Sprintf("; written by dba-agent (docs/windows-mssql.md 5.1); do not edit\n[%s]\nuser=%s\npassword=%s\nserver=%s\n",
		Login, a.User, a.Password, a.Server)
	return secfile.WriteFile(path, []byte(body))
}

// Managed reports whether the agent's account file exists: the instance was adopted.
func (e *Engine) Managed() bool {
	_, err := os.Stat(e.Secrets)
	return err == nil
}

// Open connects as dba_agent to database ("" is master).
func (e *Engine) Open(ctx context.Context, database string) (*sql.DB, error) {
	a, err := ReadAccount(e.Secrets)
	if err != nil {
		return nil, err
	}
	addr := a.Server
	if e.Server != "" {
		addr = e.Server
	}
	return open(ctx, DSN(addr, a.User, a.Password, database))
}

func open(ctx context.Context, dsn string) (*sql.DB, error) {
	db, err := sql.Open("sqlserver", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	db.SetConnMaxIdleTime(time.Minute)
	pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(pctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// ServerInfo is what SERVERPROPERTY tells.
type ServerInfo struct {
	Version, Level, Update, UpdateRef, Edition, Instance, ErrorLog string
	Major                                                          int
	IntegratedOnly                                                 bool
}

// Info reads the instance's properties.
func Info(ctx context.Context, db *sql.DB) (ServerInfo, error) {
	var i ServerInfo
	var update, ref, inst, elog sql.NullString
	var integ int
	err := db.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)),
		CAST(SERVERPROPERTY('ProductLevel') AS nvarchar(64)), CAST(SERVERPROPERTY('ProductUpdateLevel') AS nvarchar(64)),
		CAST(SERVERPROPERTY('ProductUpdateReference') AS nvarchar(64)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)), CAST(SERVERPROPERTY('InstanceName') AS nvarchar(128)),
		CAST(SERVERPROPERTY('ErrorLogFileName') AS nvarchar(512)), CAST(SERVERPROPERTY('IsIntegratedSecurityOnly') AS int)`).
		Scan(&i.Version, &i.Level, &update, &ref, &i.Edition, &inst, &elog, &integ)
	if err != nil {
		return i, err
	}
	i.Update, i.UpdateRef, i.Instance, i.ErrorLog, i.IntegratedOnly = update.String, ref.String, inst.String, elog.String, integ == 1
	if i.Instance == "" {
		i.Instance = DefaultInstance
	}
	i.Major, _ = strconv.Atoi(strings.SplitN(i.Version, ".", 2)[0])
	return i, nil
}

// Label is the version as the web shows it: 16.0.4175.1 (2022 CU19).
func (i ServerInfo) Label() string {
	year := map[int]string{13: "2016", 14: "2017", 15: "2019", 16: "2022", 17: "2025"}[i.Major]
	lvl := i.Update
	if lvl == "" && i.Level != "RTM" {
		lvl = i.Level
	}
	switch {
	case year != "" && lvl != "":
		return i.Version + " (" + year + " " + lvl + ")"
	case year != "":
		return i.Version + " (" + year + ")"
	}
	return i.Version
}

// Databases lists the databases with their recovery model and size.
func Databases(ctx context.Context, db *sql.DB) ([]api.InstanceDB, error) {
	rows, err := db.QueryContext(ctx, `SELECT d.name, d.recovery_model_desc, d.state_desc,
		COALESCE((SELECT SUM(CAST(size AS bigint)) * 8 / 1024 FROM sys.master_files f WHERE f.database_id = d.database_id), 0)
		FROM sys.databases d WHERE d.name <> 'tempdb' ORDER BY d.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.InstanceDB
	for rows.Next() {
		var d api.InstanceDB
		if err := rows.Scan(&d.Name, &d.Recovery, &d.State, &d.SizeMB); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Detect reports the instance for the inventory; nil when the host has none.
func (e *Engine) Detect(ctx context.Context) *api.Instance {
	f, err := e.Pick()
	if err != nil {
		return nil
	}
	in := &api.Instance{Engine: api.EngineMSSQL, Name: f.Name, Version: f.Version, Edition: f.Edition, Port: f.Port,
		Datadir: f.DataRoot, Active: f.Running, Managed: e.Managed()}
	if api.ValidBuild(f.Version) { // the registry's PatchLevel until the instance answers
		in.Build, in.Branch = f.Version, api.MSSQLBranch(f.Version)
	}
	defer e.patches(ctx, in)
	if !in.Managed {
		return in
	}
	cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	db, err := e.Open(cctx, "")
	if err != nil {
		return in
	}
	defer db.Close()
	in.Active = true
	if i, err := Info(cctx, db); err == nil {
		in.Version, in.Edition, in.Name = i.Label(), i.Edition, i.Instance
		in.Build, in.Branch, in.UpdateLevel, in.UpdateRef = i.Version, api.MSSQLBranch(i.Version), i.Update, i.UpdateRef
	}
	in.Databases, _ = Databases(cctx, db)
	return in
}

// patches fills in the repository's patches that fit the instance's build.
func (e *Engine) patches(ctx context.Context, in *api.Instance) {
	if e.Patches == nil || in.Build == "" {
		return
	}
	all, at := e.Patches(ctx, api.BuildMajor(in.Build))
	in.Patches, in.PatchesAt = api.ApplicableMSSQLPatches(all, in.Build), at
}

// password returns a random 32-character password of letters and digits: safe in T-SQL string
// literals and the account file, and it meets the Windows password policy's character classes.
func password() (string, error) {
	const lower, upper, digit = "abcdefghijkmnopqrstuvwxyz", "ABCDEFGHJKLMNPQRSTUVWXYZ", "23456789"
	const alphabet = lower + upper + digit
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	// one of each class, so CHECK_POLICY would accept it too
	b[0], b[1], b[2] = lower[int(b[0])%len(lower)], upper[int(b[1])%len(upper)], digit[int(b[2])%len(digit)]
	return string(b), nil
}

// quoteName is QUOTENAME for identifiers built into DDL.
func quoteName(s string) string { return "[" + strings.ReplaceAll(s, "]", "]]") + "]" }

// quoteString is a T-SQL N” literal.
func quoteString(s string) string { return "N'" + strings.ReplaceAll(s, "'", "''") + "'" }

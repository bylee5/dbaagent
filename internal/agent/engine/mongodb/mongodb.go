// Package mongodb installs, updates, backs up and restores the MongoDB server of an rpmbuilder
// `mongodb` package as a single-member replica set (DESIGN 7.6-7.8): /etc/mongodb/mongod.conf,
// mongod.service, keyFile /etc/mongodb/keyfile.
package mongodb

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bylee5/dbaagent/internal/agent/pkgjobs"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Names fixed by the rpmbuilder packages.
const (
	ServerPackage = "mongodb"
	Unit          = "mongod.service"
	ExporterUnit  = "mongodb_exporter.service"
	osUser        = "mongodb" // owner of the data directory and the keyFile
	defaultKey    = "/etc/mongodb/keyfile"
	defaultRS     = "rs0"
)

// Accounts the agent creates (DESIGN 7.1). The escrow names are mongodb.<user>.
const (
	userAdmin    = "dba_admin"    // root: the agent
	userBackup   = "dba_backup"   // backup, restore, oplog replay: mongodump, mongorestore
	userExporter = "dba_exporter" // clusterMonitor, read@local: mongodb_exporter
	// roleOplogReplay is anyAction on anyResource: mongorestore --oplogReplay needs it.
	roleOplogReplay = "dba_oplog_replay"
	keyfileSecret   = "mongodb.keyfile"
)

// SecretName is the escrow name of a MongoDB account's password (DESIGN 3.5.6).
func SecretName(user string) string { return "mongodb." + user }

// Paths are the files of the MongoDB server and of the agent's view of it.
type Paths struct {
	Conf        string // mongod.conf
	Secrets     string // the agent's [admin] and [backup] accounts (root 0600, DESIGN 3.5.2)
	ExporterEnv string // mongodb_exporter's MONGODB_URI (0640 root:mongodb_exporter)
	ToolsBin    string // mongodump, mongorestore
}

// DefaultPaths are the rpmbuilder package paths.
var DefaultPaths = Paths{
	Conf:        "/etc/mongodb/mongod.conf",
	Secrets:     "/etc/dba-agent/secrets/mongodb.conf",
	ExporterEnv: "/etc/mongodb-exporter/mongodb-exporter.env",
	ToolsBin:    "/opt/mongodb-tools/bin",
}

// Escrow stores secrets on the controller (implemented by *client.Client).
type Escrow interface {
	PutSecret(ctx context.Context, name, value string) (int, error)
	GetSecret(ctx context.Context, name string, version int) (api.SecretValue, error)
}

// Engine holds what the MongoDB job handlers share.
type Engine struct {
	Pkg    pkgmgr.Provider
	Sys    pkgjobs.System
	Escrow Escrow
	Compat pkgjobs.CompatSource
	Paths  Paths
	// TmpDir holds short-lived 0600 config files for the database tools.
	TmpDir string
	// Member is the replica set member's host name; default the OS hostname. It must resolve
	// to an address mongod listens on.
	Member string
	// ProbeExporter checks mongodb_exporter's /metrics; nil uses HTTP and wants mongodb_up 1.
	ProbeExporter func(ctx context.Context) error
	// StartWait bounds the wait for mongod to answer after a start (default 10m).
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

func (e *Engine) member() (string, error) {
	if e.Member != "" {
		return e.Member, nil
	}
	return os.Hostname()
}

func (e *Engine) conf() (serverConf, error) {
	b, err := os.ReadFile(e.Paths.Conf)
	if err != nil {
		return serverConf{}, err
	}
	return parseConf(b)
}

// Managed reports whether the agent manages a MongoDB server on this host.
func (e *Engine) Managed() bool {
	_, err := os.Stat(e.Paths.Secrets)
	return err == nil
}

// Detect reports the MongoDB server on the host for the inventory, or nil.
func (e *Engine) Detect(ctx context.Context) *api.Instance {
	if e.Pkg == nil {
		return nil
	}
	n, err := e.Pkg.Installed(ctx, ServerPackage)
	if err != nil || n == nil {
		return nil
	}
	in := &api.Instance{Engine: api.EngineMongoDB, Version: n.EVR(), Managed: e.Managed()}
	if c, err := e.conf(); err == nil {
		in.Port, in.Datadir, in.Binlog = c.Port, c.DBPath, c.ReplSet != ""
	}
	if e.Sys != nil {
		in.Active, _ = e.Sys.UnitStatus(ctx, Unit)
	}
	if in.Active && in.Managed && in.Binlog {
		in.Replication = e.Replication(ctx)
	}
	return in
}

// password returns a random 32-character password of letters and digits: safe in URIs, YAML
// and env files without quoting (DESIGN 3.5.1).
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

// account is a user and password of the agent's secrets file.
type account struct{ User, Password string }

// secrets is /etc/dba-agent/secrets/mongodb.conf: [admin] and [backup] sections.
type secrets struct{ Admin, Backup account }

func (s secrets) render() string {
	return fmt.Sprintf("[admin]\nuser=%s\npassword=%s\n\n[backup]\nuser=%s\npassword=%s\n",
		s.Admin.User, s.Admin.Password, s.Backup.User, s.Backup.Password)
}

func loadSecrets(path string) (secrets, error) {
	f, err := os.Open(path)
	if err != nil {
		return secrets{}, err
	}
	defer f.Close()
	var s secrets
	var cur *account
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		switch {
		case l == "" || strings.HasPrefix(l, "#"):
		case l == "[admin]":
			cur = &s.Admin
		case l == "[backup]":
			cur = &s.Backup
		case strings.HasPrefix(l, "["):
			cur = nil
		case cur != nil:
			k, v, _ := strings.Cut(l, "=")
			switch strings.TrimSpace(k) {
			case "user":
				cur.User = strings.TrimSpace(v)
			case "password":
				cur.Password = strings.TrimSpace(v)
			}
		}
	}
	if err := sc.Err(); err != nil {
		return s, err
	}
	if s.Admin.User == "" || s.Admin.Password == "" || s.Backup.User == "" || s.Backup.Password == "" {
		return s, fmt.Errorf("%s: want user and password in [admin] and [backup]", path)
	}
	return s, nil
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

// connect opens a direct connection to the local mongod; user "" connects without
// credentials (the localhost exception before the first user exists).
func connect(port int, user, pass string) (*mongo.Client, error) {
	o := options.Client().ApplyURI(fmt.Sprintf("mongodb://127.0.0.1:%d/?directConnection=true", port)).
		SetServerSelectionTimeout(10 * time.Second).SetConnectTimeout(5 * time.Second)
	if user != "" {
		o.SetAuth(options.Credential{Username: user, Password: pass, AuthSource: "admin"})
	}
	return mongo.Connect(o)
}

// AdminClient connects as dba_admin (diagnostic captures).
func (e *Engine) AdminClient() (*mongo.Client, error) {
	cl, _, err := e.admin()
	return cl, err
}

// admin connects as dba_admin.
func (e *Engine) admin() (*mongo.Client, serverConf, error) {
	c, err := e.conf()
	if err != nil {
		return nil, c, err
	}
	s, err := loadSecrets(e.Paths.Secrets)
	if err != nil {
		return nil, c, err
	}
	cl, err := connect(c.Port, s.Admin.User, s.Admin.Password)
	return cl, c, err
}

func run(ctx context.Context, cl *mongo.Client, db string, cmd bson.D, out any) error {
	r := cl.Database(db).RunCommand(ctx, cmd)
	if out == nil {
		return r.Err()
	}
	return r.Decode(out)
}

type hello struct {
	IsWritablePrimary bool   `bson:"isWritablePrimary"`
	Secondary         bool   `bson:"secondary"`
	SetName           string `bson:"setName"`
}

// isPrimary reads whether the member is the writable primary; a member that is neither the
// primary nor a secondary (recovering, starting) is an error: it is not stopped for a change.
func isPrimary(ctx context.Context, cl *mongo.Client) (bool, error) {
	var h hello
	if err := run(ctx, cl, "admin", bsonCmd("hello"), &h); err != nil {
		return false, err
	}
	if !h.IsWritablePrimary && !h.Secondary {
		return false, fmt.Errorf("the member of %q is neither PRIMARY nor SECONDARY", h.SetName)
	}
	return h.IsWritablePrimary, nil
}

// waitRole waits until the member is the writable primary again (primary) or a secondary.
// A secondary of a replica set stays one after a restart; waiting for primary there would
// wait for an election it does not win (docs/ha.md 7.6).
func waitRole(ctx context.Context, cl *mongo.Client, primary bool, within time.Duration) error {
	if primary {
		return waitPrimary(ctx, cl, within)
	}
	deadline := time.Now().Add(within)
	for {
		var h hello
		err := run(ctx, cl, "admin", bsonCmd("hello"), &h)
		if err == nil && (h.Secondary || h.IsWritablePrimary) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the member did not become SECONDARY within %s (err %v)", within, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// role reads isPrimary with the admin account.
func (e *Engine) role(ctx context.Context) (bool, error) {
	cl, _, err := e.admin()
	if err != nil {
		return false, err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	return isPrimary(cctx, cl)
}

// waitAlive waits until mongod answers hello (no credentials needed) or the unit fails.
func (e *Engine) waitAlive(ctx context.Context, c serverConf) error {
	wait := e.StartWait
	if wait <= 0 {
		wait = 10 * time.Minute
	}
	start := time.Now()
	cl, err := connect(c.Port, "", "")
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	for {
		pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := run(pctx, cl, "admin", bson.D{{Key: "hello", Value: 1}}, nil)
		cancel()
		if err == nil {
			return nil
		}
		if e.Sys != nil && time.Since(start) > 15*time.Second {
			if active, _ := e.Sys.UnitStatus(ctx, Unit); !active {
				return fmt.Errorf("%s is not running:\n%s", Unit, tailFile(c.LogPath, 15))
			}
		}
		if time.Since(start) > wait {
			return fmt.Errorf("mongod did not answer within %s: %v\n%s", wait, err, tailFile(c.LogPath, 15))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// waitPrimary waits until the member is a writable primary.
func waitPrimary(ctx context.Context, cl *mongo.Client, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		var h hello
		err := run(ctx, cl, "admin", bson.D{{Key: "hello", Value: 1}}, &h)
		if err == nil && h.IsWritablePrimary {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the member did not become primary within %s (err %v)", within, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// initiate creates the single-member replica set (localhost exception) and waits for primary.
func initiate(ctx context.Context, cl *mongo.Client, rs, member string) error {
	cfg := bson.D{{Key: "_id", Value: rs}, {Key: "members", Value: bson.A{bson.D{{Key: "_id", Value: 0}, {Key: "host", Value: member}}}}}
	if err := run(ctx, cl, "admin", bson.D{{Key: "replSetInitiate", Value: cfg}}, nil); err != nil {
		return fmt.Errorf("replSetInitiate %s with member %s: %w", rs, member, err)
	}
	return waitPrimary(ctx, cl, 2*time.Minute)
}

func roles(rs ...string) bson.A {
	a := bson.A{}
	for _, r := range rs {
		db := "admin"
		if name, d, ok := strings.Cut(r, "@"); ok {
			r, db = name, d
		}
		a = append(a, bson.D{{Key: "role", Value: r}, {Key: "db", Value: db}})
	}
	return a
}

// agentUsers are the accounts the agent manages and their roles.
var agentUsers = []struct {
	name  string
	roles []string
}{
	{userAdmin, []string{"root"}},
	{userBackup, []string{"backup", "restore", roleOplogReplay}},
	{userExporter, []string{"clusterMonitor", "read@local"}},
}

// createAccounts creates the agent's accounts on a new replica set: dba_admin through the
// localhost exception (noauth must be a connection without credentials), the others as
// dba_admin. pw maps user → password.
func createAccounts(ctx context.Context, port int, noauth *mongo.Client, pw map[string]string) error {
	if err := run(ctx, noauth, "admin", bson.D{{Key: "createUser", Value: userAdmin}, {Key: "pwd", Value: pw[userAdmin]},
		{Key: "roles", Value: roles("root")}}, nil); err != nil {
		return fmt.Errorf("createUser %s: %w", userAdmin, err)
	}
	cl, err := connect(port, userAdmin, pw[userAdmin])
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	return ensureAccounts(ctx, cl, pw)
}

// ensureAccounts creates the oplog replay role and the agent's accounts other than the one
// connected, or resets their passwords and roles (after a restore brought another server's).
func ensureAccounts(ctx context.Context, cl *mongo.Client, pw map[string]string) error {
	var ri struct {
		Roles []bson.M `bson:"roles"`
	}
	if err := run(ctx, cl, "admin", bson.D{{Key: "rolesInfo", Value: roleOplogReplay}}, &ri); err != nil {
		return err
	}
	if len(ri.Roles) == 0 {
		priv := bson.A{bson.D{{Key: "resource", Value: bson.D{{Key: "anyResource", Value: true}}}, {Key: "actions", Value: bson.A{"anyAction"}}}}
		if err := run(ctx, cl, "admin", bson.D{{Key: "createRole", Value: roleOplogReplay}, {Key: "privileges", Value: priv},
			{Key: "roles", Value: bson.A{}}}, nil); err != nil {
			return fmt.Errorf("createRole %s: %w", roleOplogReplay, err)
		}
	}
	for _, u := range agentUsers {
		var ui struct {
			Users []bson.M `bson:"users"`
		}
		if err := run(ctx, cl, "admin", bson.D{{Key: "usersInfo", Value: u.name}}, &ui); err != nil {
			return err
		}
		verb := "createUser"
		if len(ui.Users) > 0 {
			verb = "updateUser"
		}
		if err := run(ctx, cl, "admin", bson.D{{Key: verb, Value: u.name}, {Key: "pwd", Value: pw[u.name]},
			{Key: "roles", Value: roles(u.roles...)}}, nil); err != nil {
			return fmt.Errorf("%s %s: %w", verb, u.name, err)
		}
	}
	return nil
}

// replicaSetID is the id the replica set got when it was initiated: it changes when the data
// directory is initialized again, so it names a continuous oplog.
func replicaSetID(ctx context.Context, cl *mongo.Client) (string, error) {
	var r struct {
		Config struct {
			Settings struct {
				ReplicaSetID bson.ObjectID `bson:"replicaSetId"`
			} `bson:"settings"`
		} `bson:"config"`
	}
	if err := run(ctx, cl, "admin", bson.D{{Key: "replSetGetConfig", Value: 1}}, &r); err != nil {
		return "", err
	}
	if r.Config.Settings.ReplicaSetID.IsZero() {
		return "", errors.New("the replica set config has no replicaSetId")
	}
	return r.Config.Settings.ReplicaSetID.Hex(), nil
}

func serverVersion(ctx context.Context, cl *mongo.Client) (string, error) {
	var bi struct {
		Version string `bson:"version"`
	}
	err := run(ctx, cl, "admin", bson.D{{Key: "buildInfo", Value: 1}}, &bi)
	return bi.Version, err
}

// toolConfig writes a 0600 YAML config with the password for mongodump and mongorestore
// (--config): never in argv (DESIGN 3.5.1). The caller removes it.
func (e *Engine) toolConfig(pass string) (string, error) {
	f, err := os.CreateTemp(e.TmpDir, "mongotool-*.yaml")
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintf(f, "password: %q\n", pass)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

// toolArgs connects a database tool to the local mongod as user.
func toolArgs(port int, user, config string) []string {
	return []string{"--host=127.0.0.1", "--port=" + strconv.Itoa(port), "--username=" + user,
		"--authenticationDatabase=admin", "--config=" + config}
}

// tailFile returns the last n lines of a file.
func tailFile(path string, n int) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "(" + err.Error() + ")"
	}
	return lastLines(string(b), n)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func redact(s string, secrets ...string) string {
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "***")
		}
	}
	return s
}

// latest returns the newest build of name in repo.
func (e *Engine) latest(ctx context.Context, repo, name string) (pkgmgr.NEVRA, error) {
	return e.pick(ctx, repo, name, "")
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
// the installed tool is new enough). MongoDB has no built-in rule: an admin adds it after
// checking the tools' compatibility (dbactl compat set mongodb 8.3 ...).
//
// The backup tool is optional: installing the engine does not install it (the server edit
// page installs it on its own). When it is not on the host there is nothing to check.
func (e *Engine) toolFor(ctx context.Context, server pkgmgr.NEVRA) (api.CompatRule, *pkgmgr.NEVRA, error) {
	if bt, ok := catalog.BackupTool(api.EngineMongoDB); ok {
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

var mongodbUpRE = regexp.MustCompile(`(?m)^mongodb_up(\{[^}]*\})? 1$`)

// exporterProbe wants mongodb_exporter to answer and to reach MongoDB.
func exporterProbe(ctx context.Context) error {
	x, _ := catalog.ExporterByName("mongodb_exporter")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+strconv.Itoa(x.Port)+"/metrics", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if !mongodbUpRE.Match(b) {
		return errors.New("mongodb_exporter answers but mongodb_up is not 1 (exporter account?)")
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
		case <-time.After(2 * time.Second):
		}
	}
}

// sameSeries reports whether two versions share major.minor (8.3.16 and 8.3.17 do).
func sameSeries(a, b string) bool {
	pa, pb := strings.SplitN(a, ".", 3), strings.SplitN(b, ".", 3)
	return len(pa) >= 2 && len(pb) >= 2 && pa[0] == pb[0] && pa[1] == pb[1]
}

// RepoFor returns the rpmbuilder repository of a server version's major: 8.3.17 → mongodb83.
func RepoFor(version string) string {
	p := strings.SplitN(version, ".", 3)
	if len(p) < 2 {
		return ""
	}
	return "mongodb" + p[0] + p[1]
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// readFrom returns a file's content from offset on.
func readFrom(path string, offset int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return ""
	}
	b, _ := io.ReadAll(f)
	return string(b)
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

func bsonCmd(name string) bson.D { return bson.D{{Key: name, Value: 1}} }

// needBackupTool fails when the engine's backup tool is not installed: installing the engine
// does not install it, the server edit page does (tool_install).
func (e *Engine) needBackupTool(ctx context.Context) error {
	bt, ok := catalog.BackupTool(api.EngineMongoDB)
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

// Ping connects, when the agent manages the engine, as dba_admin (a service start waits for it, docs/server-edit.md 4.4).
func (e *Engine) Ping(ctx context.Context) error {
	if !e.Managed() {
		return nil // no agent account to connect with
	}
	cl, _, err := e.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	return run(ctx, cl, "admin", bsonCmd("ping"), nil)
}

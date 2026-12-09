package mongodb

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
)

// Install installs a MongoDB server from an rpmbuilder repository as a single-member replica
// set, creates the agent's accounts with escrowed passwords, escrows the keyFile, and installs
// mongosh, the backup tools and mongodb_exporter (DESIGN 7.6).
type Install struct{ *Engine }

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
	switch {
	case p.Repo == "":
		return pl, errors.New("params.repo is required (e.g. mongodb83)")
	case catalog.Family(p.Repo) != "mongodb":
		return pl, fmt.Errorf("repository %s does not ship mongodb", p.Repo)
	case p.NoBinlog:
		return pl, errors.New("no_binlog is for MySQL: a MongoDB replica set always has its oplog")
	case h.Managed():
		return pl, fmt.Errorf("MongoDB is already installed and managed (%s exists); use update", h.Paths.Secrets)
	}
	for k := range p.Settings {
		if !confKeyRE.MatchString(k) {
			return pl, fmt.Errorf("settings %q: want a dotted mongod.conf key such as net.bindIp", k)
		}
	}
	if v, ok := p.Settings["replication.replSetName"]; ok && v != defaultRS {
		return pl, fmt.Errorf("settings replication.replSetName: the agent installs replica set %s", defaultRS)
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
			return pl, fmt.Errorf("mongodb %s is already installed (not by the agent); install %s refused", inst.EVR(), pl.target.EVR())
		}
		pl.resume = true
	}
	if pl.rule, pl.tool, err = h.toolFor(ctx, pl.target); err != nil {
		return pl, err
	}
	dbPath := "/data/mongodb/data"
	if c, err := h.conf(); err == nil {
		dbPath = c.DBPath
	}
	if v := p.Settings["storage.dbPath"]; v != "" {
		dbPath = v
	}
	if ents, err := os.ReadDir(dbPath); err == nil && len(ents) > 0 {
		return pl, fmt.Errorf("data directory %s is not empty: an existing server must be adopted, not installed", dbPath)
	}
	port := "27017"
	if v := p.Settings["net.port"]; v != "" {
		port = v
	}
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
		c.Close()
		return pl, fmt.Errorf("port %s is in use", port)
	}
	if _, err := h.member(); err != nil {
		return pl, err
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
	res := api.InstallResult{Engine: api.EngineMongoDB, Version: pl.target.EVR(), Binlog: true}

	if !pl.resume {
		prog("installing "+pl.target.String(), 0.05)
		if err := h.Pkg.Install(ctx, pl.p.Repo, pl.target); err != nil {
			return nil, err
		}
	}
	if sh, _ := h.Pkg.Installed(ctx, ShellPackage); sh == nil {
		s, err := h.latest(ctx, ShellRepo, ShellPackage)
		if err != nil {
			return nil, err
		}
		prog("installing "+s.String(), 0.1)
		if err := h.Pkg.Install(ctx, ShellRepo, s); err != nil {
			return nil, err
		}
	}

	// mongod.conf before the first start: replica set, keyFile, authorization (DESIGN 7.6)
	prog("configuring "+h.Paths.Conf, 0.15)
	b, err := os.ReadFile(h.Paths.Conf)
	if err != nil {
		return nil, err
	}
	c, err := parseConf(b)
	if err != nil {
		return nil, err
	}
	set := map[string]string{}
	for k, v := range pl.p.Settings {
		set[k] = v
	}
	if c.ReplSet == "" {
		set["replication.replSetName"] = defaultRS
	} else if c.ReplSet != defaultRS {
		return nil, fmt.Errorf("%s has replSetName %s; the agent installs %s", h.Paths.Conf, c.ReplSet, defaultRS)
	}
	if c.KeyFile == "" {
		set["security.keyFile"] = defaultKey
	}
	if !strings.Contains(string(b), "authorization: enabled") {
		set["security.authorization"] = "enabled"
	}
	member, err := h.member()
	if err != nil {
		return nil, err
	}
	if err := bindFor(c, set, member); err != nil {
		return nil, err
	}
	cnf, err := EditConf(string(b), set, "dba-agent install "+j.ID)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(h.Paths.Conf, []byte(cnf), 0o644); err != nil {
		return nil, err
	}
	if c, err = parseConf([]byte(cnf)); err != nil {
		return nil, err
	}
	res.Member = member + ":" + strconv.Itoa(c.Port)

	// secrets: escrow first, then the database (DESIGN 3.5.1). The package made a keyFile on
	// its first install; it is escrowed as it is (members of one replica set share it).
	prog("escrowing the keyFile and account passwords", 0.25)
	key, err := ensureKeyfile(c.KeyFile)
	if err != nil {
		return nil, err
	}
	v, err := h.Escrow.PutSecret(ctx, keyfileSecret, key)
	if err != nil {
		return nil, fmt.Errorf("escrow %s (nothing was changed in MongoDB): %w", keyfileSecret, err)
	}
	res.Secrets = append(res.Secrets, fmt.Sprintf("%s@%d", keyfileSecret, v))
	pw := map[string]string{}
	for _, u := range agentUsers {
		if pw[u.name], err = password(); err != nil {
			return nil, err
		}
		v, err := h.Escrow.PutSecret(ctx, SecretName(u.name), pw[u.name])
		if err != nil {
			return nil, fmt.Errorf("escrow %s (nothing was changed in MongoDB): %w", SecretName(u.name), err)
		}
		res.Secrets = append(res.Secrets, fmt.Sprintf("%s@%d", SecretName(u.name), v))
	}

	prog("starting mongod", 0.35)
	if err := h.Sys.EnableNow(ctx, Unit); err != nil {
		return nil, err
	}
	if err := h.waitAlive(ctx, c); err != nil {
		return nil, err
	}
	prog(fmt.Sprintf("initiating replica set %s with member %s", c.ReplSet, res.Member), 0.45)
	if err := h.setup(ctx, c, res.Member, pw); err != nil {
		return nil, errors.New(redact(err.Error(), pw[userAdmin], pw[userBackup], pw[userExporter]))
	}
	sec := secrets{Admin: account{userAdmin, pw[userAdmin]}, Backup: account{userBackup, pw[userBackup]}}
	if err := writePrivate(h.Paths.Secrets, sec.render()); err != nil {
		return nil, err
	}

	if pl.tool != nil {
		prog("installing "+pl.tool.String()+" (backup tool, D15)", 0.65)
		if err := h.Pkg.Install(ctx, pl.rule.ToolRepo, *pl.tool); err != nil {
			return nil, err
		}
	}
	if t, _ := h.Pkg.Installed(ctx, pl.rule.ToolPackage); t != nil {
		res.Tool = t.EVR()
	}

	exp, _ := catalog.ExporterByName("mongodb_exporter")
	xt, err := h.latest(ctx, exp.Repo, exp.Package)
	if err != nil {
		return nil, err
	}
	prog("installing "+xt.String(), 0.8)
	if err := h.Pkg.Install(ctx, exp.Repo, xt); err != nil {
		return nil, err
	}
	if err := setExporterURI(h.Paths.ExporterEnv, pw[userExporter], c.Port); err != nil {
		return nil, err
	}
	if err := h.Sys.EnableNow(ctx, ExporterUnit); err != nil {
		return nil, err
	}
	if err := h.Sys.Control(ctx, "restart", ExporterUnit); err != nil { // re-read the env file
		return nil, err
	}
	res.Exporter = xt.EVR()
	return json.Marshal(res)
}

// setup initiates the replica set unless it is already (a resumed install) and creates the
// agent's accounts through the localhost exception.
func (e *Engine) setup(ctx context.Context, c serverConf, member string, pw map[string]string) error {
	cl, err := connect(c.Port, "", "")
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	var h hello
	if err := run(ctx, cl, "admin", bson.D{{Key: "hello", Value: 1}}, &h); err != nil {
		return err
	}
	if h.SetName == "" {
		if err := initiate(ctx, cl, c.ReplSet, member); err != nil {
			return err
		}
	} else if err := waitPrimary(ctx, cl, 2*time.Minute); err != nil {
		return err
	}
	return createAccounts(ctx, c.Port, cl, pw)
}

// bindFor makes sure mongod listens on an address the member's host name resolves to: the
// replica set refuses a member that is not this server. Without net.bindIp in the settings,
// the address is added to the package's 127.0.0.1.
func bindFor(c serverConf, set map[string]string, member string) error {
	if c.BindIPAll || set["net.bindIpAll"] == "true" {
		return nil
	}
	addrs, err := net.LookupHost(member)
	if err != nil || len(addrs) == 0 {
		return fmt.Errorf("replica set member %s does not resolve: %v", member, err)
	}
	bind := c.BindIP
	given := set["net.bindIp"] != ""
	if given {
		bind = set["net.bindIp"]
	}
	bound := map[string]bool{}
	for _, b := range strings.Split(bind, ",") {
		bound[strings.TrimSpace(b)] = true
	}
	for _, a := range addrs {
		if bound[a] || net.ParseIP(a).IsLoopback() {
			return nil
		}
	}
	if given {
		return fmt.Errorf("settings net.bindIp %s does not include an address of the member %s (%s)", bind, member, strings.Join(addrs, ", "))
	}
	for _, a := range addrs {
		if ip := net.ParseIP(a); ip != nil && ip.To4() != nil {
			set["net.bindIp"] = bind + "," + a
			return nil
		}
	}
	set["net.bindIp"] = bind + "," + addrs[0]
	return nil
}

// ensureKeyfile returns the keyFile's content, creating it (756 random bytes as base64,
// mongodb 0400, like the package) if it is missing.
func ensureKeyfile(path string) (string, error) {
	if path == "" {
		path = defaultKey
	}
	if b, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(b)), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	raw := make([]byte, 756)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	key := base64.StdEncoding.EncodeToString(raw)
	if err := writeOwned(path, key, 0o400); err != nil {
		return "", err
	}
	return key, nil
}

// writeOwned writes a file owned by the mongodb user.
func writeOwned(path, content string, mode os.FileMode) error {
	u, err := user.Lookup(osUser)
	if err != nil {
		return err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	if err := os.Chown(tmp, uid, gid); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// setExporterURI sets MONGODB_URI in the exporter's env file, keeping the package's owner and
// mode (0640 root:mongodb_exporter) and its other lines.
func setExporterURI(path, pass string, port int) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	line := fmt.Sprintf(`MONGODB_URI="mongodb://%s:%s@127.0.0.1:%d/admin?directConnection=true"`, userExporter, pass, port)
	var out []string
	done := false
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "MONGODB_URI=") {
			if done {
				continue
			}
			l, done = line, true
		}
		out = append(out, l)
	}
	if !done {
		out = append(out, line)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(strings.Join(out, "\n") + "\n"); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func (h Install) Postcheck(ctx context.Context, _ api.Job, prog jobrunner.Progress) error {
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	var hl hello
	if err := run(ctx, cl, "admin", bson.D{{Key: "hello", Value: 1}}, &hl); err != nil {
		return fmt.Errorf("connecting as %s: %w", userAdmin, err)
	}
	if !hl.IsWritablePrimary || hl.SetName != defaultRS {
		return fmt.Errorf("the member is not the primary of %s (set %q)", defaultRS, hl.SetName)
	}
	version, err := serverVersion(ctx, cl)
	if err != nil {
		return err
	}
	prog("MongoDB "+version+" is the primary of "+hl.SetName+", answers as "+userAdmin, 0.9)
	if err := h.probeExporter(ctx, time.Minute); err != nil {
		return fmt.Errorf("mongodb_exporter: %w", err)
	}
	prog("mongodb_exporter reports mongodb_up 1", 1)
	return nil
}

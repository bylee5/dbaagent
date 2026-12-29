package mysql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Restore loads a full backup with MySQL Shell's util.loadDump and, for PITR, replays the
// source server's shipped binary logs with mysqlbinlog (DESIGN 7.5).
//
// new-host and in-place re-initialize the server: the old data directory and binlog directory
// are renamed aside (nothing is deleted), mysqld initializes an empty one, the agent's accounts
// are created again with the escrowed passwords, and the dump is loaded without its copies of
// those accounts. partial loads schemas or tables into the running server.
type Restore struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	// Stores opens named storages and local directories (a backup's other copies); nil: the
	// bucket only.
	Stores *bstore.Opener
	// Source reads another env's backups for job jobID through the controller (DESIGN 3.4): the
	// store, the environment mysqlsh needs to sign with the job's key, and a release. nil: only
	// this env's backups can be restored.
	Source    func(ctx context.Context, jobID string) (*s3store.Store, []string, func(), error)
	Env       api.Env
	Host      string
	ShellHome string
	// Ship is the binlog shipper: flushed before the data directory is replaced, paused while
	// the restore runs. nil: no shipping on this host.
	Ship interface {
		Flush(ctx context.Context) error
		Pause() func()
	}
	Now func() time.Time
}

// systemSchemas are not application data.
var systemSchemas = map[string]bool{"mysql": true, "sys": true, "information_schema": true, "performance_schema": true}

var (
	backupIDRE = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{6}$`)
	hostRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
	includeRE  = regexp.MustCompile("^[^.`'\"\\s]+(\\.[^.`'\"\\s]+)?$")
)

type restorePlan struct {
	p        api.RestoreParams
	data     *s3store.Store // the copy restored from
	chain    []api.Manifest // physical: the full backup and its incrementals up to m
	bucket   *s3store.Store // the binlogs (the agent's bucket, or another env's)
	env      []string       // for mysqlsh (another env's source)
	release  func()
	m        api.Manifest
	binlogs  []s3store.Object // to replay, in order (PITR)
	srcFresh time.Time        // the binlogs in the bucket cover the source up to this time
}

func parseRestore(j api.Job, env api.Env, host string) (api.RestoreParams, error) {
	var p api.RestoreParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	if p.SourceHost == "" {
		p.SourceHost = host
	}
	if p.SourceEnv == "" {
		p.SourceEnv = env
	}
	switch {
	case p.Mode != api.RestoreNewHost && p.Mode != api.RestoreInPlace && p.Mode != api.RestorePartial:
		return p, fmt.Errorf("params.mode must be %s, %s or %s", api.RestoreNewHost, api.RestoreInPlace, api.RestorePartial)
	case !backupIDRE.MatchString(p.BackupID):
		return p, fmt.Errorf("params.backup_id %q is not a backup id", p.BackupID)
	case !hostRE.MatchString(p.SourceHost):
		return p, fmt.Errorf("params.source_host %q is not a hostname", p.SourceHost)
	case !p.SourceEnv.Valid():
		return p, fmt.Errorf("params.source_env %q is not an env", p.SourceEnv)
	case p.Threads < 0 || p.Threads > 64:
		return p, errors.New("params.threads must be 1..64")
	case p.Location != "" && p.Location != api.LocationS3 && p.Location != api.LocationLocal:
		return p, fmt.Errorf("params.location must be %s or %s", api.LocationS3, api.LocationLocal)
	}
	if p.Mode == api.RestorePartial {
		if len(p.Include) == 0 {
			return p, errors.New("partial needs params.include (schemas or schema.table)")
		}
		for _, s := range p.Include {
			if !includeRE.MatchString(s) {
				return p, fmt.Errorf("params.include %q: want schema or schema.table", s)
			}
		}
	} else if len(p.Include) > 0 {
		return p, errors.New("params.include is only for partial")
	}
	return p, nil
}

func (h Restore) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// plan reads the manifest and checks everything that can be checked without changing the
// server: it runs again at the start of Run, before anything is replaced.
func (h Restore) plan(ctx context.Context, j api.Job) (restorePlan, error) {
	var pl restorePlan
	var err error
	if pl.p, err = parseRestore(j, h.Env, h.Host); err != nil {
		return pl, err
	}
	if !h.managed() {
		return pl, fmt.Errorf("MySQL is not managed by the agent (%s is missing): install it first (new-host)", h.Paths.Secrets)
	}
	if err := h.open2(ctx, j.ID, &pl); err != nil {
		return pl, err
	}
	ok := false
	defer func() {
		if !ok {
			pl.release()
		}
	}()
	prefix := FullPrefix(pl.p.SourceEnv, pl.p.SourceHost, pl.p.BackupID)
	if err := getJSON(ctx, pl.data, prefix+"manifest.json", &pl.m); err != nil {
		if errors.Is(err, s3store.ErrNotFound) {
			return pl, fmt.Errorf("backup %s of %s has no manifest (unfinished or deleted)", pl.p.BackupID, pl.p.SourceHost)
		}
		return pl, err
	}
	if pl.m.Engine != api.EngineMySQL || pl.m.Prefix != prefix {
		return pl, fmt.Errorf("manifest of %s does not describe a MySQL backup at %s", pl.p.BackupID, prefix)
	}
	if pl.m.MethodOf() == api.MethodPhysical {
		if pl.p.Mode == api.RestorePartial {
			return pl, errors.New("a physical backup restores the whole server: partial restores need a logical backup")
		}
		if err := h.needXtraBackup(ctx); err != nil {
			return pl, err
		}
		if pl.chain, err = physicalChain(ctx, pl.data, pl.m); err != nil {
			return pl, err
		}
	} else if err := h.needBackupTool(ctx); err != nil {
		return pl, err
	}
	if pl.p.Mode == api.RestorePartial && pl.p.Until != nil {
		if err := h.needBackfill(ctx); err != nil {
			return pl, err
		}
	}
	srv, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || srv == nil {
		return pl, fmt.Errorf("mysql package: %v", err)
	}
	if !sameSeries(srv.Version, pl.m.ServerVersion) {
		return pl, fmt.Errorf("the backup is MySQL %s; this host runs %s (restore into the same major)", pl.m.ServerVersion, srv.Version)
	}

	db, err := h.open()
	if err != nil {
		return pl, err
	}
	defer db.Close()
	schemas, err := appSchemas(ctx, db)
	if err != nil {
		return pl, fmt.Errorf("connecting as %s: %w", userAgent, err)
	}
	if pl.p.Mode == api.RestoreNewHost && len(schemas) > 0 {
		return pl, fmt.Errorf("new-host needs a server without application schemas; this one has %s (use in-place)", strings.Join(schemas, ", "))
	}
	if pl.p.Mode != api.RestorePartial {
		opts, err := h.serverOptions()
		if err != nil {
			return pl, err
		}
		// data + indexes + binlog/redo while loading; the old data stays aside (DESIGN 7.5);
		// a physical chain is extracted next to the data directory and moved in
		need := pl.m.DataBytes + pl.m.DataBytes/5
		for _, c := range pl.chain[min(1, len(pl.chain)):] {
			need += c.StoredBytes * 3
		}
		if free, err := freeBytes(filepath.Dir(opts["datadir"])); err == nil && free < need {
			return pl, fmt.Errorf("%s has %s free; loading %s of data needs about %s", filepath.Dir(opts["datadir"]), humanBytes(free), humanBytes(pl.m.DataBytes), humanBytes(need))
		}
	}
	if pl.p.Until != nil {
		if err := h.planBinlogs(ctx, &pl); err != nil {
			return pl, err
		}
	}
	ok = true
	return pl, nil
}

func (h Restore) stores() *bstore.Opener {
	if h.Stores != nil {
		return h.Stores
	}
	return &bstore.Opener{Default: h.Bucket}
}

// open2 opens the copy to restore from and, for PITR, the bucket with the binlogs: a local or
// named-storage copy is restored in its own env only; the binlogs are always in the agent's
// bucket.
func (h Restore) open2(ctx context.Context, jobID string, pl *restorePlan) error {
	var err error
	if pl.p.Location == "" && pl.p.Resolved == nil {
		if pl.bucket, pl.env, pl.release, err = h.source(ctx, jobID, pl.p.SourceEnv); err != nil {
			return err
		}
		pl.data = pl.bucket
		return nil
	}
	if pl.p.SourceEnv != h.Env {
		return fmt.Errorf("a %s backup is restored on a %s host from the default bucket only", pl.p.SourceEnv, h.Env)
	}
	pl.release = func() {}
	if pl.data, err = h.stores().Source(ctx, pl.p, h.Host); err != nil {
		return err
	}
	if pl.p.Until != nil {
		if pl.bucket, err = h.Bucket(ctx); err != nil {
			return fmt.Errorf("PITR reads the binlogs from the agent's bucket: %w", err)
		}
	}
	return nil
}

// source opens the bucket that holds env's backups: this host's own, or another env's through
// the controller. release ends the access.
func (h Restore) source(ctx context.Context, jobID string, env api.Env) (*s3store.Store, []string, func(), error) {
	if env == h.Env {
		b, err := h.Bucket(ctx)
		return b, nil, func() {}, err
	}
	if h.Source == nil {
		return nil, nil, nil, fmt.Errorf("restoring a %s backup on a %s host needs the controller's source access, which this agent does not have", env, h.Env)
	}
	return h.Source(ctx, jobID)
}

// planBinlogs picks the shipped binlog files from the backup's position on and checks that
// they reach the target time.
func (h Restore) planBinlogs(ctx context.Context, pl *restorePlan) error {
	m, until := pl.m, pl.p.Until.UTC()
	switch {
	case !m.Consistent || m.Position.BinlogFile == "" || m.Position.ServerUUID == "":
		return errors.New("the backup has no consistent binlog position: PITR is not possible from it")
	case !until.After(m.StartedAt):
		return fmt.Errorf("until %s is before the backup started (%s)", until.Format(time.RFC3339), m.StartedAt.Format(time.RFC3339))
	case until.After(h.now()):
		return fmt.Errorf("until %s is in the future", until.Format(time.RFC3339))
	}
	objs, err := pl.bucket.List(ctx, BinlogPrefix(m.Env, m.Hostname, m.Position.ServerUUID))
	if err != nil {
		return err
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	var prev int
	for _, o := range objs {
		name := filepath.Base(o.Key)
		if name < m.Position.BinlogFile {
			continue
		}
		seq, ok := binlogSeq(name)
		if !ok {
			continue
		}
		if len(pl.binlogs) == 0 && name != m.Position.BinlogFile {
			return fmt.Errorf("%s (the backup's binlog position) is not in the bucket", m.Position.BinlogFile)
		}
		if len(pl.binlogs) > 0 && seq != prev+1 {
			return fmt.Errorf("binlog files between %s and %s are missing from the bucket", filepath.Base(pl.binlogs[len(pl.binlogs)-1].Key), name)
		}
		prev = seq
		pl.binlogs = append(pl.binlogs, o)
	}
	if len(pl.binlogs) == 0 {
		return fmt.Errorf("no binlog from %s is in the bucket", m.Position.BinlogFile)
	}
	// everything the source wrote before the last upload is in the bucket
	pl.srcFresh = pl.binlogs[len(pl.binlogs)-1].LastModified.UTC()
	if pl.srcFresh.Before(until) {
		return fmt.Errorf("the shipped binlogs of %s reach %s only; choose an earlier time or wait for the next upload (every 5 minutes)",
			m.Hostname, pl.srcFresh.Format(time.RFC3339))
	}
	return nil
}

// binlogSeq returns the sequence number of mysql-bin.000042.
func binlogSeq(name string) (int, bool) {
	i := strings.LastIndexByte(name, '.')
	if i < 0 {
		return 0, false
	}
	n, err := strconv.Atoi(name[i+1:])
	return n, err == nil
}

func appSchemas(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT schema_name FROM information_schema.schemata ORDER BY 1")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		if !systemSchemas[s] {
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

func (h Restore) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if h.Sys == nil {
		return errors.New("no service manager on this host")
	}
	pl, err := h.plan(ctx, j)
	if err != nil {
		return err
	}
	pl.release()
	return nil
}

func (h Restore) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	pl, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	defer pl.release()
	res := api.RestoreResult{Engine: api.EngineMySQL, Mode: pl.p.Mode, BackupID: pl.m.BackupID,
		Source: pl.data.String() + pl.m.Prefix, Until: pl.p.Until, DataBytes: pl.m.DataBytes}
	work := filepath.Join(h.TmpDir, "restore-"+j.ID)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	// binlogs first: nothing is replaced if they cannot be fetched
	var files []string
	for i, o := range pl.binlogs {
		prog(fmt.Sprintf("downloading %s (%d/%d)", filepath.Base(o.Key), i+1, len(pl.binlogs)), 0.02)
		f := filepath.Join(work, filepath.Base(o.Key))
		if err := download(ctx, pl.bucket, o.Key, f); err != nil {
			return nil, err
		}
		files = append(files, f)
	}

	if h.Ship != nil {
		if pl.p.Mode != api.RestorePartial {
			// the old server's last events go to the bucket before its binlogs are moved aside
			if err := h.Ship.Flush(ctx); err != nil {
				return nil, fmt.Errorf("shipping the current binlogs before replacing the data: %w", err)
			}
		}
		resume := h.Ship.Pause()
		defer resume()
	}

	opts, err := h.serverOptions()
	if err != nil {
		return nil, err
	}
	if len(pl.chain) > 0 {
		res.OldDirs, err = h.restorePhysical(ctx, pl, opts, j.ID, prog)
		if len(res.OldDirs) > 0 {
			res.OldDatadir = res.OldDirs[0]
		}
		if err != nil {
			return nil, err
		}
	} else {
		if pl.p.Mode != api.RestorePartial {
			prog("re-initializing the data directory", 0.05)
			if res.OldDirs, err = h.reinitialize(ctx, opts, h.now()); err != nil {
				return nil, err
			}
			if len(res.OldDirs) > 0 {
				res.OldDatadir = res.OldDirs[0]
			}
		}
		if err := h.load(ctx, pl, work, prog); err != nil {
			return nil, err
		}
	}

	if len(files) > 0 && pl.p.Mode == api.RestorePartial {
		prog(fmt.Sprintf("replaying the changes of %s from %d binlog file(s) from %s:%d until %s", strings.Join(pl.p.Include, ", "),
			len(files), pl.m.Position.BinlogFile, pl.m.Position.BinlogPos, pl.p.Until.UTC().Format(time.RFC3339)), 0.85)
		if res.Backfill, err = h.backfill(ctx, work, files, pl); err != nil {
			return nil, err
		}
		res.Binlogs = len(files)
	} else if len(files) > 0 {
		prog(fmt.Sprintf("replaying %d binlog file(s) from %s:%d until %s", len(files), pl.m.Position.BinlogFile,
			pl.m.Position.BinlogPos, pl.p.Until.UTC().Format(time.RFC3339)), 0.85)
		if err := h.replay(ctx, files, pl.m.Position.BinlogPos, pl.p.Until.UTC()); err != nil {
			return nil, err
		}
		res.Binlogs = len(files)
	}

	db, err := h.open()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if err := db.QueryRowContext(ctx, "SELECT @@gtid_executed").Scan(&res.GTIDExecuted); err != nil {
		return nil, err
	}
	res.GTIDExecuted = strings.ReplaceAll(res.GTIDExecuted, "\n", "")
	schemas, err := appSchemas(ctx, db)
	if err != nil {
		return nil, err
	}
	res.Schemas = len(schemas)
	return json.Marshal(res)
}

// Postcheck: the server answers as dba_agent, the backup's transactions are in gtid_executed
// (full restores) and mysqld_exporter sees the server again.
func (h Restore) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	var p api.RestoreParams
	_ = json.Unmarshal(j.Params, &p)
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	var version string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil {
		return fmt.Errorf("connecting as %s: %w", userAgent, err)
	}
	if p.Mode != api.RestorePartial {
		if p.SourceEnv == "" {
			p.SourceEnv = h.Env
		}
		if p.SourceHost == "" {
			p.SourceHost = h.Host
		}
		pl := restorePlan{p: p}
		pl.p.Until = nil
		if err := h.open2(ctx, j.ID, &pl); err != nil {
			return err
		}
		defer pl.release()
		var m api.Manifest
		if err := getJSON(ctx, pl.data, FullPrefix(p.SourceEnv, p.SourceHost, p.BackupID)+"manifest.json", &m); err != nil {
			return err
		}
		if m.Position.GTIDExecuted != "" {
			var ok int
			if err := db.QueryRowContext(ctx, "SELECT GTID_SUBSET(?, @@gtid_executed)", m.Position.GTIDExecuted).Scan(&ok); err != nil {
				return err
			}
			if ok != 1 {
				return errors.New("gtid_executed does not contain the backup's GTID set")
			}
		}
	}
	prog("MySQL "+version+" answers as "+userAgent, 0.9)
	if err := h.probeExporter(ctx, time.Minute); err != nil {
		return fmt.Errorf("mysqld_exporter: %w", err)
	}
	return nil
}

func download(ctx context.Context, b *s3store.Store, key, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if err := b.Download(ctx, key, f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// reinitialize stops mysqld, renames the data and binlog directories aside, lets the unit
// initialize an empty data directory and creates the agent's accounts again with the escrowed
// passwords (the local account files stay valid). It returns the directories it moved aside.
func (h Restore) reinitialize(ctx context.Context, opts map[string]string, now time.Time) ([]string, error) {
	pw := map[string]string{}
	for _, u := range []string{userRoot, userAgent, userExporter} {
		v, err := h.Escrow.GetSecret(ctx, SecretName(u), 0)
		if err != nil {
			return nil, fmt.Errorf("escrow %s (nothing was changed): %w", SecretName(u), err)
		}
		pw[u] = v.Value
	}
	if c, err := loadClient(h.Paths.Secrets); err != nil || c.Password != pw[userAgent] {
		return nil, fmt.Errorf("%s does not hold the escrowed %s password (dbactl secret get %s %s): nothing was changed", h.Paths.Secrets, SecretName(userAgent), h.Host, SecretName(userAgent))
	}
	mysqlUser, err := user.Lookup("mysql")
	if err != nil {
		return nil, err
	}
	uid, _ := strconv.Atoi(mysqlUser.Uid)
	gid, _ := strconv.Atoi(mysqlUser.Gid)

	datadir, socket, errLog := opts["datadir"], opts["socket"], opts["log_error"]
	dirs := []string{datadir}
	if binlogOn(opts) {
		if b := opts["log_bin"]; filepath.IsAbs(b) && !strings.HasPrefix(b, datadir+"/") {
			dirs = append(dirs, filepath.Dir(b))
		}
	}
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return nil, err
	}
	suffix := ".before-restore-" + now.UTC().Format("20060102T150405Z")
	var moved []string
	for _, d := range dirs {
		switch err := os.Rename(d, d+suffix); {
		case err == nil:
			moved = append(moved, d+suffix)
		case !os.IsNotExist(err):
			return nil, err
		}
		if err := os.Mkdir(d, 0o750); err != nil {
			return nil, err
		}
		if err := os.Chown(d, uid, gid); err != nil {
			return nil, err
		}
	}
	offset := fileSize(errLog)
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return nil, fmt.Errorf("%w (the old data is in %s)", err, datadir+suffix)
	}
	if err := h.waitAlive(ctx, socket, errLog); err != nil {
		return nil, fmt.Errorf("%w (the old data is in %s)", err, datadir+suffix)
	}
	temp, err := TemporaryPassword(readFrom(errLog, offset))
	if err != nil {
		return nil, err
	}
	if _, err := h.cli(ctx, "root", temp, socket, []string{"--connect-expired-password", "--batch"}, accountSQL(pw)); err != nil {
		return nil, errors.New(redact(err.Error(), pw[userRoot], pw[userAgent], pw[userExporter]))
	}
	return moved, nil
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

// load runs util.loadDump from the backup prefix.
func (h Restore) load(ctx context.Context, pl restorePlan, work string, prog jobrunner.Progress) error {
	db, err := h.open()
	if err != nil {
		return err
	}
	defer db.Close()
	full := pl.p.Mode != api.RestorePartial
	if full {
		// gtid_executed must be empty for updateGtidSet replace; the fresh server's own
		// transactions (the accounts) are not worth keeping
		if _, err := db.ExecContext(ctx, resetBinlogSQL(pl.m.ServerVersion)); err != nil {
			return err
		}
	}
	var infile int
	if err := db.QueryRowContext(ctx, "SELECT @@GLOBAL.local_infile").Scan(&infile); err != nil {
		return err
	}
	if infile == 0 {
		if _, err := db.ExecContext(ctx, "SET GLOBAL local_infile = ON"); err != nil {
			return err
		}
		defer db.ExecContext(context.WithoutCancel(ctx), "SET GLOBAL local_infile = OFF")
	}

	threads := pl.p.Threads
	if threads == 0 {
		threads = 4
	}
	path, o := dumpTarget(pl.data, pl.m.Prefix+"data")
	for k, v := range map[string]any{"threads": threads, "progressFile": filepath.Join(work, "load-progress.json"),
		"deferTableIndexes": "all", "showProgress": false, "checksum": dumpChecksum(ctx, pl.data, pl.m.Prefix+"data")} {
		o[k] = v
	}
	if full {
		o["loadUsers"] = true
		o["excludeUsers"] = []string{"root@localhost", userAgent + "@localhost", userExporter + "@localhost", "datadog@localhost"}
		o["skipBinlog"] = true
		o["updateGtidSet"] = "replace"
	} else {
		var schemas, tables []string
		for _, s := range pl.p.Include {
			if strings.Contains(s, ".") {
				tables = append(tables, s)
			} else {
				schemas = append(schemas, s)
			}
		}
		if len(schemas) > 0 {
			o["includeSchemas"] = schemas
		}
		if len(tables) > 0 {
			o["includeTables"] = tables
		}
	}
	prog(fmt.Sprintf("loading %s of data from %s (%d threads)", humanBytes(pl.m.DataBytes), pl.m.Prefix+"data", threads), 0.2)
	return h.shellAs(ctx, h.ShellHome, "util.loadDump", path, o, pl.env...)
}

// resetBinlogSQL clears the binary logs and gtid_executed (renamed in 8.4).
func resetBinlogSQL(version string) string {
	p := strings.SplitN(version, ".", 3)
	if len(p) >= 2 {
		major, _ := strconv.Atoi(p[0])
		minor, _ := strconv.Atoi(p[1])
		if major == 8 && minor < 4 {
			return "RESET MASTER"
		}
	}
	return "RESET BINARY LOGS AND GTIDS"
}

// replay pipes mysqlbinlog into mysql as dba_agent. --start-position applies to the first
// file only; the GTIDs of transactions already in the dump make the server skip them anyway.
// TZ=UTC makes --stop-datetime UTC.
func (h Restore) replay(ctx context.Context, files []string, startPos int64, until time.Time) error {
	args := []string{"--no-defaults", fmt.Sprintf("--start-position=%d", startPos),
		"--stop-datetime=" + until.Format("2006-01-02 15:04:05")}
	dump := exec.CommandContext(ctx, filepath.Join(h.Paths.BinDir, "mysqlbinlog"), append(args, files...)...)
	dump.Env = append(os.Environ(), "TZ=UTC", "LC_ALL=C")
	apply := exec.CommandContext(ctx, filepath.Join(h.Paths.BinDir, "mysql"), "--defaults-extra-file="+h.Paths.Secrets, "--binary-mode", "--batch")
	apply.Env = append(os.Environ(), "LC_ALL=C")
	pipe, err := dump.StdoutPipe()
	if err != nil {
		return err
	}
	apply.Stdin = pipe
	var dumpErr, applyErr strings.Builder
	dump.Stderr, apply.Stderr = &dumpErr, &applyErr
	apply.Stdout = io.Discard
	if err := apply.Start(); err != nil {
		return err
	}
	if err := dump.Run(); err != nil {
		_ = apply.Process.Kill()
		_ = apply.Wait()
		return fmt.Errorf("mysqlbinlog: %v: %s", err, lastLines(dumpErr.String(), 10))
	}
	if err := apply.Wait(); err != nil {
		return fmt.Errorf("applying binlogs: %v: %s", err, lastLines(applyErr.String(), 10))
	}
	return nil
}

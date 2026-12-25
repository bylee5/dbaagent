package postgresql

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/pgwal"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Restore replaces the data directory with a physical backup (optionally replaying the source's
// shipped WAL up to a time) or loads a logical backup's databases (docs/postgresql.md 8).
type Restore struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	Stores *bstore.Opener
	// Source reads another env's backups for job jobID through the controller (DESIGN 3.4).
	Source func(ctx context.Context, jobID string) (*s3store.Store, []string, func(), error)
	Env    api.Env
	Host   string
	// Ship is the WAL shipper: flushed before the data directory is replaced, paused while the
	// restore runs. nil: no shipping on this host.
	Ship interface {
		Flush(ctx context.Context) error
		Pause() func()
		ForgetSystemID()
	}
	Now func() time.Time
}

var (
	backupIDRE = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{6}$`)
	hostRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
	dbNameRE   = regexp.MustCompile(`^[^\x00-\x1f/]{1,63}$`)
)

// systemDBs are not application data.
var systemDBs = map[string]bool{"postgres": true, "template0": true, "template1": true}

type restorePlan struct {
	p       api.RestoreParams
	data    *s3store.Store // the copy restored from
	bucket  *s3store.Store // the WAL (the agent's bucket, or another env's)
	release func()
	m       api.Manifest
	wal     []s3store.Object // to fetch before anything changes (physical)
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
	case p.Location != "" && p.Location != api.LocationS3 && p.Location != api.LocationLocal:
		return p, fmt.Errorf("params.location must be %s or %s", api.LocationS3, api.LocationLocal)
	}
	if p.Mode == api.RestorePartial {
		if len(p.Include) == 0 {
			return p, errors.New("partial needs params.include (database names)")
		}
		if p.Until != nil {
			return p, errors.New("PITR (until) restores the whole server; it cannot be combined with partial")
		}
		for _, d := range p.Include {
			if !dbNameRE.MatchString(d) || systemDBs[d] && d != "postgres" {
				return p, fmt.Errorf("params.include %q: want a database name", d)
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

func (h Restore) stores() *bstore.Opener {
	if h.Stores != nil {
		return h.Stores
	}
	return &bstore.Opener{Default: h.Bucket}
}

// plan reads the manifest and checks what can be checked without changing the server: it runs
// again at the start of Run, before anything is replaced.
func (h Restore) plan(ctx context.Context, j api.Job) (restorePlan, error) {
	var pl restorePlan
	var err error
	if pl.p, err = parseRestore(j, h.Env, h.Host); err != nil {
		return pl, err
	}
	if !h.Managed() {
		return pl, fmt.Errorf("PostgreSQL is not managed by the agent (%s is missing): install it first (new-host)", h.Paths.Secrets)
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
	raw, err := pl.data.Get(ctx, prefix+"manifest.json")
	if err != nil {
		if errors.Is(err, s3store.ErrNotFound) {
			return pl, fmt.Errorf("backup %s of %s has no manifest (unfinished or deleted)", pl.p.BackupID, pl.p.SourceHost)
		}
		return pl, err
	}
	if err := json.Unmarshal(raw, &pl.m); err != nil {
		return pl, fmt.Errorf("manifest: %w", err)
	}
	if pl.m.Engine != api.EnginePostgreSQL || pl.m.Prefix != prefix {
		return pl, fmt.Errorf("manifest of %s does not describe a PostgreSQL backup at %s", pl.p.BackupID, prefix)
	}
	physical := pl.m.MethodOf() == api.MethodPhysical
	switch {
	case physical && len(pl.m.Parts) == 0:
		return pl, errors.New("the manifest lists no parts")
	case physical && pl.p.Mode == api.RestorePartial:
		return pl, errors.New("a physical backup restores the whole server: partial restores need a logical backup")
	case !physical && pl.p.Until != nil:
		return pl, errors.New("PITR needs a physical backup: a logical backup restores its own point only")
	}
	srv, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || srv == nil {
		return pl, fmt.Errorf("postgresql package: %v", err)
	}
	if Major(srv.Version) != Major(pl.m.ServerVersion) {
		return pl, fmt.Errorf("the backup is PostgreSQL %s; this host runs %s (restore into the same major)", pl.m.ServerVersion, srv.Version)
	}
	opts, err := h.Settings()
	if err != nil {
		return pl, err
	}
	dbs, err := h.appDBs(ctx, opts)
	if err != nil {
		return pl, err
	}
	if pl.p.Mode == api.RestoreNewHost && len(dbs) > 0 {
		return pl, fmt.Errorf("new-host needs a server without application databases; this one has %s (use in-place)", strings.Join(dbs, ", "))
	}
	if physical {
		need := pl.m.DataBytes + pl.m.DataBytes/5
		if free, err := freeBytes(filepath.Dir(opts["data_directory"])); err == nil && free < need {
			return pl, fmt.Errorf("%s has %s free; the backup needs about %s", filepath.Dir(opts["data_directory"]), humanBytes(free), humanBytes(need))
		}
		if err := h.planWAL(ctx, &pl, !h.ownWAL(pl)); err != nil {
			return pl, err
		}
	} else if pl.p.Mode == api.RestorePartial {
		have := map[string]bool{}
		for _, d := range pl.m.Databases {
			have[d.Name] = true
		}
		for _, d := range pl.p.Include {
			if !have[d] {
				return pl, fmt.Errorf("database %s is not in backup %s", d, pl.m.BackupID)
			}
		}
	}
	ok = true
	return pl, nil
}

// open2 opens the copy to restore from and, for PITR, the bucket with the WAL.
func (h Restore) open2(ctx context.Context, jobID string, pl *restorePlan) error {
	var err error
	if pl.p.Location == "" && pl.p.Resolved == nil {
		if pl.p.SourceEnv == h.Env {
			pl.bucket, err = h.Bucket(ctx)
			pl.release = func() {}
		} else if h.Source == nil {
			return fmt.Errorf("restoring a %s backup on a %s host needs the controller's source access, which this agent does not have", pl.p.SourceEnv, h.Env)
		} else {
			pl.bucket, _, pl.release, err = h.Source(ctx, jobID)
		}
		pl.data = pl.bucket
		return err
	}
	if pl.p.SourceEnv != h.Env {
		return fmt.Errorf("a %s backup is restored on a %s host from the default bucket only", pl.p.SourceEnv, h.Env)
	}
	pl.release = func() {}
	if pl.data, err = h.stores().Source(ctx, pl.p, h.Host); err != nil {
		return err
	}
	if pl.bucket, err = h.Bucket(ctx); err != nil && pl.p.Until != nil {
		return fmt.Errorf("PITR reads the WAL from the agent's bucket: %w", err)
	}
	return nil
}

// ownWAL says whether the backup's WAL is this server's, shipped by Ship: the restore flushes
// it before fetching, so what is not uploaded yet is checked only then.
func (h Restore) ownWAL(pl restorePlan) bool {
	return h.Ship != nil && pl.m.Hostname == h.Host && pl.m.Env == h.Env
}

// planWAL picks the WAL a physical restore fetches: every timeline history and, for PITR, the
// segments from the backup's start on. It checks they have no gaps and, with reach, that the
// uploads reach the target time.
func (h Restore) planWAL(ctx context.Context, pl *restorePlan, reach bool) error {
	pl.wal = nil
	m := pl.m
	if pl.bucket == nil || m.Position.SystemID == "" {
		if pl.p.Until != nil {
			return errors.New("the backup has no WAL position: PITR is not possible from it")
		}
		return nil
	}
	objs, err := pl.bucket.List(ctx, WALPrefix(m.Env, m.Hostname, m.Position.SystemID))
	if err != nil {
		return err
	}
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	for _, o := range objs {
		if pgwal.IsHistory(path.Base(o.Key)) {
			pl.wal = append(pl.wal, o)
		}
	}
	if pl.p.Until == nil {
		return nil
	}
	until := pl.p.Until.UTC()
	switch {
	case !until.After(m.FinishedAt):
		return fmt.Errorf("until %s is before the backup finished (%s): choose a later time or an earlier backup",
			until.Format(time.RFC3339), m.FinishedAt.Format(time.RFC3339))
	case until.After(h.now()):
		return fmt.Errorf("until %s is in the future", until.Format(time.RFC3339))
	}
	startTL, startSeq, ok := pgwal.Segment(m.Position.WALFile)
	if !ok {
		return fmt.Errorf("manifest wal_file %q is not a WAL segment", m.Position.WALFile)
	}
	seqs := map[uint64]bool{}
	var last time.Time
	for _, o := range objs {
		tl, seq, ok := pgwal.Segment(path.Base(o.Key))
		if !ok || tl < startTL || seq < startSeq {
			continue
		}
		pl.wal = append(pl.wal, o)
		seqs[seq] = true
		if o.LastModified.After(last) {
			last = o.LastModified
		}
	}
	if !seqs[startSeq] {
		return fmt.Errorf("%s (the backup's start) is not in the bucket", m.Position.WALFile)
	}
	sorted := make([]uint64, 0, len(seqs))
	for s := range seqs {
		sorted = append(sorted, s)
	}
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	for i := 1; i < len(sorted); i++ {
		if !pgwal.Follows(sorted[i-1], sorted[i]) {
			return fmt.Errorf("WAL is missing from the bucket after position %X (the shipped WAL has a gap)", sorted[i-1])
		}
	}
	if reach && last.Before(until) {
		return fmt.Errorf("the shipped WAL of %s reaches %s only; choose an earlier time or wait for the next upload (every 5 minutes)",
			m.Hostname, last.UTC().Format(time.RFC3339))
	}
	return nil
}

// appDBs lists the databases outside postgres and the templates.
func (h Restore) appDBs(ctx context.Context, opts map[string]string) ([]string, error) {
	out, err := h.psql(ctx, opts["port"], "postgres", "SELECT datname FROM pg_database ORDER BY 1")
	if err != nil {
		return nil, err
	}
	var dbs []string
	for _, d := range strings.Split(out, "\n") {
		if d != "" && !systemDBs[d] {
			dbs = append(dbs, d)
		}
	}
	return dbs, nil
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
	res := api.RestoreResult{Engine: api.EnginePostgreSQL, Mode: pl.p.Mode, BackupID: pl.m.BackupID,
		Source: pl.data.String() + pl.m.Prefix, Until: pl.p.Until, DataBytes: pl.m.DataBytes}
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	if pl.m.MethodOf() == api.MethodPhysical {
		if err := h.physical(ctx, j.ID, pl, opts, &res, prog); err != nil {
			return nil, err
		}
	} else if err := h.logical(ctx, pl, opts, &res, prog); err != nil {
		return nil, err
	}
	dbs, err := h.appDBs(ctx, opts)
	if err != nil {
		return nil, err
	}
	res.Schemas = len(dbs)
	return json.Marshal(res)
}

// putBack undoes a physical restore that failed after the data directory was moved aside: the
// restored directory is kept beside it, the old one goes back and the server starts on it.
func (h Restore) putBack(datadir, old string, res *api.RestoreResult, cause error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	_ = os.Remove(filepath.Join(h.Paths.ConfDir, recoveryConf))
	_ = h.Sys.Control(ctx, "stop", Unit)
	if old == "" {
		return fmt.Errorf("%w (there was no old data directory; PostgreSQL is stopped)", cause)
	}
	failed := datadir + ".failed-restore-" + h.now().UTC().Format("20060102T150405Z")
	if err := os.Rename(datadir, failed); err != nil {
		return fmt.Errorf("%w (putting the old data back failed: %v; the old data is in %s, PostgreSQL is stopped)", cause, err, old)
	}
	if err := os.Rename(old, datadir); err != nil {
		return fmt.Errorf("%w (putting the old data back failed: %v; the old data is in %s, PostgreSQL is stopped)", cause, err, old)
	}
	res.OldDirs, res.OldDatadir = []string{failed}, failed
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return fmt.Errorf("%w (the old data is back in %s but PostgreSQL did not start: %v; the restored data is in %s)", cause, datadir, err, failed)
	}
	return fmt.Errorf("%w (the old data is back in %s and PostgreSQL runs on it; the restored data is in %s)", cause, datadir, failed)
}

func (h Restore) physical(ctx context.Context, jobID string, pl restorePlan, opts map[string]string, res *api.RestoreResult, prog jobrunner.Progress) error {
	// the escrowed passwords go back on the restored roles (PG2): check them before anything changes
	pw := map[string]string{}
	for _, u := range []string{userAgent, userExporter} {
		v, err := h.Escrow.GetSecret(ctx, SecretName(u), 0)
		if err != nil {
			return fmt.Errorf("escrow %s (nothing was changed): %w", SecretName(u), err)
		}
		pw[u] = v.Value
	}
	if c, err := readPGPass(h.Paths.Secrets); err != nil || c.Password != pw[userAgent] {
		return fmt.Errorf("%s does not hold the escrowed %s password (dbactl secret get %s %s): nothing was changed",
			h.Paths.Secrets, SecretName(userAgent), h.Host, SecretName(userAgent))
	}
	datadir := opts["data_directory"]
	// the WAL first, readable by the server: nothing is replaced if it cannot be fetched
	walDir := filepath.Join(filepath.Dir(datadir), ".dba-agent-restore-"+jobID)
	if err := h.mkdirOwned(walDir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(walDir)
	uid, gid, err := h.osUser()
	if err != nil {
		return err
	}
	if h.Ship != nil {
		// the server's last WAL goes to the bucket first: a target a moment ago is in it
		if err := h.Ship.Flush(ctx); err != nil {
			return fmt.Errorf("shipping the current WAL before the restore (nothing was changed): %w", err)
		}
		resume := h.Ship.Pause()
		defer resume()
		defer h.Ship.ForgetSystemID()
		if pl.p.Until != nil {
			if err := h.planWAL(ctx, &pl, true); err != nil {
				return fmt.Errorf("%w (nothing was changed)", err)
			}
		}
	}
	for i, o := range pl.wal {
		name := path.Base(o.Key)
		prog(fmt.Sprintf("downloading WAL %s (%d/%d)", name, i+1, len(pl.wal)), 0.02)
		f := filepath.Join(walDir, name)
		if err := download(ctx, pl.bucket, o.Key, f); err != nil {
			return err
		}
		if err := os.Chown(f, uid, gid); err != nil {
			return err
		}
	}
	prog("stopping PostgreSQL", 0.05)
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return err
	}
	old := datadir + ".before-restore-" + h.now().UTC().Format("20060102T150405Z")
	switch err := os.Rename(datadir, old); {
	case err == nil:
		res.OldDirs, res.OldDatadir = []string{old}, old
	case !os.IsNotExist(err):
		return err
	}
	if err := h.mkdirOwned(datadir, 0o700); err != nil {
		return err
	}
	prog(fmt.Sprintf("extracting %s (%d part(s))", humanBytes(pl.m.StoredBytes), len(pl.m.Parts)), 0.1)
	// a failure from here puts the old data directory back and starts it
	moved := res.OldDatadir // empty when there was no data directory
	failed := func(err error) error {
		return h.putBack(datadir, moved, res, err)
	}
	if err := h.extract(ctx, pl, datadir, uid, gid); err != nil {
		return failed(err)
	}
	// recovery: always to a new timeline (PG7)
	target := "recovery_target = 'immediate'\n"
	if pl.p.Until != nil {
		target = "recovery_target_time = " + quote(pl.p.Until.UTC().Format("2006-01-02 15:04:05.999999+00")) + "\nrecovery_target_inclusive = off\n"
	}
	rc := filepath.Join(h.Paths.ConfDir, recoveryConf)
	text := fmt.Sprintf("# written by dba-agent (restore %s): removed after the promotion\nrestore_command = %s\n%srecovery_target_action = 'promote'\n",
		jobID, quote("cp "+walDir+"/%f %p"), target)
	if err := os.WriteFile(rc, []byte(text), 0o644); err != nil {
		return failed(err)
	}
	defer os.Remove(rc)
	sig := filepath.Join(datadir, "recovery.signal")
	if err := os.WriteFile(sig, nil, 0o600); err != nil {
		return failed(err)
	}
	if err := os.Chown(sig, uid, gid); err != nil {
		return failed(err)
	}
	msg := "starting PostgreSQL (recovery to the backup's end)"
	if pl.p.Until != nil {
		msg = fmt.Sprintf("starting PostgreSQL (replaying %d WAL file(s) until %s)", len(pl.wal), pl.p.Until.UTC().Format(time.RFC3339))
	}
	prog(msg, 0.6)
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return failed(fmt.Errorf("%w:\n%s", err, h.logTail(opts, 15)))
	}
	if err := h.waitPromoted(ctx, opts); err != nil {
		return failed(fmt.Errorf("%w:\n%s", err, h.logTail(opts, 15)))
	}
	if err := os.Remove(rc); err != nil && !os.IsNotExist(err) {
		return err
	}
	prog("setting the agent's passwords on the restored roles", 0.9)
	stmts, err := accountSQL(pw, false)
	if err != nil {
		return err
	}
	if _, err := h.asPostgres(ctx, opts, stmts+"SELECT pg_reload_conf();\n"); err != nil {
		return errors.New(redact(err.Error(), pw[userAgent], pw[userExporter]))
	}
	if pl.p.Until != nil {
		res.Binlogs = len(pl.wal)
	}
	return nil
}

// waitPromoted waits until recovery ends (the server promoted itself to a new timeline).
func (h Restore) waitPromoted(ctx context.Context, opts map[string]string) error {
	wait := h.StartWait
	if wait <= 0 {
		wait = 6 * time.Hour // replaying a day of WAL takes a while
	}
	deadline := time.Now().Add(wait)
	for {
		out, err := h.asPostgres(ctx, opts, "SELECT pg_is_in_recovery()")
		if err == nil && out == "f" {
			return nil
		}
		if active, _ := h.Sys.UnitStatus(ctx, Unit); !active {
			return fmt.Errorf("%s stopped during recovery:\n%s", Unit, h.logTail(opts, 20))
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("recovery did not finish within %s:\n%s", wait, h.logTail(opts, 15))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// extract streams the parts through zstd into the data directory, owned by the server's user.
func (h Restore) extract(ctx context.Context, pl restorePlan, dir string, uid, gid int) error {
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(bstore.ReadParts(ctx, pl.data, pl.m.Parts, pw)) }()
	defer pr.Close()
	zr, err := zstd.NewReader(pr)
	if err != nil {
		return err
	}
	defer zr.Close()
	return untar(tar.NewReader(zr), dir, uid, gid)
}

// untar writes a tar stream under dir; names that leave dir are refused.
func untar(tr *tar.Reader, dir string, uid, gid int) error {
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(hd.Name))
		if name == "." {
			continue
		}
		if filepath.IsAbs(name) || name == ".." || strings.HasPrefix(name, ".."+string(filepath.Separator)) {
			return fmt.Errorf("tar entry %q leaves the data directory", hd.Name)
		}
		p := filepath.Join(dir, name)
		mode := os.FileMode(hd.Mode).Perm()
		switch hd.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0o700); err != nil {
				return err
			}
			if err := os.Chmod(p, mode|0o700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				return err
			}
			f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode|0o600)
			if err != nil {
				return err
			}
			if _, err := io.Copy(f, tr); err != nil {
				f.Close()
				return err
			}
			if err := f.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if err := os.Symlink(hd.Linkname, p); err != nil {
				return err
			}
		default:
			continue
		}
		if err := os.Lchown(p, uid, gid); err != nil {
			return err
		}
	}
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

// agentRoleRE matches the globals lines about the roles the agent owns on this host.
var agentRoleRE = regexp.MustCompile(`(?i)\b(ROLE|TO|FROM)\s+"?(dba_agent|dba_exporter|postgres)"?\b`)

// FilterGlobals drops pg_dumpall -g lines that would touch this host's agent roles or postgres.
func FilterGlobals(sql string) string {
	var out []string
	for _, l := range strings.Split(sql, "\n") {
		if agentRoleRE.MatchString(l) {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}

// logical loads the globals (roles) and the databases: new-host and in-place all of them,
// partial the included ones. A database that exists is renamed aside first.
func (h Restore) logical(ctx context.Context, pl restorePlan, opts map[string]string, res *api.RestoreResult, prog jobrunner.Progress) error {
	port := opts["port"]
	if pl.p.Mode != api.RestorePartial && len(pl.m.Parts) > 0 {
		prog("loading roles (pg_dumpall -g)", 0.05)
		var b strings.Builder
		if err := bstore.ReadParts(ctx, pl.data, pl.m.Parts, &b); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, h.bin("psql"), "-X", "-q", "-d", "postgres")
		cmd.Env = h.env(port)
		cmd.Stdin = strings.NewReader(FilterGlobals(b.String()))
		if out, err := cmd.CombinedOutput(); err != nil { // "role exists" errors do not stop psql
			return fmt.Errorf("loading roles: %v: %s", err, lastLines(string(out), 10))
		}
	}
	want := map[string]bool{}
	for _, d := range pl.p.Include {
		want[d] = true
	}
	stamp := h.now().UTC().Format("20060102T150405Z")
	var todo []api.ManifestDB
	for _, d := range pl.m.Databases {
		if pl.p.Mode == api.RestorePartial && !want[d.Name] {
			continue
		}
		todo = append(todo, d)
	}
	for i, d := range todo {
		prog(fmt.Sprintf("restoring database %s (%d/%d, %s)", d.Name, i+1, len(todo), humanBytes(d.Size)), 0.1+0.8*float64(i)/float64(len(todo)))
		exists, err := h.psql(ctx, port, "template1", "SELECT count(*) FROM pg_database WHERE datname = "+literal(d.Name))
		if err != nil {
			return err
		}
		args := []string{"-w", "--exit-on-error", "-d", "template1", "--create"}
		if exists == "1" {
			if pl.p.Mode == api.RestoreNewHost && d.Name == "postgres" {
				// the fresh server's empty postgres database takes the backup's objects
				args = []string{"-w", "--exit-on-error", "-d", "postgres", "--clean", "--if-exists"}
			} else {
				aside := oldName(d.Name, stamp)
				if _, err := h.psql(ctx, port, "template1", fmt.Sprintf(
					"SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = %s AND pid <> pg_backend_pid();\nALTER DATABASE %s RENAME TO %s;",
					literal(d.Name), ident(d.Name), ident(aside))); err != nil {
					return err
				}
				res.OldDatabases = append(res.OldDatabases, aside)
			}
		}
		if err := h.pgRestore(ctx, port, pl.data, d.Parts, args); err != nil {
			return fmt.Errorf("database %s: %w", d.Name, err)
		}
		res.Databases = append(res.Databases, d.Name)
	}
	return nil
}

// oldName is the name a database is renamed to before a restore replaces it (at most 63 bytes).
func oldName(db, stamp string) string {
	suffix := "_before_restore_" + stamp
	if len(db)+len(suffix) > 63 {
		db = db[:63-len(suffix)]
	}
	return db + suffix
}

// pgRestore streams a dump's parts into pg_restore as dba_agent.
func (h Restore) pgRestore(ctx context.Context, port string, st *s3store.Store, parts []api.ManifestPart, args []string) error {
	cmd := exec.CommandContext(ctx, h.bin("pg_restore"), args...)
	cmd.Env = h.env(port)
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return err
	}
	rerr := bstore.ReadParts(ctx, st, parts, in)
	in.Close()
	werr := cmd.Wait()
	if werr != nil {
		return fmt.Errorf("pg_restore: %v: %s", werr, lastLines(out.String(), 10))
	}
	return rerr
}

// Postcheck: the server answers as dba_agent and postgres_exporter sees it.
func (h Restore) Postcheck(ctx context.Context, j api.Job, prog jobrunner.Progress) error {
	version, err := h.Query(ctx, "SHOW server_version")
	if err != nil {
		return err
	}
	if out, err := h.Query(ctx, "SELECT pg_is_in_recovery()"); err != nil || out != "f" {
		return fmt.Errorf("the server is still in recovery (%s %v)", out, err)
	}
	prog("PostgreSQL "+version+" answers as "+userAgent, 0.9)
	if err := h.probeExporter(ctx, time.Minute); err != nil {
		return fmt.Errorf("postgres_exporter: %w", err)
	}
	return nil
}

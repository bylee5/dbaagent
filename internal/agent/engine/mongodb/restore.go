package mongodb

import (
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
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

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Restore loads a full backup with mongorestore and, for PITR, replays the source's shipped
// oplog chunks (DESIGN 7.8).
//
// new-host and in-place re-initialize the server: the old data directory is renamed aside
// (nothing is deleted), mongod starts on an empty one, the replica set is initiated again and
// the agent's accounts are created with the escrowed passwords. The archive is loaded by a
// temporary user that no dump contains: the dump's users replace same-named ones (another
// server's agent accounts), so the agent's accounts are reset afterwards and the temporary user
// is dropped (DESIGN 3.5.4). partial restores databases or collections into the running server,
// replacing them (--drop).
type Restore struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	// Stores opens named storages and local directories (a backup's other copies); nil: the
	// bucket only.
	Stores *bstore.Opener
	// Source reads another env's backups for job jobID through the controller (DESIGN 3.4), with a
	// release. nil: only this env's backups can be restored.
	Source func(ctx context.Context, jobID string) (*s3store.Store, []string, func(), error)
	Env    api.Env
	Host   string
	// Ship is the oplog shipper: flushed before the data is replaced, paused while the restore
	// runs. nil: no shipping on this host.
	Ship interface {
		Flush(ctx context.Context) error
		Pause() func()
	}
	Now func() time.Time
}

// systemDBs are not application data.
var systemDBs = map[string]bool{"admin": true, "local": true, "config": true}

var (
	backupIDRE = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{6}$`)
	hostRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
	// db or db.collection (collection names may hold dots)
	includeRE = regexp.MustCompile(`^[^.$\s"'/\\*]+(\.[^$\s"'\\*]+)?$`)
)

type restorePlan struct {
	p       api.RestoreParams
	data    *s3store.Store // the copy restored from
	bucket  *s3store.Store // the oplog chunks
	release func()
	m       api.Manifest
	oplogs  []s3store.Object // chunks to replay, in order (PITR)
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
			return p, errors.New("partial needs params.include (databases or database.collection)")
		}
		if p.Until != nil {
			return p, errors.New("PITR (until) restores the whole server; it cannot be combined with partial")
		}
		for _, s := range p.Include {
			if !includeRE.MatchString(s) || systemDBs[strings.SplitN(s, ".", 2)[0]] {
				return p, fmt.Errorf("params.include %q: want an application database or database.collection", s)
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
	if err := h.needBackupTool(ctx); err != nil {
		return pl, err
	}
	if pl.p, err = parseRestore(j, h.Env, h.Host); err != nil {
		return pl, err
	}
	if !h.Managed() {
		return pl, fmt.Errorf("MongoDB is not managed by the agent (%s is missing): install it first (new-host)", h.Paths.Secrets)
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
	if errors.Is(err, s3store.ErrNotFound) {
		return pl, fmt.Errorf("backup %s of %s has no manifest (unfinished or deleted)", pl.p.BackupID, pl.p.SourceHost)
	} else if err != nil {
		return pl, err
	}
	if err := json.Unmarshal(raw, &pl.m); err != nil {
		return pl, fmt.Errorf("%smanifest.json: %w", prefix, err)
	}
	if pl.m.Engine != api.EngineMongoDB || pl.m.Prefix != prefix || len(pl.m.Parts) == 0 {
		return pl, fmt.Errorf("manifest of %s does not describe a MongoDB backup at %s", pl.p.BackupID, prefix)
	}
	srv, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || srv == nil {
		return pl, fmt.Errorf("mongodb package: %v", err)
	}
	if !sameSeries(srv.Version, pl.m.ServerVersion) {
		return pl, fmt.Errorf("the backup is MongoDB %s; this host runs %s (restore into the same major)", pl.m.ServerVersion, srv.Version)
	}
	cl, c, err := h.admin()
	if err != nil {
		return pl, err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	dbs, err := appDatabases(ctx, cl)
	if err != nil {
		return pl, fmt.Errorf("connecting as %s: %w", userAdmin, err)
	}
	if pl.p.Mode == api.RestoreNewHost && len(dbs) > 0 {
		return pl, fmt.Errorf("new-host needs a server without application databases; this one has %s (use in-place)", strings.Join(dbs, ", "))
	}
	if pl.p.Mode != api.RestorePartial {
		// data + indexes being built; the old data stays aside
		need := pl.m.DataBytes + pl.m.DataBytes/5
		if free, err := freeBytes(filepath.Dir(c.DBPath)); err == nil && free < need {
			return pl, fmt.Errorf("%s has %s free; restoring %s of data needs about %s", filepath.Dir(c.DBPath), humanBytes(free), humanBytes(pl.m.DataBytes), humanBytes(need))
		}
	}
	if pl.p.Until != nil {
		if err := h.planOplogs(ctx, &pl); err != nil {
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

// open2 opens the copy to restore from and, for PITR, the bucket with the oplog chunks: a local
// or named-storage copy is restored in its own env only; the chunks are always in the agent's
// bucket.
func (h Restore) open2(ctx context.Context, jobID string, pl *restorePlan) error {
	var err error
	if pl.p.Location == "" && pl.p.Resolved == nil {
		if pl.bucket, _, pl.release, err = h.source(ctx, jobID, pl.p.SourceEnv); err != nil {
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
			return fmt.Errorf("PITR reads the oplog from the agent's bucket: %w", err)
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

// planOplogs picks the shipped oplog chunks from the backup's position on and checks that they
// are contiguous and reach the target time.
func (h Restore) planOplogs(ctx context.Context, pl *restorePlan) error {
	m, until := pl.m, pl.p.Until.UTC()
	pos, err := oplog.Parse(m.Position.OplogTS)
	if err != nil || m.Position.ReplicaSetID == "" {
		return errors.New("the backup has no oplog position: PITR is not possible from it")
	}
	switch {
	case until.Before(m.FinishedAt.Truncate(time.Second).Add(time.Second)):
		// the dump's own oplog section is replayed whole and reaches the end of the dump
		return fmt.Errorf("until %s is before the backup finished (%s): choose a later time or an older backup",
			until.Format(time.RFC3339), m.FinishedAt.Format(time.RFC3339))
	case until.After(h.now()):
		return fmt.Errorf("until %s is in the future", until.Format(time.RFC3339))
	}
	objs, err := pl.bucket.List(ctx, oplog.Prefix(string(m.Env), m.Hostname, m.Position.ReplicaSetID))
	if err != nil {
		return err
	}
	pl.oplogs, err = oplogChain(objs, pos, oplog.Timestamp{T: uint32(until.Unix())})
	if err != nil {
		return fmt.Errorf("%s: %w", m.Hostname, err)
	}
	return nil
}

// oplogChain returns the chunks that continue from pos without a gap until one reaches target.
func oplogChain(objs []s3store.Object, pos, target oplog.Timestamp) ([]s3store.Object, error) {
	sort.Slice(objs, func(i, j int) bool { return objs[i].Key < objs[j].Key })
	var out []s3store.Object
	var prev oplog.Timestamp
	for _, o := range objs {
		after, last, ok := oplog.ParseName(o.Key)
		if !ok || !pos.Before(last) {
			continue // not a chunk, or entirely before the backup
		}
		if len(out) == 0 {
			if pos.Before(after) {
				return nil, fmt.Errorf("the shipped oplog starts at %s, after the backup's position %s",
					after.Time().Format(time.RFC3339), pos.Time().Format(time.RFC3339))
			}
		} else if after != prev {
			return nil, fmt.Errorf("the shipped oplog has a gap between %s and %s",
				prev.Time().Format(time.RFC3339), after.Time().Format(time.RFC3339))
		}
		out = append(out, o)
		prev = last
		if !last.Before(target) {
			return out, nil
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no oplog after the backup is in the bucket")
	}
	return nil, fmt.Errorf("the shipped oplog reaches %s only; choose an earlier time or wait for the next upload (every 5 minutes)",
		prev.Time().Format(time.RFC3339))
}

func appDatabases(ctx context.Context, cl *mongo.Client) ([]string, error) {
	names, err := cl.ListDatabaseNames(ctx, bson.D{})
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range names {
		if !systemDBs[n] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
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
	res := api.RestoreResult{Engine: api.EngineMongoDB, Mode: pl.p.Mode, BackupID: pl.m.BackupID,
		Source: pl.data.String() + pl.m.Prefix, Until: pl.p.Until, DataBytes: pl.m.DataBytes}
	work := filepath.Join(h.TmpDir, "restore-"+j.ID)
	if err := os.MkdirAll(filepath.Join(work, "replay"), 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	// the oplog first: nothing is replaced if it cannot be fetched
	if len(pl.oplogs) > 0 {
		prog(fmt.Sprintf("downloading %d oplog chunk(s)", len(pl.oplogs)), 0.02)
		if err := gather(ctx, pl.bucket, pl.oplogs, filepath.Join(work, "replay", "oplog.bson")); err != nil {
			return nil, err
		}
	}

	if h.Ship != nil {
		if pl.p.Mode != api.RestorePartial {
			if err := h.Ship.Flush(ctx); err != nil {
				return nil, fmt.Errorf("shipping the current oplog before replacing the data: %w", err)
			}
		}
		resume := h.Ship.Pause()
		defer resume()
	}

	c, err := h.conf()
	if err != nil {
		return nil, err
	}
	pw, err := h.escrowed(ctx)
	if err != nil {
		return nil, err
	}
	if pl.p.Mode != api.RestorePartial {
		prog("re-initializing the data directory and the replica set", 0.05)
		if res.OldDatadir, err = h.reinitialize(ctx, c, pw); err != nil {
			return nil, err
		}
		res.OldDirs = []string{res.OldDatadir}
	}

	tmpUser, tmpPw, err := h.tempUser(ctx, c, pw[userAdmin])
	if err != nil {
		return nil, err
	}
	cfg, err := h.toolConfig(tmpPw)
	if err != nil {
		return nil, err
	}
	defer os.Remove(cfg)
	threads := pl.p.Threads
	if threads == 0 {
		threads = 4
	}
	args := append(toolArgs(c.Port, tmpUser, cfg), "--archive", "--gzip", "--numInsertionWorkersPerCollection="+strconv.Itoa(threads))
	if pl.p.Mode == api.RestorePartial {
		args = append(args, "--drop")
		for _, s := range pl.p.Include {
			if !strings.Contains(s, ".") {
				s += ".*"
			}
			args = append(args, "--nsInclude="+s)
		}
	} else {
		args = append(args, "--oplogReplay")
	}
	prog(fmt.Sprintf("restoring %s from %s (%d part(s))", humanBytes(pl.m.StoredBytes), pl.m.Prefix+"data/", len(pl.m.Parts)), 0.2)
	in := &partsReader{ctx: ctx, bucket: pl.data, parts: pl.m.Parts}
	defer in.Close()
	if err := h.restoreTool(ctx, args, in, tmpPw); err != nil {
		return nil, err
	}
	// mongorestore stops at the archive's terminator: the gzip trailer is still unread
	if _, err := io.Copy(io.Discard, in); err != nil {
		return nil, err
	}
	if err := in.verified(); err != nil {
		return nil, err
	}

	if len(pl.oplogs) > 0 {
		limit := oplog.Timestamp{T: uint32(pl.p.Until.Unix())}
		prog(fmt.Sprintf("replaying %d oplog chunk(s) until %s", len(pl.oplogs), pl.p.Until.UTC().Format(time.RFC3339)), 0.85)
		args := append(toolArgs(c.Port, tmpUser, cfg), "--oplogReplay", "--oplogLimit="+limit.Arg(), filepath.Join(work, "replay"))
		if err := h.restoreTool(ctx, args, nil, tmpPw); err != nil {
			return nil, err
		}
		res.Oplogs = len(pl.oplogs)
	}

	// the dump (or the replayed oplog) may have brought the source's agent accounts
	if err := h.finishAccounts(ctx, c, tmpUser, tmpPw, pw); err != nil {
		return nil, err
	}
	cl, _, err := h.admin()
	if err != nil {
		return nil, err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	dbs, err := appDatabases(ctx, cl)
	if err != nil {
		return nil, err
	}
	res.Schemas = len(dbs)
	return json.Marshal(res)
}

// escrowed returns the agent's account passwords from escrow; the local file must hold the
// same dba_admin password (the accounts are recreated from escrow).
func (h Restore) escrowed(ctx context.Context) (map[string]string, error) {
	pw := map[string]string{}
	for _, u := range agentUsers {
		v, err := h.Escrow.GetSecret(ctx, SecretName(u.name), 0)
		if err != nil {
			return nil, fmt.Errorf("escrow %s (nothing was changed): %w", SecretName(u.name), err)
		}
		pw[u.name] = v.Value
	}
	if s, err := loadSecrets(h.Paths.Secrets); err != nil || s.Admin.Password != pw[userAdmin] || s.Backup.Password != pw[userBackup] {
		return nil, fmt.Errorf("%s does not hold the escrowed passwords (dbactl secret get %s %s): nothing was changed",
			h.Paths.Secrets, h.Host, SecretName(userAdmin))
	}
	return pw, nil
}

// reinitialize stops mongod, renames the data directory aside, starts on an empty one,
// initiates the replica set with the same member and creates the agent's accounts. It returns
// where the old data went.
func (h Restore) reinitialize(ctx context.Context, c serverConf, pw map[string]string) (string, error) {
	cl, _, err := h.admin()
	if err != nil {
		return "", err
	}
	var cfg struct {
		Config struct {
			Members []struct {
				Host string `bson:"host"`
			} `bson:"members"`
		} `bson:"config"`
	}
	err = run(ctx, cl, "admin", bsonCmd("replSetGetConfig"), &cfg)
	cl.Disconnect(context.WithoutCancel(ctx))
	if err != nil {
		return "", err
	}
	if len(cfg.Config.Members) != 1 {
		return "", fmt.Errorf("the replica set has %d members: restore re-initializes single-member sets only", len(cfg.Config.Members))
	}
	member := cfg.Config.Members[0].Host
	u, err := user.Lookup(osUser)
	if err != nil {
		return "", err
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(u.Gid)

	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return "", err
	}
	old := c.DBPath + ".before-restore-" + h.now().UTC().Format("20060102T150405Z")
	if err := os.Rename(c.DBPath, old); err != nil {
		return "", err
	}
	if err := os.Mkdir(c.DBPath, 0o750); err != nil {
		return "", err
	}
	if err := os.Chown(c.DBPath, uid, gid); err != nil {
		return "", err
	}
	if err := h.Sys.Control(ctx, "start", Unit); err != nil {
		return "", fmt.Errorf("%w (the old data is in %s)", err, old)
	}
	if err := h.waitAlive(ctx, c); err != nil {
		return "", fmt.Errorf("%w (the old data is in %s)", err, old)
	}
	if err := h.setup(ctx, c, member, pw); err != nil {
		return "", fmt.Errorf("%s (the old data is in %s)", redact(err.Error(), pw[userAdmin], pw[userBackup], pw[userExporter]), old)
	}
	return old, nil
}

// tempUser creates the user that runs mongorestore: no dump holds it, so the dump's users do
// not replace it.
func (h Restore) tempUser(ctx context.Context, c serverConf, adminPw string) (string, string, error) {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	name := "dba_restore_" + hex.EncodeToString(b)
	pw, err := password()
	if err != nil {
		return "", "", err
	}
	cl, err := connect(c.Port, userAdmin, adminPw)
	if err != nil {
		return "", "", err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	if err := run(ctx, cl, "admin", bson.D{{Key: "createUser", Value: name}, {Key: "pwd", Value: pw},
		{Key: "roles", Value: roles("root", roleOplogReplay)}}, nil); err != nil {
		return "", "", fmt.Errorf("createUser %s: %w", name, err)
	}
	return name, pw, nil
}

// finishAccounts resets the agent's accounts to the escrowed passwords and drops the
// temporary user.
func (h Restore) finishAccounts(ctx context.Context, c serverConf, tmpUser, tmpPw string, pw map[string]string) error {
	cl, err := connect(c.Port, tmpUser, tmpPw)
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	if err := ensureAccounts(ctx, cl, pw); err != nil {
		return fmt.Errorf("resetting the agent's accounts: %w", err)
	}
	ad, err := connect(c.Port, userAdmin, pw[userAdmin])
	if err != nil {
		return err
	}
	defer ad.Disconnect(context.WithoutCancel(ctx))
	return run(ctx, ad, "admin", bson.D{{Key: "dropUser", Value: tmpUser}}, nil)
}

// restoreTool runs mongorestore with stdin.
func (h Restore) restoreTool(ctx context.Context, args []string, stdin io.Reader, pass string) error {
	cmd := exec.CommandContext(ctx, filepath.Join(h.Paths.ToolsBin, "mongorestore"), args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdin = stdin
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("mongorestore: %v\n%s", err, lastLines(redact(out.String(), pass), 20))
	}
	return nil
}

// gather downloads oplog chunks and writes their entries, in order, to one BSON file.
func gather(ctx context.Context, bucket *s3store.Store, objs []s3store.Object, path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, o := range objs {
		r, err := bucket.Open(ctx, o.Key)
		if err != nil {
			return err
		}
		gz, err := gzip.NewReader(r)
		if err == nil {
			_, err = io.Copy(f, gz)
		}
		r.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", o.Key, err)
		}
	}
	return f.Close()
}

// partsReader streams the archive parts in order and checks each one's sha256.
type partsReader struct {
	ctx    context.Context
	bucket *s3store.Store
	parts  []api.ManifestPart
	i      int
	cur    io.ReadCloser
	sum    hash.Hash
	n      int64
	err    error
	done   int
}

func (r *partsReader) Read(p []byte) (int, error) {
	for {
		if r.err != nil {
			return 0, r.err
		}
		if r.cur == nil {
			if r.i >= len(r.parts) {
				return 0, io.EOF
			}
			if r.cur, r.err = r.bucket.Open(r.ctx, r.parts[r.i].Key); r.err != nil {
				return 0, r.err
			}
			r.sum, r.n = sha256.New(), 0
		}
		n, err := r.cur.Read(p)
		r.sum.Write(p[:n])
		r.n += int64(n)
		if err == io.EOF {
			r.cur.Close()
			r.cur = nil
			pt := r.parts[r.i]
			if got := hex.EncodeToString(r.sum.Sum(nil)); got != pt.SHA256 || r.n != pt.Size {
				r.err = fmt.Errorf("%s: sha256 %s (%d bytes), the manifest says %s (%d bytes)", pt.Key, got, r.n, pt.SHA256, pt.Size)
			}
			r.i++
			r.done++
			if n > 0 {
				return n, nil
			}
			continue
		}
		return n, err
	}
}

// verified reports a checksum mismatch or a part mongorestore did not read to the end.
func (r *partsReader) verified() error {
	if r.err != nil {
		return r.err
	}
	if r.done != len(r.parts) {
		return fmt.Errorf("mongorestore stopped after %d of %d archive part(s)", r.done, len(r.parts))
	}
	return nil
}

func (r *partsReader) Close() error {
	if r.cur != nil {
		return r.cur.Close()
	}
	return nil
}

// Postcheck: the member is the primary, answers as dba_admin, and mongodb_exporter sees it.
func (h Restore) Postcheck(ctx context.Context, _ api.Job, prog jobrunner.Progress) error {
	cl, _, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	var hl hello
	if err := run(ctx, cl, "admin", bsonCmd("hello"), &hl); err != nil {
		return fmt.Errorf("connecting as %s: %w", userAdmin, err)
	}
	if !hl.IsWritablePrimary {
		return errors.New("the member is not the primary")
	}
	prog("MongoDB is the primary of "+hl.SetName+", answers as "+userAdmin, 0.9)
	if err := h.probeExporter(ctx, time.Minute); err != nil {
		return fmt.Errorf("mongodb_exporter: %w", err)
	}
	return nil
}

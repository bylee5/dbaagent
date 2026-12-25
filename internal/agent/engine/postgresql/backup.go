package postgresql

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/pgwal"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Backup takes physical backups with pg_basebackup (the base of PITR) and logical ones with
// pg_dumpall -g and pg_dump per database (docs/postgresql.md 7). The streams go straight to
// the bucket (or a local directory) in parts; manifest.json is written last. The same code
// runs for backup jobs and for the agent's own schedule (D5).
type Backup struct {
	*Engine
	Bucket     func(ctx context.Context) (*s3store.Store, error)
	Stores     *bstore.Opener
	Env        api.Env
	Host       string
	Record     func(b api.Backup)
	RecordCopy func(b api.Backup)
	Config     func(ctx context.Context) (sha256, key string)
	ConfSet    func(ctx context.Context) []api.ConfRef
	Now        func() time.Time
	// PartSize splits a physical backup's stream (default 1 GiB).
	PartSize int64
	Log      *slog.Logger
}

const defaultPartSize = 1 << 30

// FullPrefix is where a full backup lives (DESIGN 8).
func FullPrefix(env api.Env, host, id string) string {
	return fmt.Sprintf("backups/%s/%s/postgresql/full/%s/", env, host, id)
}

// NewBackupID returns 20261208T030000Z-<6 hex>.
func NewBackupID(t time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return t.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b)
}

func (h Backup) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h Backup) stores() *bstore.Opener {
	if h.Stores != nil {
		return h.Stores
	}
	return &bstore.Opener{Default: h.Bucket}
}

func parseBackup(j api.Job) (api.BackupParams, error) {
	var p api.BackupParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, fmt.Errorf("params: %w", err)
		}
	}
	if err := checkParams(p); err != nil {
		return p, err
	}
	return p, p.CheckManual()
}

func checkParams(p api.BackupParams) error {
	if err := p.CheckMethod(); err != nil {
		return err
	}
	if p.Level == api.LevelIncremental {
		return errors.New("PostgreSQL backups are full: no incremental backups (docs/postgresql.md 1)")
	}
	if p.Inconsistent {
		return errors.New("inconsistent: PostgreSQL backups are always consistent")
	}
	return p.CheckLocation()
}

func (h Backup) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := parseBackup(j)
	if err != nil {
		return err
	}
	if !h.Managed() {
		return fmt.Errorf("PostgreSQL is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	_, _, err = h.stores().Targets(ctx, p)
	return err
}

func (h Backup) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := parseBackup(j)
	if err != nil {
		return nil, err
	}
	m, err := h.Do(ctx, p, j.ID, prog)
	if err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

func (h Backup) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// Do takes a full backup and records it (ok or failed) on the controller.
func (h Backup) Do(ctx context.Context, p api.BackupParams, jobID string, prog jobrunner.Progress) (api.Manifest, error) {
	id := NewBackupID(h.now())
	m := api.Manifest{BackupID: id, Env: h.Env, Hostname: h.Host, Engine: api.EnginePostgreSQL, StartedAt: h.now().UTC(),
		Prefix: FullPrefix(h.Env, h.Host, id), Consistent: true, Compression: "zstd", Checksum: true}
	p.Labels(&m, jobID)
	warn, err := h.do(ctx, p, &m, prog)
	if h.Record != nil {
		b := api.Backup{ID: id, Status: api.BackupOK, JobID: jobID, Manifest: m}
		if err != nil {
			b.Status, b.Message = api.BackupFailed, err.Error()
		} else if warn != nil {
			b.Message = warn.Error()
		}
		h.Record(b)
	}
	if err == nil {
		h.prune(ctx, p, m)
	}
	return m, err
}

func (h Backup) prune(ctx context.Context, p api.BackupParams, m api.Manifest) {
	if !m.HasLive(api.LocationLocal) {
		return
	}
	local, err := h.stores().Local(p.LocalPathOf())
	if err == nil {
		rec := h.RecordCopy
		if rec == nil {
			rec = h.Record
		}
		var res bstore.PruneResult
		res, err = bstore.Prune(ctx, local, h.Env, h.Host, api.EnginePostgreSQL, p.LocalKeep, p.LocalMaxBytes(), h.now(), rec)
		if err == nil && res.Over && h.Log != nil {
			h.Log.Warn("local backups over local_max_gb: only the newest backups left", "dir", p.LocalPathOf(), "bytes", res.Left)
		}
	}
	if err != nil && h.Log != nil {
		h.Log.Warn("pruning local backups", "dir", p.LocalPathOf(), "err", err)
	}
}

func (h Backup) do(ctx context.Context, p api.BackupParams, m *api.Manifest, prog jobrunner.Progress) (warn, err error) {
	if err := checkParams(p); err != nil {
		return nil, err
	}
	if !h.Managed() {
		return nil, fmt.Errorf("PostgreSQL is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	primary, mirror, err := h.stores().Targets(ctx, p)
	if err != nil {
		return nil, err
	}
	m.Copies = []api.ManifestCopy{primary.Copy}
	if primary.Copy.Location == api.LocationS3 {
		m.Bucket = primary.Copy.Bucket
	}
	opts, err := h.Settings()
	if err != nil {
		return nil, err
	}
	if srv, err := h.Pkg.Installed(ctx, ServerPackage); err == nil && srv != nil {
		m.EngineVersion, m.ToolVersion = srv.EVR(), srv.EVR()
	}
	info, err := h.psql(ctx, opts["port"], "postgres",
		"SELECT current_setting('server_version'), (SELECT sum(pg_database_size(oid)) FROM pg_database)::bigint, "+
			"(SELECT count(*) FROM pg_tablespace WHERE spcname NOT IN ('pg_default', 'pg_global'))")
	if err != nil {
		return nil, err
	}
	f := strings.Split(info, "|")
	if len(f) != 3 {
		return nil, fmt.Errorf("unexpected answer %q", info)
	}
	m.ServerVersion = f[0]
	m.DataBytes, _ = strconv.ParseInt(f[1], 10, 64)

	if p.Method == api.MethodPhysical {
		if f[2] != "0" {
			return nil, errors.New("the server has tablespaces outside the data directory: physical backups support the default tablespace only")
		}
		err = h.physical(ctx, p, m, opts, primary.Store, prog)
	} else {
		err = h.logical(ctx, m, opts, primary.Store, prog)
	}
	if err != nil {
		return nil, err
	}
	m.FinishedAt = h.now().UTC()
	if h.Config != nil {
		m.ConfigSHA256, m.ConfigKey = h.Config(ctx)
	}
	if h.ConfSet != nil {
		m.ConfSet = h.ConfSet(ctx)
	}
	if mirror != nil {
		prog("copying the backup to "+mirror.Copy.Name(), 0.95)
	}
	if err := bstore.Finish(ctx, m, primary, mirror); err != nil {
		if m.Copies == nil {
			return nil, err
		}
		warn = err
	}
	prog(fmt.Sprintf("backup %s: %d object(s), %s stored (%s)", m.BackupID, m.Objects, humanBytes(m.StoredBytes), m.LocationOf()), 1)
	return warn, nil
}

// startRE is pg_basebackup -v's start point line.
var startRE = regexp.MustCompile(`write-ahead log start point: ([0-9A-F]+/[0-9A-F]+) on timeline (\d+)`)

// physical streams pg_basebackup's tar (with the WAL it needs, -X fetch) in parts.
func (h Backup) physical(ctx context.Context, p api.BackupParams, m *api.Manifest, opts map[string]string, st *s3store.Store, prog jobrunner.Progress) error {
	m.Method, m.Tool = api.MethodPhysical, "pg_basebackup"
	if m.Level == "" {
		m.Level = api.LevelFull
	}
	var err error
	if m.Position.SystemID, err = h.SystemID(ctx, opts["data_directory"]); err != nil {
		return err
	}
	prog(fmt.Sprintf("pg_basebackup of %s to %s%sdata/", humanBytes(m.DataBytes), st, m.Prefix), 0.1)
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(dctx, h.bin("pg_basebackup"), "-D", "-", "-F", "t", "-X", "fetch", "--checkpoint=fast",
		"--compress=client-zstd:3", "--no-manifest", "-v", "--label=dba-agent "+m.BackupID, "-w")
	cmd.Env = h.env(opts["port"])
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	size := h.PartSize
	if size <= 0 {
		size = defaultPartSize
	}
	parts, upErr := bstore.PutParts(dctx, st, m.Prefix+"data/", ".tar.zst", out, size)
	if upErr != nil {
		cancel()
		_, _ = io.Copy(io.Discard, out)
	}
	if err := cmd.Wait(); err != nil {
		return fmt.Errorf("pg_basebackup: %v\n%s", err, lastLines(stderr.String(), 20))
	}
	if upErr != nil {
		return upErr
	}
	sm := startRE.FindStringSubmatch(stderr.String())
	if sm == nil {
		return fmt.Errorf("pg_basebackup did not report its start point:\n%s", lastLines(stderr.String(), 10))
	}
	name, err := h.psql(ctx, opts["port"], "postgres", "SELECT pg_walfile_name("+literal(sm[1])+"::pg_lsn)")
	if err != nil {
		return err
	}
	tl, _ := strconv.ParseUint(sm[2], 10, 32)
	if !pgwal.IsSegment(name) {
		return fmt.Errorf("pg_walfile_name(%s) = %q", sm[1], name)
	}
	m.Position.WALFile = fmt.Sprintf("%08X", tl) + name[8:]
	m.Position.WALLSN = sm[1]
	m.Parts = parts
	m.Objects = len(parts)
	for _, pt := range parts {
		m.StoredBytes += pt.Size
	}
	return nil
}

// DumpKey is the object of a database's dump: names may hold any character.
func DumpKey(prefix, db string) string { return prefix + "data/db/" + url.PathEscape(db) + "/" }

// logical dumps the globals and every database that accepts connections.
func (h Backup) logical(ctx context.Context, m *api.Manifest, opts map[string]string, st *s3store.Store, prog jobrunner.Progress) error {
	m.Method, m.Tool = api.MethodLogical, "pg_dump"
	list, err := h.psql(ctx, opts["port"], "postgres",
		"SELECT datname FROM pg_database WHERE datallowconn AND NOT datistemplate ORDER BY datname")
	if err != nil {
		return err
	}
	dbs := strings.Split(list, "\n")
	prog(fmt.Sprintf("pg_dumpall -g to %s%sdata/", st, m.Prefix), 0.05)
	globals, err := h.stream(ctx, opts["port"], st, m.Prefix+"data/globals/", ".sql", []string{h.bin("pg_dumpall"), "-g", "-w"})
	if err != nil {
		return err
	}
	m.Parts = globals
	for i, db := range dbs {
		if db == "" {
			continue
		}
		prog(fmt.Sprintf("pg_dump %s (%d/%d)", db, i+1, len(dbs)), 0.1+0.8*float64(i)/float64(len(dbs)))
		parts, err := h.stream(ctx, opts["port"], st, DumpKey(m.Prefix, db), ".dump",
			[]string{h.bin("pg_dump"), "-F", "c", "-Z", "zstd:3", "-w", "-d", db})
		if err != nil {
			return fmt.Errorf("database %s: %w", db, err)
		}
		d := api.ManifestDB{Name: db, Parts: parts}
		for _, pt := range parts {
			d.Size += pt.Size
		}
		m.Databases = append(m.Databases, d)
	}
	for _, pt := range m.Parts {
		m.StoredBytes += pt.Size
	}
	m.Objects = len(m.Parts)
	for _, d := range m.Databases {
		m.Objects += len(d.Parts)
		m.StoredBytes += d.Size
	}
	return nil
}

// stream runs a dump command as dba_agent and uploads its standard output in parts.
func (h Backup) stream(ctx context.Context, port string, st *s3store.Store, prefix, ext string, argv []string) ([]api.ManifestPart, error) {
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(dctx, argv[0], argv[1:]...)
	cmd.Env = h.env(port)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	size := h.PartSize
	if size <= 0 {
		size = defaultPartSize
	}
	parts, upErr := bstore.PutParts(dctx, st, prefix, ext, out, size)
	if upErr != nil {
		cancel()
		_, _ = io.Copy(io.Discard, out)
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("%s: %v\n%s", argv[0], err, lastLines(stderr.String(), 20))
	}
	return parts, upErr
}

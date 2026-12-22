package mongodb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/oplog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Backup streams `mongodump --archive --gzip --oplog` to S3 in parts (no local staging,
// DESIGN 7.8) and uploads manifest.json last. The same code runs for backup jobs and for the
// agent's own schedule (D5).
type Backup struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	// Stores opens named storages and local directories; nil: the bucket only.
	Stores *bstore.Opener
	Env    api.Env
	Host   string
	// Record sends the backup record to the controller (through the agent's outbox).
	Record func(b api.Backup)
	// RecordCopy reports a backup whose copies changed (pruned locally); nil: Record.
	RecordCopy func(b api.Backup)
	// Config checks the configuration file and returns its copy (DESIGN 8.2); nil: not recorded.
	Config func(ctx context.Context) (sha256, key string)
	// ConfSet returns the copies of the engine's and its exporter's conf files (docs/conf-backup-redesign.md
	// 4.3); nil: not recorded.
	ConfSet func(ctx context.Context) []api.ConfRef
	Now     func() time.Time
	// PartSize splits the archive (default 10 GiB, DESIGN 8: one S3 upload stays far below
	// the 10000-part limit).
	PartSize int64
	Log      *slog.Logger
}

const (
	toolPackage     = "mongodb-tools"
	defaultPartSize = 10 << 30
)

// FullPrefix is where a full backup lives (DESIGN 8).
func FullPrefix(env api.Env, host, id string) string {
	return fmt.Sprintf("backups/%s/%s/mongodb/full/%s/", env, host, id)
}

// NewBackupID returns 20261208T030000Z-<6 hex>.
func NewBackupID(t time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return t.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b)
}

func parseBackup(j api.Job) (api.BackupParams, error) {
	var p api.BackupParams
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return p, fmt.Errorf("params: %w", err)
		}
	}
	if p.Threads < 0 || p.Threads > 64 {
		return p, errors.New("params.threads must be 1..64")
	}
	if p.Inconsistent {
		return p, errors.New("inconsistent is for MySQL: mongodump --oplog is always consistent")
	}
	if p.Method == api.MethodPhysical {
		return p, errors.New("MongoDB backups are logical (mongodump) in this version")
	}
	if err := p.CheckMethod(); err != nil {
		return p, err
	}
	// a job is a manual backup, whatever an older controller sent: never incremental
	return p, p.CheckManual()
}

func (h Backup) check() error {
	if !h.Managed() {
		return fmt.Errorf("MongoDB is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	return nil
}

func (h Backup) stores() *bstore.Opener {
	if h.Stores != nil {
		return h.Stores
	}
	return &bstore.Opener{Default: h.Bucket}
}

func (h Backup) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := parseBackup(j)
	if err != nil {
		return err
	}
	if err := h.check(); err != nil {
		return err
	}
	if err := h.needBackupTool(ctx); err != nil {
		return err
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

func (h Backup) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// Do takes a full backup and records it (ok or failed) on the controller.
func (h Backup) Do(ctx context.Context, p api.BackupParams, jobID string, prog jobrunner.Progress) (api.Manifest, error) {
	id := NewBackupID(h.now())
	m := api.Manifest{BackupID: id, Env: h.Env, Hostname: h.Host, Engine: api.EngineMongoDB, Tool: "mongodump",
		StartedAt: h.now().UTC(), Prefix: FullPrefix(h.Env, h.Host, id), Consistent: true, Compression: "gzip", Checksum: true}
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
	if err == nil && m.HasLive(api.LocationLocal) {
		local, lerr := h.stores().Local(p.LocalPathOf())
		if lerr == nil {
			rec := h.RecordCopy
			if rec == nil {
				rec = h.Record
			}
			var res bstore.PruneResult
			res, lerr = bstore.Prune(ctx, local, h.Env, h.Host, api.EngineMongoDB, p.LocalKeep, p.LocalMaxBytes(), h.now(), rec)
			if lerr == nil && res.Over && h.Log != nil {
				h.Log.Warn("local backups over local_max_gb: only the newest chain and manual backups left", "dir", p.LocalPathOf(),
					"bytes", res.Left, "local_max_gb", p.LocalMaxGB)
			}
		}
		if lerr != nil && h.Log != nil {
			h.Log.Warn("pruning local backups", "dir", p.LocalPathOf(), "err", lerr)
		}
	}
	return m, err
}

// do takes the backup. warn is a backup taken but not copied to S3 (both).
func (h Backup) do(ctx context.Context, p api.BackupParams, m *api.Manifest, prog jobrunner.Progress) (warn, err error) {
	if err := h.check(); err != nil {
		return nil, err
	}
	if err := h.needBackupTool(ctx); err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := p.CheckLocation(); err != nil {
		return nil, err
	}
	primary, mirror, err := h.stores().Targets(ctx, p)
	if err != nil {
		return nil, err
	}
	m.Copies = []api.ManifestCopy{primary.Copy}
	if primary.Copy.Location == api.LocationS3 {
		m.Bucket = primary.Copy.Bucket
	}
	bucket := primary.Store
	srv, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || srv == nil {
		return nil, fmt.Errorf("mongodb package: %v", err)
	}
	tool, err := h.Pkg.Installed(ctx, toolPackage)
	if err != nil || tool == nil {
		return nil, fmt.Errorf("%s is not installed (D15)", toolPackage)
	}
	m.EngineVersion, m.ToolVersion = srv.EVR(), tool.EVR()

	cl, c, err := h.admin()
	if err != nil {
		return nil, err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	if m.ServerVersion, err = serverVersion(ctx, cl); err != nil {
		return nil, fmt.Errorf("connecting as %s: %w", userAdmin, err)
	}
	if m.Position.ReplicaSetID, err = replicaSetID(ctx, cl); err != nil {
		return nil, err
	}
	first, last, err := oplogBounds(ctx, cl)
	if err != nil {
		return nil, err
	}
	// PITR replays the shipped oplog from the last entry before the dump: the dump's own
	// oplog section and the shipped chunks overlap, and oplog entries are idempotent
	m.Position.OplogTS = last.String()
	if m.DataBytes, err = sizeOnDisk(ctx, cl); err != nil {
		return nil, err
	}
	window := last.Time().Sub(first.Time())
	threads := p.Threads
	if threads == 0 {
		threads = 4
	}
	prog(fmt.Sprintf("dumping %s (oplog window %s) to %s%sdata/ (%d collections in parallel)",
		humanBytes(m.DataBytes), window.Round(time.Second), bucket, m.Prefix, threads), 0.1)

	sec, err := loadSecrets(h.Paths.Secrets)
	if err != nil {
		return nil, err
	}
	cfg, err := h.toolConfig(sec.Backup.Password)
	if err != nil {
		return nil, err
	}
	defer os.Remove(cfg)
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	args := append(toolArgs(c.Port, sec.Backup.User, cfg), "--archive", "--gzip", "--oplog",
		"--numParallelCollections="+strconv.Itoa(threads))
	cmd := exec.CommandContext(dctx, filepath.Join(h.Paths.ToolsBin, "mongodump"), args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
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
	parts, upErr := bstore.PutParts(dctx, bucket, m.Prefix+"data/", ".archive.gz", out, size)
	if upErr != nil {
		cancel() // mongodump would block on a full pipe
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		return nil, fmt.Errorf("mongodump: %v\n%s", waitErr, lastLines(redact(stderr.String(), sec.Backup.Password), 20))
	}
	if upErr != nil {
		return nil, upErr
	}
	m.Parts = parts
	m.Objects = len(parts)
	for _, pt := range parts {
		m.StoredBytes += pt.Size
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
	prog(fmt.Sprintf("backup %s: %d part(s), %s stored (%s)", m.BackupID, m.Objects, humanBytes(m.StoredBytes), m.LocationOf()), 1)
	return warn, nil
}

// oplogBounds returns the timestamps of the oldest and newest oplog entries.
func oplogBounds(ctx context.Context, cl *mongo.Client) (first, last oplog.Timestamp, err error) {
	coll := cl.Database("local").Collection("oplog.rs")
	one := func(dir int) (oplog.Timestamp, error) {
		var e struct {
			TS bson.Timestamp `bson:"ts"`
		}
		o := options.FindOne().SetSort(bson.D{{Key: "$natural", Value: dir}}).SetProjection(bson.D{{Key: "ts", Value: 1}})
		if err := coll.FindOne(ctx, bson.D{}, o).Decode(&e); err != nil {
			return oplog.Timestamp{}, fmt.Errorf("local.oplog.rs: %w", err)
		}
		return oplog.Timestamp{T: e.TS.T, I: e.TS.I}, nil
	}
	if first, err = one(1); err != nil {
		return
	}
	last, err = one(-1)
	return
}

// sizeOnDisk is the storage size of all databases: what a restore needs on disk at least.
func sizeOnDisk(ctx context.Context, cl *mongo.Client) (int64, error) {
	var r struct {
		TotalSize float64 `bson:"totalSize"`
	}
	err := run(ctx, cl, "admin", bsonCmd("listDatabases"), &r)
	return int64(r.TotalSize), err
}

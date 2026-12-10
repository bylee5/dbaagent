package mongodb

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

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
	Env    api.Env
	Host   string
	// Record sends the backup record to the controller (through the agent's outbox).
	Record func(b api.Backup)
	// Config checks the configuration file and returns its copy (DESIGN 8.2); nil: not recorded.
	Config func(ctx context.Context) (sha256, key string)
	Now    func() time.Time
	// PartSize splits the archive (default 10 GiB, DESIGN 8: one S3 upload stays far below
	// the 10000-part limit).
	PartSize int64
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
	return p, nil
}

func (h Backup) check() error {
	if !h.Managed() {
		return fmt.Errorf("MongoDB is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	return nil
}

func (h Backup) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if _, err := parseBackup(j); err != nil {
		return err
	}
	if err := h.check(); err != nil {
		return err
	}
	_, err := h.Bucket(ctx)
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
	err := h.do(ctx, p, &m, prog)
	if h.Record != nil {
		b := api.Backup{ID: id, Status: api.BackupOK, JobID: jobID, Manifest: m}
		if err != nil {
			b.Status, b.Message = api.BackupFailed, err.Error()
		}
		h.Record(b)
	}
	return m, err
}

func (h Backup) do(ctx context.Context, p api.BackupParams, m *api.Manifest, prog jobrunner.Progress) error {
	if err := h.check(); err != nil {
		return err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	bucket, err := h.Bucket(ctx)
	if err != nil {
		return err
	}
	m.Bucket = bucket.Bucket
	srv, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || srv == nil {
		return fmt.Errorf("mongodb package: %v", err)
	}
	tool, err := h.Pkg.Installed(ctx, toolPackage)
	if err != nil || tool == nil {
		return fmt.Errorf("%s is not installed (D15)", toolPackage)
	}
	m.EngineVersion, m.ToolVersion = srv.EVR(), tool.EVR()

	cl, c, err := h.admin()
	if err != nil {
		return err
	}
	defer cl.Disconnect(context.WithoutCancel(ctx))
	if m.ServerVersion, err = serverVersion(ctx, cl); err != nil {
		return fmt.Errorf("connecting as %s: %w", userAdmin, err)
	}
	if m.Position.ReplicaSetID, err = replicaSetID(ctx, cl); err != nil {
		return err
	}
	first, last, err := oplogBounds(ctx, cl)
	if err != nil {
		return err
	}
	// PITR replays the shipped oplog from the last entry before the dump: the dump's own
	// oplog section and the shipped chunks overlap, and oplog entries are idempotent
	m.Position.OplogTS = last.String()
	if m.DataBytes, err = sizeOnDisk(ctx, cl); err != nil {
		return err
	}
	window := last.Time().Sub(first.Time())
	threads := p.Threads
	if threads == 0 {
		threads = 4
	}
	prog(fmt.Sprintf("dumping %s (oplog window %s) to s3://%s/%sdata/ (%d collections in parallel)",
		humanBytes(m.DataBytes), window.Round(time.Second), bucket.Bucket, m.Prefix, threads), 0.1)

	sec, err := loadSecrets(h.Paths.Secrets)
	if err != nil {
		return err
	}
	cfg, err := h.toolConfig(sec.Backup.Password)
	if err != nil {
		return err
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
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	size := h.PartSize
	if size <= 0 {
		size = defaultPartSize
	}
	parts, upErr := uploadParts(dctx, bucket, m.Prefix+"data/", out, size)
	if upErr != nil {
		cancel() // mongodump would block on a full pipe
	}
	waitErr := cmd.Wait()
	if waitErr != nil {
		return fmt.Errorf("mongodump: %v\n%s", waitErr, lastLines(redact(stderr.String(), sec.Backup.Password), 20))
	}
	if upErr != nil {
		return upErr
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
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := bucket.PutBytes(ctx, m.Prefix+"manifest.json", b); err != nil {
		return err
	}
	prog(fmt.Sprintf("backup %s: %d part(s), %s stored", m.BackupID, m.Objects, humanBytes(m.StoredBytes)), 1)
	return nil
}

// uploadParts splits r into objects of at most size bytes (part-000000.archive.gz, ...) and
// returns them with their sha256.
func uploadParts(ctx context.Context, bucket *s3store.Store, prefix string, r io.Reader, size int64) ([]api.ManifestPart, error) {
	br := bufio.NewReaderSize(r, 1<<20)
	var parts []api.ManifestPart
	for i := 0; ; i++ {
		if _, err := br.Peek(1); err == io.EOF {
			if i == 0 {
				return nil, errors.New("mongodump wrote nothing")
			}
			return parts, nil
		} else if err != nil {
			return parts, err
		}
		key := fmt.Sprintf("%spart-%06d.archive.gz", prefix, i)
		sum := sha256.New()
		var n countWriter
		if err := bucket.Put(ctx, key, io.TeeReader(io.LimitReader(br, size), io.MultiWriter(sum, &n))); err != nil {
			return parts, err
		}
		parts = append(parts, api.ManifestPart{Key: key, Size: int64(n), SHA256: hex.EncodeToString(sum.Sum(nil))})
	}
}

type countWriter int64

func (c *countWriter) Write(p []byte) (int, error) { *c += countWriter(len(p)); return len(p), nil }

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

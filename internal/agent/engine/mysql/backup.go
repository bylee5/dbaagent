package mysql

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Backup dumps the server with MySQL Shell straight to S3 (DESIGN 7.4, option A: no local
// staging) or to a local directory, and writes manifest.json last; "both" copies the local
// backup to S3 afterwards (docs/backup-redesign.md 8). Physical backups use XtraBackup
// (xtrabackup.go). The same code runs for backup jobs and for the agent's own schedule (D5).
type Backup struct {
	*Engine
	// Bucket opens the backup bucket; it fails when none is configured.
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
	// ShellHome is MYSQLSH_USER_CONFIG_HOME (mysqlsh writes its log and history there).
	ShellHome string
	Now       func() time.Time
	// PartSize splits a physical backup's stream (default 10 GiB).
	PartSize int64
	Log      *slog.Logger
}

// toolPackage is the MySQL Shell package (pkg_compat rule mysql * → mysqlsh/mysql-shell).
const toolPackage = "mysql-shell"

// FullPrefix is where a full backup lives (DESIGN 8).
func FullPrefix(env api.Env, host, id string) string {
	return fmt.Sprintf("backups/%s/%s/mysql/full/%s/", env, host, id)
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
	if err := p.CheckMethod(); err != nil {
		return p, err
	}
	// a job is a manual backup, whatever an older controller sent: never incremental
	return p, p.CheckManual()
}

func (h Backup) check(p api.BackupParams) error {
	if p.Inconsistent && h.Env == api.EnvProd {
		return errors.New("inconsistent dumps are not allowed in prod: no PITR and no cross-table consistency (DESIGN 7.4)")
	}
	if !h.managed() {
		return fmt.Errorf("MySQL is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	return p.CheckLocation()
}

func (h Backup) recordCopy() func(api.Backup) {
	if h.RecordCopy != nil {
		return h.RecordCopy
	}
	return h.Record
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
	if err := h.check(p); err != nil {
		return err
	}
	if p.Method == api.MethodPhysical {
		if err := h.needXtraBackup(ctx); err != nil {
			return err
		}
	} else if err := h.needBackupTool(ctx); err != nil {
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

// Do takes a full backup and records it (ok or failed) on the controller.
func (h Backup) Do(ctx context.Context, p api.BackupParams, jobID string, prog jobrunner.Progress) (api.Manifest, error) {
	now := time.Now
	if h.Now != nil {
		now = h.Now
	}
	id := NewBackupID(now())
	m := api.Manifest{BackupID: id, Env: h.Env, Hostname: h.Host, Engine: api.EngineMySQL, Tool: "mysqlsh",
		StartedAt: now().UTC(), Prefix: FullPrefix(h.Env, h.Host, id), Consistent: !p.Inconsistent,
		Compression: "zstd", Checksum: true}
	p.Labels(&m, jobID)
	var err, warn error
	if p.Method == api.MethodPhysical {
		warn, err = h.doPhysical(ctx, p, &m, prog)
	} else {
		warn, err = h.do(ctx, p, &m, prog)
	}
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

// prune keeps the newest local_keep full backups (and their incrementals) in the local
// directory after a backup that went there, and the engine's backups there under local_max_gb.
func (h Backup) prune(ctx context.Context, p api.BackupParams, m api.Manifest) {
	if !m.HasLive(api.LocationLocal) {
		return
	}
	local, err := h.stores().Local(p.LocalPathOf())
	if err == nil {
		now := time.Now
		if h.Now != nil {
			now = h.Now
		}
		var res bstore.PruneResult
		res, err = bstore.Prune(ctx, local, h.Env, h.Host, api.EngineMySQL, p.LocalKeep, p.LocalMaxBytes(), now(), h.recordCopy())
		if err == nil && res.Over && h.Log != nil {
			h.Log.Warn("local backups over local_max_gb: only the newest chain and manual backups left", "dir", p.LocalPathOf(),
				"bytes", res.Left, "local_max_gb", p.LocalMaxGB)
		}
	}
	if err != nil && h.Log != nil {
		h.Log.Warn("pruning local backups", "dir", p.LocalPathOf(), "err", err)
	}
}

// dumpTarget is the path and the S3 options mysqlsh writes a dump to in st.
func dumpTarget(st *s3store.Store, key string) (string, map[string]any) {
	if st.Local() {
		return st.Path(key), map[string]any{}
	}
	o := map[string]any{"s3BucketName": st.Bucket, "s3Region": st.Region}
	if st.Endpoint != "" {
		o["s3EndpointOverride"] = st.Endpoint
	}
	return st.FullKey(key), o
}

// do takes a logical backup. warn is a backup taken but not copied to S3 (both).
func (h Backup) do(ctx context.Context, p api.BackupParams, m *api.Manifest, prog jobrunner.Progress) (warn, err error) {
	if err := h.check(p); err != nil {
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
	primary, mirror, err := h.stores().Targets(ctx, p)
	if err != nil {
		return nil, err
	}
	m.Copies = []api.ManifestCopy{primary.Copy}
	bucket := primary.Store
	if !bucket.Local() {
		m.Bucket = bucket.Bucket
	}

	srv, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || srv == nil {
		return nil, fmt.Errorf("mysql package: %v", err)
	}
	tool, err := h.Pkg.Installed(ctx, toolPackage)
	if err != nil || tool == nil {
		return nil, fmt.Errorf("%s is not installed (D15)", toolPackage)
	}
	// decided locally so that backups run while the controller is down (D5)
	if min := pkgmgr.MinTool(api.CompatRule{}, srv.Version); pkgmgr.Vercmp(tool.Version, min) < 0 {
		return nil, fmt.Errorf("%s %s cannot back up MySQL %s (needs >= %s): update the tool", toolPackage, tool.Version, srv.Version, min)
	}
	m.EngineVersion, m.ToolVersion = srv.EVR(), tool.EVR()

	db, err := h.open()
	if err != nil {
		return nil, err
	}
	err = db.QueryRowContext(ctx, "SELECT VERSION(), @@server_uuid").Scan(&m.ServerVersion, &m.Position.ServerUUID)
	var tables int
	if err == nil {
		tables, err = userTables(ctx, db)
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("connecting as %s: %w", userAgent, err)
	}
	defer db.Close()
	// on a running replica: a still copy without a lock (docs/ha.md 7.4)
	var rd *replicaDump
	if !p.Inconsistent {
		if rd, err = pauseReplica(ctx, db, m.BackupID); err != nil {
			return nil, err
		}
	}
	still, replicaPos := false, rd
	if rd != nil {
		m.ReplicaOf = rd.Source
		prog("replica of "+rd.Source+": SQL thread stopped for the dump", 0.05)
		defer func() {
			if rd == nil {
				return
			}
			if _, ferr := rd.finish(ctx, db); ferr != nil && err == nil {
				err = ferr
			}
		}()
	}

	threads := p.Threads
	if threads == 0 {
		threads = 4
	}
	data := m.Prefix + "data"
	path, opts := dumpTarget(bucket, data)
	for k, v := range map[string]any{"threads": threads, "compression": "zstd", "bytesPerChunk": "256M",
		"consistent": !p.Inconsistent && rd == nil, "checksum": tables > 0, "showProgress": false} {
		opts[k] = v
	}
	if bucket.Local() {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
	}
	prog(fmt.Sprintf("dumping to %s%s (%d threads)", bucket, data, threads), 0.1)
	if err := h.shell(ctx, "util.dumpInstance", path, opts); err != nil {
		return nil, err
	}

	if rd != nil {
		var ferr error
		still, ferr = rd.finish(ctx, db)
		rd = nil
		if ferr != nil {
			return nil, ferr
		}
		prog("SQL thread started again", 0.85)
	}
	prog("reading the dump metadata", 0.9)
	var meta struct {
		BinlogFile     string `json:"binlogFile"`
		BinlogPosition int64  `json:"binlogPosition"`
		GTIDExecuted   string `json:"gtidExecuted"`
		Inconsistent   bool   `json:"gtidExecutedInconsistent"`
	}
	if err := getJSON(ctx, bucket, data+"/@.json", &meta); err != nil {
		return nil, err
	}
	var done struct {
		DataBytes int64 `json:"dataBytes"`
	}
	if err := getJSON(ctx, bucket, data+"/@.done.json", &done); err != nil {
		return nil, fmt.Errorf("the dump did not finish: %w", err)
	}
	m.Position.BinlogFile, m.Position.BinlogPos, m.Position.GTIDExecuted = meta.BinlogFile, meta.BinlogPosition, meta.GTIDExecuted
	if meta.Inconsistent {
		m.Consistent = false
	}
	if replicaPos != nil {
		// the replica's own position, read while its SQL thread stood still
		m.Position.BinlogFile, m.Position.BinlogPos, m.Position.GTIDExecuted = replicaPos.File, replicaPos.Pos, replicaPos.GTID
		m.Consistent = still
	}
	m.DataBytes = done.DataBytes
	objs, err := bucket.List(ctx, data+"/")
	if err != nil {
		return nil, err
	}
	for _, o := range objs {
		m.StoredBytes += o.Size
	}
	m.Objects = len(objs)
	m.FinishedAt = time.Now().UTC()
	if h.Now != nil {
		m.FinishedAt = h.Now().UTC()
	}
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
	prog(fmt.Sprintf("backup %s: %d objects, %s stored (%s)", m.BackupID, m.Objects, humanBytes(m.StoredBytes), m.LocationOf()), 1)
	return warn, nil
}

// userTables counts the base tables outside the system schemas. mysqlsh's dumpInstance fails
// with "Still in progress (LogicError)" when checksum is on and there is no table to checksum
// (no schema, empty schemas or views only), so a dump of such a server goes without checksums.
func userTables(ctx context.Context, db *sql.DB) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM information_schema.tables WHERE table_type = 'BASE TABLE'
		AND table_schema NOT IN ('mysql', 'sys', 'information_schema', 'performance_schema')`).Scan(&n)
	return n, err
}

// dumpChecksum reports whether a dump carries checksums (@.json "checksum"): loadDump refuses
// checksum on a dump without them. Dumps older than the field are taken to have them.
func dumpChecksum(ctx context.Context, st *s3store.Store, data string) bool {
	var meta struct {
		Checksum *bool `json:"checksum"`
	}
	if err := getJSON(ctx, st, data+"/@.json", &meta); err != nil || meta.Checksum == nil {
		return true
	}
	return *meta.Checksum
}

func getJSON(ctx context.Context, b *s3store.Store, key string, v any) error {
	raw, err := b.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

// shell runs one MySQL Shell utility call as dba_agent. The password goes through stdin
// (--passwords-from-stdin), never argv (DESIGN 3.5.1).
// env is added to the environment (it wins over a duplicate).
func (h *Engine) shellAs(ctx context.Context, home, fn, path string, opts map[string]any, env ...string) error {
	c, err := loadClient(h.Paths.Secrets)
	if err != nil {
		return err
	}
	o, _ := json.Marshal(opts)
	p, _ := json.Marshal(path)
	script := fmt.Sprintf("%s(%s, %s)", fn, p, o)
	cmd := exec.CommandContext(ctx, h.Paths.Mysqlsh, "--socket="+c.Socket, "--user="+c.User,
		"--passwords-from-stdin", "--js", "--log-level=4", "-e", script)
	cmd.Stdin = strings.NewReader(c.Password + "\n")
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	if home != "" {
		if err := os.MkdirAll(home, 0o700); err != nil {
			return err
		}
		cmd.Env = append(cmd.Env, "MYSQLSH_USER_CONFIG_HOME="+home)
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("mysqlsh %s: %v\n%s", fn, err, lastLines(redact(string(out), c.Password), 20))
	}
	return nil
}

func (h Backup) shell(ctx context.Context, fn, path string, opts map[string]any) error {
	return h.shellAs(ctx, h.ShellHome, fn, path, opts)
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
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

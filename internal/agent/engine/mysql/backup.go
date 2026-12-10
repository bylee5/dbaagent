package mysql

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Backup dumps the server with MySQL Shell straight to S3 (DESIGN 7.4, option A: no local
// staging) and uploads manifest.json last. The same code runs for backup jobs and for the
// agent's own schedule (D5).
type Backup struct {
	*Engine
	// Bucket opens the backup bucket; it fails when none is configured.
	Bucket func(ctx context.Context) (*s3store.Store, error)
	Env    api.Env
	Host   string
	// Record sends the backup record to the controller (through the agent's outbox).
	Record func(b api.Backup)
	// Config checks the configuration file and returns its copy (DESIGN 8.2); nil: not recorded.
	Config func(ctx context.Context) (sha256, key string)
	// ShellHome is MYSQLSH_USER_CONFIG_HOME (mysqlsh writes its log and history there).
	ShellHome string
	Now       func() time.Time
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
	return p, nil
}

func (h Backup) check(p api.BackupParams) error {
	if p.Inconsistent && h.Env == api.EnvProd {
		return errors.New("inconsistent dumps are not allowed in prod: no PITR and no cross-table consistency (DESIGN 7.4)")
	}
	if !h.managed() {
		return fmt.Errorf("MySQL is not managed by the agent (%s is missing)", h.Paths.Secrets)
	}
	return nil
}

func (h Backup) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := parseBackup(j)
	if err != nil {
		return err
	}
	if err := h.check(p); err != nil {
		return err
	}
	_, err = h.Bucket(ctx)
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
	if err := h.check(p); err != nil {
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
		return fmt.Errorf("mysql package: %v", err)
	}
	tool, err := h.Pkg.Installed(ctx, toolPackage)
	if err != nil || tool == nil {
		return fmt.Errorf("%s is not installed (D15)", toolPackage)
	}
	// decided locally so that backups run while the controller is down (D5)
	if min := pkgmgr.MinTool(api.CompatRule{}, srv.Version); pkgmgr.Vercmp(tool.Version, min) < 0 {
		return fmt.Errorf("%s %s cannot back up MySQL %s (needs >= %s): update the tool", toolPackage, tool.Version, srv.Version, min)
	}
	m.EngineVersion, m.ToolVersion = srv.EVR(), tool.EVR()

	db, err := h.open()
	if err != nil {
		return err
	}
	err = db.QueryRowContext(ctx, "SELECT VERSION(), @@server_uuid").Scan(&m.ServerVersion, &m.Position.ServerUUID)
	db.Close()
	if err != nil {
		return fmt.Errorf("connecting as %s: %w", userAgent, err)
	}

	threads := p.Threads
	if threads == 0 {
		threads = 4
	}
	opts := map[string]any{
		"s3BucketName": bucket.Bucket, "s3Region": bucket.Region,
		"threads": threads, "compression": "zstd", "bytesPerChunk": "256M",
		"consistent": !p.Inconsistent, "checksum": true, "showProgress": false,
	}
	if bucket.Endpoint != "" {
		opts["s3EndpointOverride"] = bucket.Endpoint
	}
	data := m.Prefix + "data"
	prog(fmt.Sprintf("dumping to s3://%s/%s (%d threads)", bucket.Bucket, data, threads), 0.1)
	if err := h.shell(ctx, "util.dumpInstance", data, opts); err != nil {
		return err
	}

	prog("reading the dump metadata", 0.9)
	var meta struct {
		BinlogFile     string `json:"binlogFile"`
		BinlogPosition int64  `json:"binlogPosition"`
		GTIDExecuted   string `json:"gtidExecuted"`
		Inconsistent   bool   `json:"gtidExecutedInconsistent"`
	}
	if err := getJSON(ctx, bucket, data+"/@.json", &meta); err != nil {
		return err
	}
	var done struct {
		DataBytes int64 `json:"dataBytes"`
	}
	if err := getJSON(ctx, bucket, data+"/@.done.json", &done); err != nil {
		return fmt.Errorf("the dump did not finish: %w", err)
	}
	m.Position.BinlogFile, m.Position.BinlogPos, m.Position.GTIDExecuted = meta.BinlogFile, meta.BinlogPosition, meta.GTIDExecuted
	if meta.Inconsistent {
		m.Consistent = false
	}
	m.DataBytes = done.DataBytes
	objs, err := bucket.List(ctx, data+"/")
	if err != nil {
		return err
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
	b, _ := json.MarshalIndent(m, "", "  ")
	if err := bucket.PutBytes(ctx, m.Prefix+"manifest.json", b); err != nil {
		return err
	}
	prog(fmt.Sprintf("backup %s: %d objects, %s stored", m.BackupID, m.Objects, humanBytes(m.StoredBytes)), 1)
	return nil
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

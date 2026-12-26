package mssql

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
	"path/filepath"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Backup takes BACKUP DATABASE of every online database into the staging directory, uploads
// each file to the backup's stores and writes manifest.json last (docs/windows-mssql.md 5.2).
// The same code runs for backup jobs (manual, COPY_ONLY) and the agent's schedule.
type Backup struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	Stores *bstore.Opener
	Env    api.Env
	Host   string
	// Record sends the backup record to the controller (through the agent's outbox).
	Record     func(b api.Backup)
	RecordCopy func(b api.Backup)
	ConfSet    func(ctx context.Context) []api.ConfRef
	Now        func() time.Time
	PartSize   int64
	Log        *slog.Logger
}

// Description marks the backups the agent takes in msdb.dbo.backupset, so the log chain check
// can tell them from other tools' (docs/windows-mssql.md 5.2).
const Description = "dba-agent"

const defaultPartSize = 10 << 30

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
	if p.Method == api.MethodPhysical || p.Inconsistent {
		return p, errors.New("SQL Server backups are BACKUP DATABASE (D21): no method or inconsistent option")
	}
	return p, p.CheckManual()
}

func (h Backup) stores() *bstore.Opener {
	if h.Stores != nil {
		return h.Stores
	}
	return &bstore.Opener{Default: h.Bucket}
}

func (h Backup) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h Backup) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := parseBackup(j)
	if err != nil {
		return err
	}
	if !h.Managed() {
		return fmt.Errorf("SQL Server is not adopted by the agent (%s is missing): run dbactl mssql adopt", h.Secrets)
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
	m := api.Manifest{BackupID: id, Env: h.Env, Hostname: h.Host, Engine: api.EngineMSSQL, Tool: "BACKUP DATABASE",
		StartedAt: h.now().UTC(), Prefix: bstore.Prefix(h.Env, h.Host, api.EngineMSSQL, id), Consistent: true, Checksum: true}
	p.Labels(&m, jobID)
	m.Method = api.MethodNative // D21: SQL Server's own format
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
		if local, lerr := h.stores().Local(p.LocalPathOf()); lerr == nil {
			rec := h.RecordCopy
			if rec == nil {
				rec = h.Record
			}
			if _, lerr = bstore.Prune(ctx, local, h.Env, h.Host, api.EngineMSSQL, p.LocalKeep, p.LocalMaxBytes(), h.now(), rec); lerr != nil && h.Log != nil {
				h.Log.Warn("pruning local backups", "dir", p.LocalPathOf(), "err", lerr)
			}
		}
	}
	return m, err
}

func (h Backup) do(ctx context.Context, p api.BackupParams, m *api.Manifest, prog jobrunner.Progress) (warn, err error) {
	if !h.Managed() {
		return nil, fmt.Errorf("SQL Server is not adopted by the agent (%s is missing)", h.Secrets)
	}
	if h.Lock != nil {
		h.Lock.Lock()
		defer h.Lock.Unlock()
	}
	primary, mirror, err := h.stores().Targets(ctx, p)
	if err != nil {
		return nil, err
	}
	f, err := h.Pick()
	if err != nil {
		return nil, err
	}
	srvDir, localDir, err := h.Staging(f)
	if err != nil {
		return nil, err
	}
	db, err := h.Open(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("connect as %s: %w", Login, err)
	}
	defer db.Close()
	info, err := Info(ctx, db)
	if err != nil {
		return nil, err
	}
	m.ServerVersion, m.EngineVersion, m.ToolVersion = info.Label(), info.Version, info.Version
	compress, err := compressionSupported(ctx, db)
	if err != nil {
		return nil, err
	}
	if compress {
		m.Compression = "native"
	}
	dbs, err := backupTargets(ctx, db)
	if err != nil {
		return nil, err
	}
	if dbs, err = only(dbs, p.Databases); err != nil {
		return nil, err
	}
	if len(dbs) == 0 {
		return nil, errors.New("no online database to back up")
	}
	for _, d := range dbs {
		m.DataBytes += d.SizeMB << 20
	}
	if err := os.MkdirAll(filepath.Join(localDir, m.BackupID), 0o755); err != nil {
		return nil, fmt.Errorf("staging directory %s: %w", localDir, err)
	}
	defer os.RemoveAll(filepath.Join(localDir, m.BackupID))
	size := h.PartSize
	if size <= 0 {
		size = defaultPartSize
	}
	manual := m.Kind == api.BackupManual
	for i, d := range dbs {
		frac := 0.05 + 0.85*float64(i)/float64(len(dbs))
		prog(fmt.Sprintf("BACKUP DATABASE %s (%d MB) [%d/%d]", d.Name, d.SizeMB, i+1, len(dbs)), frac)
		file := d.Name + ".bak"
		srvFile := SrvJoin(srvDir, m.BackupID, file)
		// A manual backup is COPY_ONLY so that it leaves another tool's differential base
		// alone; a database never backed up gets a plain one, which starts its log chain.
		copyOnly := manual && hasFullBackup(ctx, db, d.Name)
		md, err := backupOne(ctx, db, d, srvFile, m.BackupID, compress, copyOnly)
		if err != nil {
			return nil, err
		}
		localFile := filepath.Join(localDir, m.BackupID, file)
		parts, err := putFile(ctx, primary.Store, m.Prefix+"data/"+d.Name+"/", localFile, size)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}
		_ = os.Remove(localFile)
		md.Parts = parts
		for _, pt := range parts {
			m.StoredBytes += pt.Size
		}
		m.Objects += len(parts)
		m.Databases = append(m.Databases, md)
	}
	m.FinishedAt = h.now().UTC()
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
	prog(fmt.Sprintf("backup %s: %d database(s), %s stored (%s)", m.BackupID, len(m.Databases), humanBytes(m.StoredBytes), m.LocationOf()), 1)
	return warn, nil
}

// compressionSupported: Express (EngineEdition 4) has no backup compression.
func compressionSupported(ctx context.Context, db *sql.DB) (bool, error) {
	var ed int
	if err := db.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('EngineEdition') AS int)`).Scan(&ed); err != nil {
		return false, err
	}
	return ed != 4, nil
}

// backupTargets are the online databases but tempdb, with their recovery model.
func backupTargets(ctx context.Context, db *sql.DB) ([]api.InstanceDB, error) {
	all, err := Databases(ctx, db)
	if err != nil {
		return nil, err
	}
	var out []api.InstanceDB
	for _, d := range all {
		if d.State == "ONLINE" {
			out = append(out, d)
		}
	}
	return out, nil
}

// only keeps the named databases (all when names is empty); a name that is not online is an
// error, so a backup before a patch does not quietly leave one out.
func only(dbs []api.InstanceDB, names []string) ([]api.InstanceDB, error) {
	if len(names) == 0 {
		return dbs, nil
	}
	byName := map[string]api.InstanceDB{}
	for _, d := range dbs {
		byName[strings.ToLower(d.Name)] = d
	}
	var out []api.InstanceDB
	for _, n := range names {
		d, ok := byName[strings.ToLower(n)]
		if !ok {
			return nil, fmt.Errorf("database %s is not an online database of this instance", n)
		}
		out = append(out, d)
	}
	return out, nil
}

// hasFullBackup reports whether the database has a log chain base (a full backup since
// FULL recovery started); on doubt it says yes, which keeps a manual backup COPY_ONLY.
func hasFullBackup(ctx context.Context, db *sql.DB, name string) bool {
	var base sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT CAST(last_log_backup_lsn AS varchar(32)) FROM sys.database_recovery_status WHERE database_id = DB_ID(@p1)`, name).Scan(&base); err != nil {
		return true
	}
	return base.Valid
}

// backupOne runs BACKUP DATABASE and reads the backup's LSNs back from msdb.
func backupOne(ctx context.Context, db *sql.DB, d api.InstanceDB, srvFile, id string, compress, copyOnly bool) (api.ManifestDB, error) {
	md := api.ManifestDB{Name: d.Name, Recovery: d.Recovery, CopyOnly: copyOnly}
	opts := []string{"CHECKSUM", "INIT", "FORMAT", "STATS = 10", "DESCRIPTION = " + quoteString(Description+":full:"+id),
		"NAME = " + quoteString(d.Name+" "+id)}
	if compress {
		opts = append(opts, "COMPRESSION")
	}
	if copyOnly {
		opts = append(opts, "COPY_ONLY")
	}
	stmt := "BACKUP DATABASE " + quoteName(d.Name) + " TO DISK = " + quoteString(srvFile) + " WITH " + strings.Join(opts, ", ")
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return md, fmt.Errorf("BACKUP DATABASE %s: %w", d.Name, err)
	}
	err := db.QueryRowContext(ctx, `SELECT TOP 1 CAST(first_lsn AS varchar(32)), CAST(last_lsn AS varchar(32)),
		CAST(checkpoint_lsn AS varchar(32)), CAST(ISNULL(database_backup_lsn, 0) AS varchar(32)), CAST(backup_size AS bigint)
		FROM msdb.dbo.backupset WHERE database_name = @p1 AND type = 'D' AND description = @p2
		ORDER BY backup_finish_date DESC`, d.Name, Description+":full:"+id).
		Scan(&md.FirstLSN, &md.LastLSN, &md.CheckpointLSN, &md.DatabaseBackupLSN, &md.Size)
	if err != nil {
		return md, fmt.Errorf("%s: reading msdb.dbo.backupset: %w", d.Name, err)
	}
	md.Files, err = dbFiles(ctx, db, d.Name)
	return md, err
}

// dbFiles lists a database's files.
func dbFiles(ctx context.Context, db *sql.DB, name string) ([]api.MSSQLFile, error) {
	rows, err := db.QueryContext(ctx, `SELECT f.name, f.physical_name, f.type_desc FROM sys.master_files f
		WHERE f.database_id = DB_ID(@p1) ORDER BY f.file_id`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []api.MSSQLFile
	for rows.Next() {
		var x api.MSSQLFile
		if err := rows.Scan(&x.Logical, &x.Physical, &x.Type); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// putFile uploads a local file in parts.
func putFile(ctx context.Context, st *s3store.Store, prefix, path string, size int64) ([]api.ManifestPart, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("reading the backup file (is %s the directory SQL Server wrote to?): %w", filepath.Dir(path), err)
	}
	defer f.Close()
	return bstore.PutParts(ctx, st, prefix, ".bak", f, size)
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

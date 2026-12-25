package mssql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/mssqllog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Restore restores SQL Server databases from a backup, to a point in time with the shipped log
// backups (docs/windows-mssql.md 5.3):
//   - new-host: the databases under their names; none of them may exist on the target
//   - in-place: the existing databases are renamed aside (<db>_before_restore_<time>) first
//   - rename:   next to the originals as <db>_restored_<time>
//
// Include picks databases (default every user database of the backup). The system databases
// (master, msdb, model) are never restored.
type Restore struct {
	*Engine
	Bucket func(ctx context.Context) (*s3store.Store, error)
	Stores *bstore.Opener
	// Source reads another env's backups through the controller (DESIGN 3.4); nil: own env only.
	Source func(ctx context.Context, jobID string) (*s3store.Store, []string, func(), error)
	Env    api.Env
	Host   string
	Ship   interface {
		Flush(ctx context.Context) error
		Pause() func()
	}
	Now func() time.Time
}

var (
	backupIDRE = regexp.MustCompile(`^\d{8}T\d{6}Z-[0-9a-f]{6}$`)
	hostRE     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$`)
)

// SystemDBs are never restored.
var SystemDBs = map[string]bool{"master": true, "msdb": true, "model": true, "tempdb": true}

// OldSuffix marks a database an in-place restore renamed aside.
const OldSuffix = "_before_restore_"

type plan struct {
	p       api.RestoreParams
	m       api.Manifest
	data    *s3store.Store // the backup copy
	logs    *s3store.Store // the log backups (the agent's bucket of the source env)
	release func()
	dbs     []api.ManifestDB
	targets map[string]string      // source name → target name
	chain   map[string][]LogBackup // FULL databases, for Until
	stamp   string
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

func parseRestore(j api.Job, host string, env api.Env) (api.RestoreParams, error) {
	var p api.RestoreParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("params: %w", err)
	}
	switch p.Mode {
	case api.RestoreNewHost, api.RestoreInPlace, api.RestoreRename:
	default:
		return p, fmt.Errorf("SQL Server restore mode must be %s, %s or %s (got %q)", api.RestoreNewHost, api.RestoreInPlace, api.RestoreRename, p.Mode)
	}
	if !backupIDRE.MatchString(p.BackupID) {
		return p, fmt.Errorf("backup_id %q is not a backup ID", p.BackupID)
	}
	if p.SourceHost == "" {
		p.SourceHost = host
	}
	if p.SourceEnv == "" {
		p.SourceEnv = env
	}
	if !hostRE.MatchString(p.SourceHost) || !p.SourceEnv.Valid() {
		return p, errors.New("source_host or source_env is not valid")
	}
	for _, d := range p.Include {
		if d == "" || strings.ContainsAny(d, "[]./\\") {
			return p, fmt.Errorf("include: %q is not a database name", d)
		}
	}
	return p, nil
}

func (h Restore) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	pl, err := h.plan(ctx, j)
	if pl.release != nil {
		pl.release()
	}
	return err
}

func (h Restore) open(ctx context.Context, jobID string, pl *plan) error {
	var err error
	if pl.p.Location == "" && pl.p.Resolved == nil {
		if pl.p.SourceEnv == h.Env {
			pl.data, err = h.Bucket(ctx)
			pl.logs, pl.release = pl.data, func() {}
			return err
		}
		if h.Source == nil {
			return fmt.Errorf("restoring a %s backup on a %s host needs the controller's source access", pl.p.SourceEnv, h.Env)
		}
		if pl.data, _, pl.release, err = h.Source(ctx, jobID); err != nil {
			return err
		}
		pl.logs = pl.data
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
		if pl.logs, err = h.Bucket(ctx); err != nil {
			return fmt.Errorf("PITR reads the log backups from the agent's bucket: %w", err)
		}
	}
	return nil
}

// plan checks everything before anything changes.
func (h Restore) plan(ctx context.Context, j api.Job) (plan, error) {
	var pl plan
	p, err := parseRestore(j, h.Host, h.Env)
	if err != nil {
		return pl, err
	}
	pl.p, pl.stamp = p, h.now().UTC().Format("20060102150405")
	if !h.Managed() {
		return pl, fmt.Errorf("SQL Server is not adopted by the agent (%s is missing): run dbactl mssql adopt", h.Secrets)
	}
	if err := h.open(ctx, j.ID, &pl); err != nil {
		return pl, err
	}
	prefix := bstore.Prefix(p.SourceEnv, p.SourceHost, api.EngineMSSQL, p.BackupID)
	raw, err := pl.data.Get(ctx, prefix+"manifest.json")
	if err != nil {
		return pl, fmt.Errorf("manifest of %s: %w", p.BackupID, err)
	}
	if err := json.Unmarshal(raw, &pl.m); err != nil {
		return pl, fmt.Errorf("manifest: %w", err)
	}
	if pl.m.Engine != api.EngineMSSQL {
		return pl, fmt.Errorf("backup %s is %s, not SQL Server", p.BackupID, pl.m.Engine)
	}
	want, missing := map[string]bool{}, map[string]bool{}
	for _, d := range p.Include {
		want[d], missing[d] = true, true
	}
	for _, d := range pl.m.Databases {
		if SystemDBs[d.Name] || (len(want) > 0 && !want[d.Name]) {
			continue
		}
		delete(missing, d.Name)
		pl.dbs = append(pl.dbs, d)
	}
	for d := range missing {
		return pl, fmt.Errorf("database %s is not in backup %s", d, p.BackupID)
	}
	if len(pl.dbs) == 0 {
		return pl, errors.New("the backup has no user database to restore")
	}
	db, err := h.Open(ctx, "")
	if err != nil {
		return pl, fmt.Errorf("connect as %s: %w", Login, err)
	}
	defer db.Close()
	info, err := Info(ctx, db)
	if err != nil {
		return pl, err
	}
	if src := major(pl.m.EngineVersion); src > info.Major {
		return pl, fmt.Errorf("the backup is from SQL Server %d.x and this instance is %d.x: SQL Server cannot restore to an older version", src, info.Major)
	}
	pl.targets = map[string]string{}
	for _, d := range pl.dbs {
		t := d.Name
		if p.Mode == api.RestoreRename {
			t = d.Name + "_restored_" + pl.stamp
		}
		pl.targets[d.Name] = t
		var exists int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.databases WHERE name = @p1`, t).Scan(&exists); err != nil {
			return pl, err
		}
		if exists > 0 && p.Mode != api.RestoreInPlace {
			return pl, fmt.Errorf("database %s exists on this instance (use in-place to replace it, or rename)", t)
		}
	}
	if p.Until != nil {
		if err := h.planLogs(ctx, &pl); err != nil {
			return pl, err
		}
	}
	return pl, nil
}

func major(v string) int {
	n, _ := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	return n
}

// planLogs picks each FULL database's log backups from the backup on, contiguous, up to Until.
func (h Restore) planLogs(ctx context.Context, pl *plan) error {
	until := pl.p.Until.UTC()
	switch {
	case !until.After(pl.m.FinishedAt):
		return fmt.Errorf("until %s is not after the backup finished (%s): choose a later time or an older backup",
			until.Format(time.RFC3339), pl.m.FinishedAt.Format(time.RFC3339))
	case until.After(h.now()):
		return fmt.Errorf("until %s is in the future", until.Format(time.RFC3339))
	}
	pl.chain = map[string][]LogBackup{}
	for _, d := range pl.dbs {
		if d.Recovery != "FULL" {
			return fmt.Errorf("database %s uses the %s recovery model: no point-in-time restore (leave it out with include)", d.Name, d.Recovery)
		}
		all, err := ListLogs(ctx, pl.logs, pl.p.SourceEnv, pl.p.SourceHost, d.Name)
		if err != nil {
			return err
		}
		full := mssqllog.Chain(all, d.LastLSN, pl.m.StartedAt)
		if len(full) == 0 {
			return fmt.Errorf("%s: no log backup continues the backup (its last LSN %s): the chain is broken", d.Name, d.LastLSN)
		}
		var chain []LogBackup
		for _, l := range full {
			chain = append(chain, l)
			if !l.End.Before(until) {
				break
			}
		}
		if len(chain) == 0 || chain[len(chain)-1].End.Before(until) {
			reach := pl.m.FinishedAt
			if len(chain) > 0 {
				reach = chain[len(chain)-1].End
			}
			return fmt.Errorf("%s: the log backups reach %s only, before until %s", d.Name, reach.Format(time.RFC3339), until.Format(time.RFC3339))
		}
		pl.chain[d.Name] = chain
	}
	return nil
}

func (h Restore) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	if h.Lock != nil {
		h.Lock.Lock()
		defer h.Lock.Unlock()
	}
	pl, err := h.plan(ctx, j)
	if pl.release != nil {
		defer pl.release()
	}
	if err != nil {
		return nil, err
	}
	if h.Ship != nil {
		if pl.p.Mode == api.RestoreInPlace && pl.p.SourceHost == h.Host {
			prog("backing up the log once more before the databases are replaced", 0.02)
			if err := h.Ship.Flush(ctx); err != nil {
				return nil, fmt.Errorf("log backup before the restore: %w", err)
			}
		}
		defer h.Ship.Pause()()
	}
	f, err := h.Pick()
	if err != nil {
		return nil, err
	}
	srvDir, localDir, err := h.Staging(f)
	if err != nil {
		return nil, err
	}
	work := "restore-" + pl.stamp
	if err := os.MkdirAll(filepath.Join(localDir, work), 0o755); err != nil {
		return nil, err
	}
	defer os.RemoveAll(filepath.Join(localDir, work))
	db, err := h.Open(ctx, "")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	dataDir, logDir, err := defaultPaths(ctx, db)
	if err != nil {
		return nil, err
	}
	offset, err := serverOffset(ctx, db)
	if err != nil {
		return nil, err
	}
	res := api.RestoreResult{Engine: api.EngineMSSQL, Mode: pl.p.Mode, BackupID: pl.p.BackupID, Source: pl.data.String() + pl.m.Prefix,
		DataBytes: pl.m.DataBytes, Until: pl.p.Until}
	for i, d := range pl.dbs {
		target := pl.targets[d.Name]
		base := 0.05 + 0.9*float64(i)/float64(len(pl.dbs))
		prog(fmt.Sprintf("downloading %s (%s) [%d/%d]", d.Name, humanBytes(sumParts(d.Parts)), i+1, len(pl.dbs)), base)
		bak := d.Name + ".bak"
		if err := download(ctx, pl.data, d.Parts, filepath.Join(localDir, work, bak)); err != nil {
			return nil, fmt.Errorf("%s: %w", d.Name, err)
		}
		logs := pl.chain[d.Name]
		for k, l := range logs {
			if err := downloadKey(ctx, pl.logs, l.Key, filepath.Join(localDir, work, fmt.Sprintf("%s-%05d.trn", d.Name, k))); err != nil {
				return nil, fmt.Errorf("%s log: %w", d.Name, err)
			}
		}
		if pl.p.Mode == api.RestoreInPlace {
			old, err := renameAside(ctx, db, target, pl.stamp)
			if err != nil {
				return nil, err
			}
			if old != "" {
				res.OldDatabases = append(res.OldDatabases, old)
			}
		}
		prog(fmt.Sprintf("RESTORE DATABASE %s", target), base+0.3/float64(len(pl.dbs)))
		suffix := ""
		if pl.p.Mode == api.RestoreInPlace {
			suffix = "_" + pl.stamp // the renamed database keeps the old file names
		}
		moves := moveClauses(d.Files, target, suffix, dataDir, logDir)
		recov := "RECOVERY"
		if len(logs) > 0 {
			recov = "NORECOVERY"
		}
		stmt := "RESTORE DATABASE " + quoteName(target) + " FROM DISK = " + quoteString(SrvJoin(srvDir, work, bak)) +
			" WITH " + strings.Join(append(moves, recov, "CHECKSUM", "STATS = 10"), ", ")
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return nil, fmt.Errorf("RESTORE DATABASE %s: %w", target, err)
		}
		for k := range logs {
			opts := []string{"NORECOVERY", "CHECKSUM"}
			if k == len(logs)-1 {
				stopat := pl.p.Until.UTC().Add(offset).Format("2006-01-02T15:04:05.000")
				opts = []string{"STOPAT = " + quoteString(stopat), "RECOVERY", "CHECKSUM"}
			}
			stmt := "RESTORE LOG " + quoteName(target) + " FROM DISK = " + quoteString(SrvJoin(srvDir, work, fmt.Sprintf("%s-%05d.trn", d.Name, k))) +
				" WITH " + strings.Join(opts, ", ")
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				return nil, fmt.Errorf("RESTORE LOG %s (%d/%d): %w", target, k+1, len(logs), err)
			}
		}
		res.Logs += len(logs)
		res.Databases = append(res.Databases, target)
		orphans, err := orphanUsers(ctx, db, target)
		if err == nil {
			for _, u := range orphans {
				res.OrphanUsers = append(res.OrphanUsers, target+"."+u)
			}
		}
		if j.Type == "restore_test" {
			prog("DBCC CHECKDB "+target, base+0.6/float64(len(pl.dbs)))
			if _, err := db.ExecContext(ctx, "DBCC CHECKDB ("+quoteName(target)+") WITH NO_INFOMSGS"); err != nil {
				return nil, fmt.Errorf("DBCC CHECKDB %s: %w", target, err)
			}
		}
	}
	if j.Type == "restore_test" { // a test server: the data restore_test replaced is not kept
		for _, old := range res.OldDatabases {
			if _, err := db.ExecContext(ctx, "DROP DATABASE "+quoteName(old)); err != nil {
				return nil, fmt.Errorf("dropping %s: %w", old, err)
			}
		}
		res.OldDatabases = nil
	}
	// the databases this job restored are ONLINE; others on the server (a log shipping standby,
	// another restore) may well be RESTORING and are none of its business
	for _, name := range res.Databases {
		var state string
		if err := db.QueryRowContext(ctx, `SELECT state_desc FROM sys.databases WHERE name = @p1`, name).Scan(&state); err != nil {
			return nil, fmt.Errorf("%s after the restore: %w", name, err)
		}
		if state != "ONLINE" {
			return nil, fmt.Errorf("%s is %s after the restore", name, state)
		}
	}
	res.Schemas = len(res.Databases)
	prog(fmt.Sprintf("restored %d database(s), %d log backup(s) applied", len(res.Databases), res.Logs), 1)
	return json.Marshal(res)
}

// Postcheck: Run checked the databases it restored (the job's result is not passed here, and
// other databases on the server are not the job's).
func (h Restore) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

func sumParts(ps []api.ManifestPart) int64 {
	var n int64
	for _, p := range ps {
		n += p.Size
	}
	return n
}

func download(ctx context.Context, st *s3store.Store, parts []api.ManifestPart, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := bstore.ReadParts(ctx, st, parts, f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// downloadKey writes one object (a log backup: BACKUP's own CHECKSUM verifies it on restore).
func downloadKey(ctx context.Context, st *s3store.Store, key, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := st.Download(ctx, key, f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// defaultPaths are the instance's default data and log directories.
func defaultPaths(ctx context.Context, db *sql.DB) (string, string, error) {
	var d, l string
	err := db.QueryRowContext(ctx, `SELECT CAST(SERVERPROPERTY('InstanceDefaultDataPath') AS nvarchar(512)),
		CAST(SERVERPROPERTY('InstanceDefaultLogPath') AS nvarchar(512))`).Scan(&d, &l)
	return d, l, err
}

// serverOffset is the server's local time minus UTC: STOPAT is in server local time.
func serverOffset(ctx context.Context, db *sql.DB) (time.Duration, error) {
	var m int
	err := db.QueryRowContext(ctx, `SELECT DATEDIFF(minute, GETUTCDATE(), GETDATE())`).Scan(&m)
	return time.Duration(m) * time.Minute, err
}

// moveClauses places every file of the backup under the default directories with names made
// from the target database (and suffix), so a restore never overwrites another database's files.
func moveClauses(files []api.MSSQLFile, target, suffix, dataDir, logDir string) []string {
	var out []string
	rows := 0
	for _, f := range files {
		dir, ext := dataDir, ".ndf"
		switch f.Type {
		case "LOG":
			dir, ext = logDir, ".ldf"
		case "ROWS":
			if rows == 0 {
				ext = ".mdf"
			}
			rows++
		}
		name := target + suffix + "_" + safeFile(f.Logical) + ext
		out = append(out, "MOVE "+quoteString(f.Logical)+" TO "+quoteString(SrvJoin(dir, name)))
	}
	return out
}

func safeFile(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || strings.ContainsRune(`<>:"/\|?*`, r) {
			return '_'
		}
		return r
	}, s)
}

// renameAside renames an existing database to <db>_before_restore_<stamp>; "" when none.
func renameAside(ctx context.Context, db *sql.DB, name, stamp string) (string, error) {
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sys.databases WHERE name = @p1`, name).Scan(&n); err != nil || n == 0 {
		return "", err
	}
	old := name + OldSuffix + stamp
	for _, q := range []string{
		"ALTER DATABASE " + quoteName(name) + " SET SINGLE_USER WITH ROLLBACK IMMEDIATE",
		"ALTER DATABASE " + quoteName(name) + " MODIFY NAME = " + quoteName(old),
		"ALTER DATABASE " + quoteName(old) + " SET MULTI_USER",
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return "", fmt.Errorf("moving %s aside: %w", name, err)
		}
	}
	return old, nil
}

// orphanUsers are the restored database's SQL users whose login is not on this instance.
func orphanUsers(ctx context.Context, db *sql.DB, name string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT dp.name FROM "+quoteName(name)+`.sys.database_principals dp
		LEFT JOIN sys.server_principals sp ON sp.sid = dp.sid
		WHERE dp.type IN ('S', 'U') AND dp.principal_id > 4 AND dp.authentication_type = 1 AND sp.sid IS NULL ORDER BY dp.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

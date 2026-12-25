package mssql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/mssqllog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// LogPrefix is where a database's log backups go (docs/windows-mssql.md 5.2).
func LogPrefix(env api.Env, host, db string) string { return mssqllog.Prefix(string(env), host, db) }

// LogBackup is one shipped log backup.
type LogBackup = mssqllog.Backup

// ParseLogKey reads a log backup key back.
func ParseLogKey(key string) (LogBackup, bool) { return mssqllog.Parse(key) }

// ListLogs returns a database's shipped log backups, oldest first.
func ListLogs(ctx context.Context, st *s3store.Store, env api.Env, host, db string) ([]LogBackup, error) {
	objs, err := st.List(ctx, LogPrefix(env, host, db))
	if err != nil {
		return nil, err
	}
	var out []LogBackup
	for _, o := range objs {
		if l, ok := mssqllog.Parse(o.Key); ok {
			out = append(out, l)
		}
	}
	mssqllog.Sort(out)
	return out, nil
}

func lsnLess(a, b string) bool { return mssqllog.Less(a, b) }

// LogShipper takes BACKUP LOG of the FULL recovery databases every interval and uploads each
// file to the bucket (PITR, docs/windows-mssql.md 5.2). It stops a database's shipping when
// another tool takes log backups of it: the chain would split and a restore would miss them.
type LogShipper struct {
	*Engine
	Bucket    func(ctx context.Context) (*s3store.Store, error)
	Enabled   func() bool // PITR in the backup policy; nil: on
	Env       api.Env
	Host      string
	StateFile string
	Log       *slog.Logger
	Now       func() time.Time

	mu       sync.Mutex
	paused   int
	state    logState
	loaded   bool
	caughtUp time.Time
	lastErr  string
	noBase   map[string]bool // told once: no full backup yet
}

type logState struct {
	// Last is each database's last shipped log backup's last_lsn: the next one must start there.
	Last map[string]string `json:"last"`
	// Broken are the databases whose chain another tool split, with why.
	Broken map[string]string `json:"broken,omitempty"`
}

func (s *LogShipper) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Pause stops shipping until the returned function is called (restores).
func (s *LogShipper) Pause() func() {
	s.mu.Lock()
	s.paused++
	s.mu.Unlock()
	return func() { s.mu.Lock(); s.paused--; s.mu.Unlock() }
}

// Lag is the time since every FULL database's log was last in the bucket.
func (s *LogShipper) Lag() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caughtUp.IsZero() {
		return 0, false
	}
	return time.Since(s.caughtUp), true
}

// Broken returns the databases whose log chain another tool split.
func (s *LogShipper) Broken() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.load()
	out := map[string]string{}
	for k, v := range s.state.Broken {
		out[k] = v
	}
	return out
}

// Run ships every interval until ctx ends.
func (s *LogShipper) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := s.Pass(ctx); err != nil && ctx.Err() == nil {
			s.mu.Lock()
			if err.Error() != s.lastErr && s.Log != nil {
				s.Log.Error("mssql log backup", "err", err)
			}
			s.lastErr = err.Error()
			s.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Pass takes and ships one log backup per FULL database.
func (s *LogShipper) Pass(ctx context.Context) error { return s.run(ctx, false) }

// Flush ships now even while paused (before an in-place restore: the tail of the log).
func (s *LogShipper) Flush(ctx context.Context) error { return s.run(ctx, true) }

func (s *LogShipper) run(ctx context.Context, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.paused > 0 && !force {
		return nil
	}
	if s.Enabled != nil && !s.Enabled() {
		s.caughtUp = time.Time{}
		return nil
	}
	if !s.Managed() {
		s.caughtUp = time.Time{}
		return nil
	}
	s.load()
	err := s.pass(ctx)
	s.save()
	return err
}

func (s *LogShipper) pass(ctx context.Context) error {
	bucket, err := s.Bucket(ctx)
	if err != nil {
		return err
	}
	f, err := s.Pick()
	if err != nil {
		return err
	}
	srvDir, localDir, err := s.Staging(f)
	if err != nil {
		return err
	}
	db, err := s.Open(ctx, "")
	if err != nil {
		return err
	}
	defer db.Close()
	compress, err := compressionSupported(ctx, db)
	if err != nil {
		return err
	}
	dbs, err := Databases(ctx, db)
	if err != nil {
		return err
	}
	foreign, err := ForeignLogBackups(ctx, db, s.now().Add(-7*24*time.Hour))
	if err != nil {
		return err
	}
	var errs []error
	all := true
	for _, d := range dbs {
		if d.Recovery != "FULL" || d.State != "ONLINE" || d.Name == "model" {
			continue
		}
		if why, ok := foreign[d.Name]; ok {
			if s.state.Broken[d.Name] == "" && s.Log != nil {
				s.Log.Error("mssql log backups stopped: another tool backs up this database's log", "db", d.Name, "found", why)
			}
			s.state.Broken[d.Name] = why // reported by dba_mssql_log_chain_broken, not by the lag
			continue
		}
		if _, was := s.state.Broken[d.Name]; was {
			// no other tool's log backup in the window any more: ship again; a restore plan still
			// checks that the chain from the chosen backup is whole
			if s.Log != nil {
				s.Log.Info("mssql log backups resume: no other tool's log backup in the last 7 days", "db", d.Name)
			}
			delete(s.state.Broken, d.Name)
		}
		var base sql.NullString
		if err := db.QueryRowContext(ctx, `SELECT CAST(last_log_backup_lsn AS varchar(32)) FROM sys.database_recovery_status WHERE database_id = DB_ID(@p1)`, d.Name).Scan(&base); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Name, err))
			all = false
			continue
		}
		if !base.Valid { // no full backup yet: the log is truncated like SIMPLE until one
			if !s.noBase[d.Name] && s.Log != nil {
				s.Log.Warn("mssql log backups wait for the database's first full backup", "db", d.Name)
			}
			if s.noBase == nil {
				s.noBase = map[string]bool{}
			}
			s.noBase[d.Name] = true // no PITR to lag behind until the first full backup
			continue
		}
		delete(s.noBase, d.Name)
		if err := s.ship(ctx, db, bucket, d.Name, srvDir, localDir, compress); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", d.Name, err))
			all = false
		}
	}
	if all {
		s.caughtUp = s.now()
	}
	return errors.Join(errs...)
}

func (s *LogShipper) ship(ctx context.Context, db *sql.DB, bucket *s3store.Store, name, srvDir, localDir string, compress bool) error {
	stamp := s.now().UTC().Format("20060102T150405.000000000Z")
	file := name + "-" + stamp + ".trn"
	if err := os.MkdirAll(filepath.Join(localDir, "log"), 0o755); err != nil {
		return err
	}
	tag := Description + ":log:" + stamp
	opts := []string{"CHECKSUM", "INIT", "FORMAT", "DESCRIPTION = " + quoteString(tag), "NAME = " + quoteString(name+" log "+stamp)}
	if compress {
		opts = append(opts, "COMPRESSION")
	}
	stmt := "BACKUP LOG " + quoteName(name) + " TO DISK = " + quoteString(SrvJoin(srvDir, "log", file)) + " WITH " + strings.Join(opts, ", ")
	if _, err := db.ExecContext(ctx, stmt); err != nil {
		return fmt.Errorf("BACKUP LOG: %w", err)
	}
	local := filepath.Join(localDir, "log", file)
	defer os.Remove(local)
	var first, last string
	var end time.Time
	if err := db.QueryRowContext(ctx, `SELECT TOP 1 CAST(first_lsn AS varchar(32)), CAST(last_lsn AS varchar(32)),
		DATEADD(minute, DATEDIFF(minute, GETDATE(), GETUTCDATE()), backup_finish_date)
		FROM msdb.dbo.backupset WHERE database_name = @p1 AND type = 'L' AND description = @p2`, name, tag).Scan(&first, &last, &end); err != nil {
		return fmt.Errorf("reading msdb.dbo.backupset: %w", err)
	}
	if prev := s.state.Last[name]; prev != "" && prev != first {
		// a gap: some log backup between ours went elsewhere (or a restore reset the database)
		if s.Log != nil {
			s.Log.Warn("mssql log chain restarts", "db", name, "expected_first_lsn", prev, "first_lsn", first)
		}
	}
	fh, err := os.Open(local)
	if err != nil {
		return fmt.Errorf("reading the log backup (is %s the directory SQL Server wrote to?): %w", filepath.Dir(local), err)
	}
	defer fh.Close()
	endUTC := time.Date(end.Year(), end.Month(), end.Day(), end.Hour(), end.Minute(), end.Second(), 0, time.UTC) // UTC from the query
	if err := bucket.Put(ctx, mssqllog.Key(LogPrefix(s.Env, s.Host, name), endUTC, first, last), fh); err != nil {
		return err
	}
	s.state.Last[name] = last
	delete(s.state.Broken, name)
	return nil
}

// ForeignLogBackups finds log backups since since that the agent did not take, by database,
// with the SQL Agent jobs whose steps back up logs (docs/windows-mssql.md 5.2, WQ6).
func ForeignLogBackups(ctx context.Context, db *sql.DB, since time.Time) (map[string]string, error) {
	// Only the database's present life counts: one dropped and made again under the same name
	// starts a new chain, whatever msdb remembers of the old one.
	rows, err := db.QueryContext(ctx, `SELECT bs.database_name, COUNT(*), MAX(bs.backup_finish_date)
		FROM msdb.dbo.backupset bs JOIN sys.databases d ON d.name = bs.database_name
		WHERE bs.type = 'L' AND bs.backup_finish_date >= @p1 AND bs.database_creation_date >= DATEADD(second, -1, d.create_date)
		AND (bs.description IS NULL OR bs.description NOT LIKE 'dba-agent:%') GROUP BY bs.database_name`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name string
		var n int
		var last time.Time
		if err := rows.Scan(&name, &n, &last); err != nil {
			return nil, err
		}
		out[name] = fmt.Sprintf("%d log backup(s) by another tool, last %s", n, last.Format("2006-01-02 15:04"))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	if jobs, err := logBackupJobs(ctx, db); err == nil && len(jobs) > 0 {
		for k, v := range out {
			out[k] = v + "; SQL Agent jobs: " + strings.Join(jobs, ", ")
		}
	}
	return out, nil
}

// logBackupJobs names the SQL Agent jobs with a BACKUP LOG step.
func logBackupJobs(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT j.name FROM msdb.dbo.sysjobs j
		JOIN msdb.dbo.sysjobsteps s ON s.job_id = j.job_id WHERE j.enabled = 1 AND UPPER(s.command) LIKE '%BACKUP LOG%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *LogShipper) load() {
	if s.loaded {
		return
	}
	s.loaded = true
	if b, err := os.ReadFile(s.StateFile); err == nil {
		_ = json.Unmarshal(b, &s.state)
	}
	if s.state.Last == nil {
		s.state.Last = map[string]string{}
	}
	if s.state.Broken == nil {
		s.state.Broken = map[string]string{}
	}
}

func (s *LogShipper) save() {
	if s.StateFile == "" {
		return
	}
	b, _ := json.Marshal(s.state)
	tmp := s.StateFile + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, s.StateFile)
	}
}

package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/bylee5/dbaagent/internal/api"
)

// The agent's own backup schedule (D5): the controller only distributes the policy. The last
// policy fetched is kept on disk, so backups go on while the controller is down or the agent
// restarts without it; with no policy ever fetched the built-in default (off) applies. The
// same policy turns PITR (binlog/oplog shipping) on and off.

var cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type backupScheduler struct {
	engine  string
	env     api.Env
	fetch   func(ctx context.Context, engine string) (api.BackupPolicy, error)
	managed func() bool // the engine is installed and managed on this host
	run     func(ctx context.Context, p api.BackupPolicy, level string) error
	file    string // cached policy
	refresh time.Duration
	log     *slog.Logger
	now     func() time.Time

	mu     sync.Mutex
	loaded bool
	policy api.BackupPolicy
	next   time.Time
	level  string // of the next run
}

func (s *backupScheduler) load() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loaded {
		return
	}
	s.loaded = true
	s.policy = api.DefaultBackupPolicy(s.env, s.engine)
	if b, err := os.ReadFile(s.file); err == nil {
		var p api.BackupPolicy
		if json.Unmarshal(b, &p) == nil && p.Engine == s.engine {
			s.policy = p
		}
	}
}

// pitr says whether the host's settings ship binary logs (oplogs).
func (s *backupScheduler) pitr() bool {
	s.load()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.policy.PITR
}

// update fetches the policy; on failure the cached one stays.
func (s *backupScheduler) update(ctx context.Context) {
	p, err := s.fetch(ctx, s.engine)
	if err != nil {
		s.log.Debug("backup policy fetch", "engine", s.engine, "err", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if samePolicy(p, s.policy) {
		return
	}
	s.policy = p
	s.next = time.Time{} // recompute
	if b, err := json.Marshal(p); err == nil {
		tmp := s.file + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, s.file)
		}
	}
	s.log.Info("backup policy", "engine", s.engine, "enabled", p.Enabled, "method", p.Method, "mode", p.Mode,
		"cron", p.Cron, "tz", p.TZ, "location", p.Location, "storage", p.Storage, "pitr", p.PITR)
}

func samePolicy(a, b api.BackupPolicy) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// nextRun is the policy's next time after t and the level of that backup, or the zero time
// when it is off or invalid. Physical incremental settings take incrementals on IncrCron
// between the full backups of Cron; a slot both name is full.
func nextRun(p api.BackupPolicy, t time.Time) (time.Time, string, error) {
	if !p.Enabled {
		return time.Time{}, "", nil
	}
	loc, err := time.LoadLocation(p.TZ)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("tz %q: %w", p.TZ, err)
	}
	spec, err := cronParser.Parse(p.Cron)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("cron %q: %w", p.Cron, err)
	}
	full := spec.Next(t.In(loc))
	if p.Method != api.MethodPhysical || p.Mode != api.LevelIncremental || p.IncrCron == "" {
		return full, api.LevelFull, nil
	}
	ispec, err := cronParser.Parse(p.IncrCron)
	if err != nil {
		return time.Time{}, "", fmt.Errorf("incr_cron %q: %w", p.IncrCron, err)
	}
	if inc := ispec.Next(t.In(loc)); inc.Before(full) {
		return inc, api.LevelIncremental, nil
	}
	return full, api.LevelFull, nil
}

// tick runs the backup when its time has come. A slot missed while the agent was down is not
// made up (the backup age alert reports it).
func (s *backupScheduler) tick(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	p := s.policy
	if s.next.IsZero() {
		n, level, err := nextRun(p, now)
		if err != nil {
			s.mu.Unlock()
			s.log.Error("backup policy", "engine", s.engine, "err", err)
			return
		}
		s.next, s.level = n, level
	}
	due := !s.next.IsZero() && !now.Before(s.next)
	level := s.level
	if due {
		s.next, s.level, _ = nextRun(p, now)
	}
	s.mu.Unlock()
	if !due || !s.managed() {
		return
	}
	s.log.Info("scheduled backup", "engine", s.engine, "level", level)
	if err := s.run(ctx, p, level); err != nil {
		s.log.Error("scheduled backup", "engine", s.engine, "err", err)
	}
}

func (s *backupScheduler) loop(ctx context.Context) {
	if s.now == nil {
		s.now = time.Now
	}
	if s.refresh <= 0 {
		s.refresh = time.Minute // a small GET; policy changes apply within a minute
	}
	s.load()
	s.update(ctx)
	t := time.NewTicker(20 * time.Second)
	defer t.Stop()
	lastFetch := s.now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if s.now().Sub(lastFetch) >= s.refresh {
			s.update(ctx)
			lastFetch = s.now()
		}
		s.tick(ctx)
	}
}

func policyFile(stateDir, engine string) string {
	return filepath.Join(stateDir, "backup-policy-"+engine+".json")
}

// saveLastBackup keeps the last successful backup of each engine, so that the backup age
// metric survives agent restarts (the alert would otherwise fire after every restart).
func saveLastBackup(stateDir string, b api.Backup) {
	raw, err := json.Marshal(b)
	if err != nil {
		return
	}
	f := filepath.Join(stateDir, "backup-last-"+b.Manifest.Engine+".json")
	if os.WriteFile(f+".tmp", raw, 0o600) == nil {
		_ = os.Rename(f+".tmp", f)
	}
}

func loadLastBackups(stateDir string) []api.Backup {
	files, _ := filepath.Glob(filepath.Join(stateDir, "backup-last-*.json"))
	var out []api.Backup
	for _, f := range files {
		var b api.Backup
		if raw, err := os.ReadFile(f); err == nil && json.Unmarshal(raw, &b) == nil && b.Status == api.BackupOK {
			out = append(out, b)
		}
	}
	return out
}

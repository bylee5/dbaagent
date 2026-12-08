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
// restarts without it; with no policy ever fetched the built-in default applies.

var cronParser = cron.NewParser(cron.SecondOptional | cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow | cron.Descriptor)

type backupScheduler struct {
	engine  string
	env     api.Env
	fetch   func(ctx context.Context, engine string) (api.BackupPolicy, error)
	managed func() bool // the engine is installed and managed on this host
	run     func(ctx context.Context, p api.BackupPolicy) error
	file    string // cached policy
	refresh time.Duration
	log     *slog.Logger
	now     func() time.Time

	mu     sync.Mutex
	policy api.BackupPolicy
	next   time.Time
}

func (s *backupScheduler) load() {
	s.policy = api.DefaultBackupPolicy(s.env, s.engine)
	if b, err := os.ReadFile(s.file); err == nil {
		var p api.BackupPolicy
		if json.Unmarshal(b, &p) == nil && p.Engine == s.engine {
			s.policy = p
		}
	}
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
	if p == s.policy {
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
	s.log.Info("backup policy", "engine", s.engine, "enabled", p.Enabled, "cron", p.Cron, "tz", p.TZ)
}

// nextRun is the policy's next time after t, or the zero time when it is off or invalid.
func nextRun(p api.BackupPolicy, t time.Time) (time.Time, error) {
	if !p.Enabled {
		return time.Time{}, nil
	}
	loc, err := time.LoadLocation(p.TZ)
	if err != nil {
		return time.Time{}, fmt.Errorf("tz %q: %w", p.TZ, err)
	}
	spec, err := cronParser.Parse(p.Cron)
	if err != nil {
		return time.Time{}, fmt.Errorf("cron %q: %w", p.Cron, err)
	}
	return spec.Next(t.In(loc)), nil
}

// tick runs the backup when its time has come. A slot missed while the agent was down is not
// made up (the backup age alert reports it).
func (s *backupScheduler) tick(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	p := s.policy
	if s.next.IsZero() {
		n, err := nextRun(p, now)
		if err != nil {
			s.mu.Unlock()
			s.log.Error("backup policy", "engine", s.engine, "err", err)
			return
		}
		s.next = n
	}
	due := !s.next.IsZero() && !now.Before(s.next)
	if due {
		s.next, _ = nextRun(p, now)
	}
	s.mu.Unlock()
	if !due || !s.managed() {
		return
	}
	s.log.Info("scheduled backup", "engine", s.engine)
	if err := s.run(ctx, p); err != nil {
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

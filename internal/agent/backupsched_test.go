package agent

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestBackupScheduler(t *testing.T) {
	kst := time.FixedZone("KST", 9*3600)
	now := time.Date(2026, 12, 9, 2, 59, 0, 0, kst)
	pol := api.DefaultBackupPolicy(api.EnvDev, api.EngineMySQL)
	var fetchErr error
	runs := 0
	file := filepath.Join(t.TempDir(), "p.json")
	s := &backupScheduler{engine: api.EngineMySQL, env: api.EnvDev, file: file,
		fetch:   func(context.Context, string) (api.BackupPolicy, error) { return pol, fetchErr },
		managed: func() bool { return true },
		run:     func(context.Context, api.BackupPolicy) error { runs++; return nil },
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)), now: func() time.Time { return now }}
	ctx := context.Background()
	s.load()
	s.update(ctx)
	s.tick(ctx)
	if runs != 0 || !s.next.Equal(time.Date(2026, 12, 9, 3, 0, 0, 0, kst)) {
		t.Fatalf("before 03:00: runs %d next %v", runs, s.next)
	}
	now = now.Add(90 * time.Second)
	s.tick(ctx)
	s.tick(ctx)
	if runs != 1 || !s.next.Equal(time.Date(2026, 12, 10, 3, 0, 0, 0, kst)) {
		t.Fatalf("at 03:00: runs %d next %v", runs, s.next)
	}

	// a new policy is cached and used without the controller
	pol.Cron, pol.Threads = "*/10 * * * *", 2
	s.update(ctx)
	s2 := &backupScheduler{engine: api.EngineMySQL, env: api.EnvDev, file: file, log: s.log}
	s2.load()
	if s2.policy.Cron != "*/10 * * * *" || s2.policy.Threads != 2 {
		t.Fatalf("cached: %+v", s2.policy)
	}
	fetchErr = errors.New("controller down")
	s.update(ctx)
	if s.policy.Cron != "*/10 * * * *" {
		t.Fatal("a failed fetch replaced the policy")
	}
	s.tick(ctx) // recomputes: 03:10
	now = now.Add(10 * time.Minute)
	s.tick(ctx)
	if runs != 2 {
		t.Fatalf("*/10: runs %d", runs)
	}
	pol.Enabled = false
	fetchErr = nil
	s.update(ctx)
	now = now.Add(time.Hour)
	s.tick(ctx)
	if runs != 2 || !s.next.IsZero() {
		t.Fatalf("disabled: runs %d next %v", runs, s.next)
	}
	if _, err := nextRun(api.BackupPolicy{Enabled: true, Cron: "x", TZ: "UTC"}, now); err == nil {
		t.Fatal("bad cron accepted")
	}
}

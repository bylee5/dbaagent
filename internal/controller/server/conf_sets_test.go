package server

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestDropEmptyConfSets: a manual file backup whose job failed without a copy (a conf restore
// stopped by its checks), or whose conf restore succeeded without one (the file was already the
// copy), is deleted an hour later; one with a copy, a change's empty conf_backup, or one whose
// job still runs, stays.
func TestDropEmptyConfSets(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	s := &Server{cfg: config.Default(), store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	a := api.Agent{ID: "a-1", Hostname: "db-1", Env: api.EnvDev, EnrolledAt: clock, LastSeen: clock}
	if err := st.UpsertAgent(ctx, a); err != nil {
		t.Fatal(err)
	}
	mk := func(id, typ string, states ...api.JobState) {
		t.Helper()
		j := api.Job{ID: "j-" + id, Type: typ, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, State: api.JobPending, CreatedAt: clock}
		if err := st.CreateJob(ctx, j); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateConfSet(ctx, api.ConfSet{ID: "cb-" + id, Env: a.Env, Hostname: a.Hostname, Note: "복원 전: k", JobID: j.ID, CreatedBy: "u", CreatedAt: clock}); err != nil {
			t.Fatal(err)
		}
		from := api.JobPending
		for _, to := range states {
			if _, err := st.UpdateJob(ctx, j.ID, store.JobUpdate{From: from, To: to, Time: clock}); err != nil {
				t.Fatal(err)
			}
			from = to
		}
	}
	done := []api.JobState{api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck, api.JobSucceeded}
	mk("failed", "conf_restore", api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobFailed)
	mk("copied", "conf_restore", api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobFailed)
	mk("same", "conf_restore", done...)
	mk("change", "conf_backup", done...)
	mk("running", "conf_restore", api.JobAccepted, api.JobPrecheck, api.JobRunning)
	if err := st.PutConfCopy(ctx, api.ConfCopy{Key: "backups/dev/db-1/mysql/config/my.cnf/history/x.json", Env: a.Env, Hostname: a.Hostname,
		Engine: "mysql", Package: "mysql", Path: "/etc/mysql/my.cnf", Kind: api.ConfManual, SetID: "cb-copied", Change: api.ConfigCopied,
		SHA256: "x", DetectedAt: clock}); err != nil {
		t.Fatal(err)
	}
	live := func() map[string]bool {
		sets, err := st.ListConfSets(ctx, store.ConfSetFilter{Live: true})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, cs := range sets {
			out[cs.ID] = true
		}
		return out
	}
	if err := s.dropEmptyConfSets(ctx); err != nil || len(live()) != 5 {
		t.Fatalf("within the hour: %v %v", live(), err)
	}
	clock = clock.Add(2 * time.Hour)
	if err := s.dropEmptyConfSets(ctx); err != nil {
		t.Fatal(err)
	}
	if got := live(); got["cb-failed"] || got["cb-same"] || !got["cb-copied"] || !got["cb-change"] || !got["cb-running"] {
		t.Fatalf("after: %v", got)
	}
}

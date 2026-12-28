package server

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestScheduleToggleButton: 켜기 shows only to whom the API lets enable the schedule (what
// creating it needed); 끄기 is operator.
func TestScheduleToggleButton(t *testing.T) {
	ctx := context.Background()
	st := store.NewMem()
	clock := time.Now().UTC()
	cfg := config.Default()
	cfg.StateDir = t.TempDir()
	s := &Server{cfg: cfg, store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		now: func() time.Time { return clock }, notify: newNotifier(), alerts: notify.Nop{}}
	add := func(id, jobType string, env api.Env, enabled bool) {
		t.Helper()
		if err := st.CreateSchedule(ctx, api.Schedule{ID: id, Name: id, Cron: "0 3 * * *", TZ: "Asia/Seoul", JobType: jobType,
			Target: api.Target{Env: env}, MaxParallel: 1, Enabled: enabled, CreatedBy: "admin", CreatedAt: clock}); err != nil {
			t.Fatal(err)
		}
	}
	add("s-major-off", policy.JobMajorUpgrade, api.EnvProd, false) // enabling needs admin in prod
	add("s-major-on", policy.JobMajorUpgrade, api.EnvProd, true)   // disabling is operator
	add("s-backup-off", policy.JobBackup, api.EnvProd, false)      // operator may enable
	_ = st.SetUserRole(ctx, api.UserRole{User: "op", Env: api.EnvProd, Role: api.RoleOperator})
	if err := st.CreateWebUser(ctx, store.WebUser{User: "op", PasswordHash: "x", CreatedAt: clock, UpdatedAt: clock}); err != nil {
		t.Fatal(err)
	}
	h, err := s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	c, _ := s.testSessionFor(t, "op", "full")
	w := call(h, "GET", "/policies?tab=schedules", c, nil)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("%d %.300s", w.Code, body)
	}
	if strings.Contains(body, `data-schedule-toggle="s-major-off"`) {
		t.Error("operator sees 켜기 for a prod major upgrade schedule the API refuses")
	}
	for _, id := range []string{"s-major-on", "s-backup-off"} {
		if !strings.Contains(body, `data-schedule-toggle="`+id+`"`) {
			t.Errorf("no toggle for %s", id)
		}
	}
}

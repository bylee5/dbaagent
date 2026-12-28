package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// TestScheduleToggleButton: 켜기 shows only to whom the API lets enable the schedule (what
// creating it needed); 끄기 is operator.
func TestScheduleToggleButton(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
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
	e.user("op", api.EnvProd, api.RoleOperator)
	h := e.h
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

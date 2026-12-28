package server

import (
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestJobsPanel: a selected job opens in a panel beside the list; the row links and the close link
// keep the list's filters and page (docs/webui.md 6.2).
func TestJobsPanel(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock})
	if err := st.CreateJob(ctx, api.Job{ID: "j-1", AgentID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, Type: "backup",
		State: api.JobSucceeded, CreatedAt: clock.Add(-time.Minute), CreatedBy: "op"}); err != nil {
		t.Fatal(err)
	}
	e.user("op", api.EnvStg, api.RoleOperator)
	c, _ := s.testSessionFor(t, "op", "full")

	list := call(e.h, "GET", "/jobs?env=stg", c, nil).Body.String()
	if strings.Contains(list, "with-detail") || strings.Contains(list, `id="job-detail"`) {
		t.Errorf("list without a selection has a panel")
	}
	if !strings.Contains(list, `href="/jobs/j-1?env=stg&amp;page=1"`) {
		i := strings.Index(list, "<tbody>")
		t.Errorf("row link does not keep the filters: %.900s", list[max(i, 0):])
	}
	sel := call(e.h, "GET", "/jobs/j-1?env=stg&page=1", c, nil).Body.String()
	for _, want := range []string{`class="jobs-panes with-detail"`, `<aside class="card detail job-panel"`, `href="/jobs?env=stg&amp;page=1"`, `<tr class="sel">`} {
		if !strings.Contains(sel, want) {
			t.Errorf("selected job page: no %s", want)
		}
	}
}

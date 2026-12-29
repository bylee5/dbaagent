package server

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestListPanels: in the alert log, the audit log and the backups a row opens its detail in a
// panel to the right (?sel=<id>), the filters kept; the panel's 닫기 goes back to the list.
func TestListPanels(t *testing.T) {
	clock := time.Now().UTC()
	e := newWebEnv(t, clock)
	ctx, st, s := e.ctx, e.st, e.s
	_ = st.UpsertAgent(ctx, api.Agent{ID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, EnrolledAt: clock})
	_, _ = st.TouchAgent(ctx, "a1", api.HeartbeatRequest{AgentVersion: "1.4.1", OS: "linux", Arch: "amd64"}, clock)
	id, _ := st.AddAlert(ctx, api.AlertRecord{At: clock.Add(-time.Hour), Env: api.EnvStg, Host: "db-stg-01", Severity: "critical",
		Text: "disk full", Status: "failed", Error: "slack: missing_scope", Attempts: 1})
	_ = st.AppendAudit(ctx, store.AuditEntry{Time: clock.Add(-time.Hour), Actor: "op", Action: "job.create", Target: "db-stg-01",
		Env: api.EnvStg, Params: json.RawMessage(`{"type":"backup","via":"web"}`)})
	m := api.Manifest{BackupID: "b1", Engine: api.EngineMySQL, Hostname: "db-stg-01", Env: api.EnvStg, Consistent: true, Tool: "mysqlsh",
		StartedAt: clock.Add(-time.Hour), FinishedAt: clock.Add(-48 * time.Minute), StoredBytes: 3 << 30,
		Position: api.BackupPosition{BinlogFile: "mysql-bin.000003", BinlogPos: 198}}
	_ = st.PutBackup(ctx, api.Backup{ID: "b1", AgentID: "a1", Manifest: m, Status: api.BackupOK})
	e.user("op", api.EnvStg, api.RoleOperator)
	c, _ := s.testSessionFor(t, "op", "full")

	aid := strconv.FormatInt(id, 10)
	for _, tc := range []struct {
		list, sel, row, close string
		panel                 []string
	}{
		{"/alerts?env=stg", "/alerts?env=stg&sel=" + aid, `href="/alerts?env=stg&amp;sel=` + aid + `"`, `href="/alerts?env=stg"`,
			[]string{`id="alert-detail"`, "slack: missing_scope", `href="/logs/search?host=db-stg-01"`}},
		{"/audit?env=stg", "/audit?env=stg&sel=1", `href="/audit?env=stg&amp;sel=1"`, `href="/audit?env=stg"`,
			[]string{`id="audit-detail"`, `&#34;type&#34;: &#34;backup&#34;`, `href="/audit?actor=op"`}},
		{"/backups?env=stg", "/backups?env=stg&sel=b1", `href="/backups?env=stg&amp;sel=b1"`, `href="/backups?env=stg"`,
			[]string{`id="backup-detail"`, "mysql-bin.000003:198", `href="/restore?backup=b1"`}},
	} {
		b := call(e.h, "GET", tc.list, c, nil).Body.String()
		if !strings.Contains(b, tc.row) || strings.Contains(b, "side-panel") {
			t.Errorf("%s: no row link or a panel: %.3000s", tc.list, b)
			continue
		}
		if strings.Count(b, `<dialog id="confirm-dialog"`) != 1 {
			t.Errorf("%s: the layout's one confirm dialog (webui.md 5.3)", tc.list)
		}
		b = call(e.h, "GET", tc.sel, c, nil).Body.String()
		if !strings.Contains(b, `class="panes with-detail"`) || !strings.Contains(b, `<tr class="sel">`) || !strings.Contains(b, tc.close+` data-keep-scroll aria-label="패널 닫기"`) {
			t.Errorf("%s: no panel: %.5000s", tc.sel, b)
		}
		for _, want := range tc.panel {
			if !strings.Contains(b, want) {
				t.Errorf("%s: missing %q", tc.sel, want)
			}
		}
	}
}

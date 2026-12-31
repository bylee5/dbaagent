package e2e

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/bylee5/dbaagent/internal/api"
	ctrlcfg "github.com/bylee5/dbaagent/internal/controller/config"
)

// TestGuideShots takes the pictures of docs/webui-guide.md from the demo's sample fleet, at the
// size the guide uses. Like TestDemo it needs a ClickHouse of its own (demo_logs_test.go):
//
//	DBA_GUIDE_OUT=docs/webui/screens/guide DBA_DEMO_CLICKHOUSE_URL=http://admin:pw@127.0.0.1:38124 \
//	  go test ./test/e2e/ -run '^TestGuideShots$'
func TestGuideShots(t *testing.T) {
	out, chURL := os.Getenv("DBA_GUIDE_OUT"), os.Getenv("DBA_DEMO_CLICKHOUSE_URL")
	if out == "" || chURL == "" {
		t.Skip("DBA_GUIDE_OUT or DBA_DEMO_CLICKHOUSE_URL not set")
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join("..", "..", out) // from the repository root
	}
	e := startController(t, []func(*ctrlcfg.Config){demoLogConfig(chURL)}...)
	base := e.startWeb(t)
	seedScreens(t, e)
	seedDemoAlerts(t, e)
	seedDemoLogs(t, e, chURL)
	seedGuide(t, e)
	diag := diagShotID(t, e, "db-prod-01")

	b := newBrowser(t, e, "alice", "guide")
	b.do(chromedp.EmulateViewport(1582, 848))
	const loaded = `document.readyState === 'complete'`
	for _, s := range []struct{ name, path, js string }{
		{"00-home", "/", ""},
		{"01-servers", "/servers", ""},
		{"02-server-detail", "/servers/db-prod-01", ""},
		{"03-server-edit", "/servers/db-prod-01/edit?a.mysql=update&a.node_exporter=update", ""},
		{"04-packages", "/packages", ""},
		{"05-changes", "/changes", ""},
		{"06-job", "/jobs/j-running", ""},
		{"07-backups", "/backups", ""},
		{"08-backup-new", "/backups/new?host=db-prod-01", ""},
		{"09-restore", "/restore?backup=20261210T180000Z-a1", ""},
		{"10-storage", "/storage", ""},
		{"11-config-diff", "/config?host=db-prod-01&engine=mysql&view=diff", ""},
		{"12-policies", "/policies", ""},
		{"13-diag", "/diag?host=db-prod-01", ""},
		{"14-diag-file", "/diag/" + diag + "?tab=files&file=2026_12_21_23_03_57-processlist", ""},
		{"15-logs-status", "/logs", ""},
		{"16-logs-policy", "/logs/policy", ""},
		{"17-logs-slow", "/logs/search?table=slow", `document.querySelector('main details').open = true`},
		{"18-logs-storage", "/logs/storage", ""},
		{"20-alerts", "/alerts", `document.querySelector('details.alert-sum').open = true`},
		{"21-audit", "/audit", ""},
		{"22-alert-rules", "/alerts/rules?env=prod", ""},
	} {
		b.do(chromedp.Navigate(base + s.path))
		b.until(s.name, loaded)
		if s.js != "" {
			b.eval(`(() => { ` + s.js + `; return '' })()`)
		}
		b.do(chromedp.Sleep(200 * time.Millisecond))
		if errs := b.eval(`(window.__errs || []).join('\n')`); errs != "" {
			t.Errorf("%s: page errors: %s", s.name, errs)
		}
		buf, err := chromedp.Run(b.ctx, chromedp.CaptureScreenshot())
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if err := os.WriteFile(filepath.Join(out, s.name+".png"), buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// seedGuide adds what the guide's pictures show and the screenshot fleet does not have: a
// rollout and server changes, log policies with their source states, remote log sources and
// a few alert rules.
func seedGuide(t *testing.T, e *env) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC().Truncate(time.Second)
	_, err := e.op.CreateRollout(e.ctx, api.RolloutRequest{Program: "node_exporter", Action: "update",
		Hosts: []string{"db-stg-01", "db-stg-restore"}, When: "maintenance"})
	must(err)
	_, err = e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-prod-02", When: "maintenance", Confirm: "db-prod-02", ConfBackup: true,
		Items: []api.ChangeItem{{Program: "mongosh", Action: "update"}, {Program: "mongodb_exporter", Action: "update"}}})
	must(err)

	mysqlSrc := []string{api.LogSrcMySQLError, api.LogSrcMySQLSlow, api.LogSrcMySQLAudit, api.LogSrcMySQLBinlog, api.LogSrcJournalSystem}
	for _, h := range []struct {
		agent, host string
		env         api.Env
		src         []string
	}{{"agent-01", "db-prod-01", api.EnvProd, mysqlSrc}, {"agent-02", "db-prod-02", api.EnvProd, []string{api.LogSrcMongod, api.LogSrcMongoOplog}},
		{"agent-03", "db-stg-01", api.EnvStg, []string{api.LogSrcMySQLError, api.LogSrcMySQLSlow}}} {
		must(e.store.PutLogPolicy(e.ctx, api.LogPolicy{Env: h.env, Hostname: h.host, Enabled: true, Sources: h.src, UpdatedBy: "alice", UpdatedAt: now.Add(-72 * time.Hour)}))
		var sts []api.LogStatus
		for i, src := range h.src {
			sent := now.Add(-time.Duration(20+i*7) * time.Second)
			st := api.LogSourceStatus{Source: src, State: api.LogStateOK, LastSentAt: &sent, Lines: 1200}
			if h.host == "db-stg-01" && src == api.LogSrcMySQLSlow {
				st.State = api.LogStateWaiting
			}
			sts = append(sts, api.LogStatus{AgentID: h.agent, Env: h.env, Hostname: h.host, LogSourceStatus: st, UpdatedAt: now})
		}
		must(e.store.PutLogStatus(e.ctx, sts, h.agent))
	}
	for _, s := range []api.LogSource{
		{Name: "dms-prod", Env: api.EnvProd, Kind: api.LogKindCloudWatch, Format: "dms_task", HostBy: api.LogHostByGroup, HostFrom: `^(?P<host>.+)$`,
			Location: api.LogLocation{Region: "ap-northeast-2", GroupPrefix: "dms-tasks-"}, Note: "DMS 태스크 로그"},
		{Name: "app-slow-s3", Env: api.EnvStg, Kind: api.LogKindS3, Format: "mysql_slow", HostFrom: `^slow/(?P<host>[^/]+)/`,
			Location: api.LogLocation{Region: "ap-northeast-2", Bucket: "example-db-logs", Prefix: "slow/"}, Note: "slow log 업로드"},
	} {
		s.CollectorID, s.Collector = "agent-01", "db-prod-01"
		s.Enabled, s.UpdatedBy, s.UpdatedAt = true, "alice", now.Add(-24*time.Hour)
		must(s.Validate())
		must(e.store.PutLogSource(e.ctx, s))
	}
	sixHours := 6 * 3600
	for _, r := range []api.AlertRule{
		{Env: "prod", Kind: "replica.lag", Enabled: true, RepeatSec: &sixHours},
		{Env: "prod", Kind: "agent.online", Enabled: false},
	} {
		r.UpdatedBy, r.UpdatedAt = "alice", now.Add(-24*time.Hour)
		must(e.store.PutAlertRule(e.ctx, r))
	}
}

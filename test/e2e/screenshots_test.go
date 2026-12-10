package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestScreenshots photographs every web page per theme and role (docs/webui.md 11) into
// test/e2e/out/screenshots/, with index.html as the gallery. It is for people to look at:
// nothing is compared pixel by pixel. It fails if the browser requests anything outside the
// controller (closed network) or a page logs a CSP violation or script error.
//
//	go test ./test/e2e/ -run Screenshots
func TestScreenshots(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium found")
	}
	e := startController(t)
	base := e.startWeb(t)
	seedScreens(t, e)

	out, _ := filepath.Abs(filepath.Join("out", "screenshots"))
	_ = os.RemoveAll(out)
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}

	type shot struct{ name, path, title string }
	pages := []shot{
		{"servers", "/servers", "서버"},
		{"servers-problems", "/servers?problem=offline&problem=backup&problem=cert&problem=exporter&problem=job", "서버 · 문제 있는 서버"},
		{"servers-grouped", "/servers?group=env", "서버 · env로 묶기"},
		{"jobs", "/jobs", "Job"},
		{"job-running", "/jobs/j-running", "Job · 실행 중"},
		{"job-failed", "/jobs/j-failed", "Job · 실패"},
	}
	type role struct{ user, label string }
	roles := []role{{"alice", "admin (모든 env)"}, {"vic", "dev operator · prod viewer"}}

	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(chrome),
		chromedp.WindowSize(1440, 1000), chromedp.Flag("ignore-certificate-errors", true))
	actx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()

	host := strings.TrimPrefix(base, "https://")
	var mu sync.Mutex
	var outside, problems, gallery []string
	add := func(file, caption string) {
		gallery = append(gallery, fmt.Sprintf(`<figure><a href="%s"><img src="%s" loading="lazy"></a><figcaption>%s</figcaption></figure>`,
			file, file, html.EscapeString(caption)))
	}
	// tab opens a browser tab with the theme set, watching for requests leaving the controller
	tab := func(theme, cookie string) (context.Context, context.CancelFunc) {
		ctx, cancel := chromedp.NewContext(actx)
		err := chromedp.Listen(ctx, func(ev any) {
			if ev, ok := ev.(*network.EventRequestWillBeSent); ok {
				u, err := url.Parse(ev.Request.URL)
				if err == nil && u.Scheme != "data" && u.Host != host {
					mu.Lock()
					outside = append(outside, ev.Request.URL)
					mu.Unlock()
				}
			}
		})
		if err == nil && cookie != "" {
			yes := true
			_, err = chromedp.Call(ctx, network.SetCookie, network.SetCookieParams{Name: "dba_session", Value: cookie,
				Domain: "localhost", Path: "/", Secure: &yes, HTTPOnly: &yes})
		}
		if err == nil {
			err = chromedp.Do(ctx, chromedp.Navigate(base+"/auth/login"))
		}
		if err == nil {
			_, err = chromedp.Run(ctx, chromedp.Evaluate[bool](fmt.Sprintf(`localStorage.setItem('dba.theme', %q), true`, theme)))
		}
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		return ctx, cancel
	}
	// shoot loads path, runs the steps and saves a full-page screenshot
	shoot := func(ctx context.Context, file, path string, steps ...chromedp.Action[chromedp.Void]) bool {
		all := append([]chromedp.Action[chromedp.Void]{chromedp.Navigate(base + path), chromedp.WaitReady(chromedp.CSS("body"))}, steps...)
		all = append(all, chromedp.Sleep(150*time.Millisecond))
		if err := chromedp.Do(ctx, all...); err != nil {
			t.Errorf("%s: %v", file, err)
			return false
		}
		errs, err := chromedp.Run(ctx, chromedp.Evaluate[[]string](`window.__errs || []`))
		if err != nil {
			t.Errorf("%s: %v", file, err)
		}
		for _, m := range errs {
			problems = append(problems, file+": "+m)
		}
		buf, err := chromedp.Run(ctx, chromedp.FullScreenshot(90))
		if err != nil {
			t.Errorf("%s: %v", file, err)
			return false
		}
		if err := os.WriteFile(filepath.Join(out, file), buf, 0o644); err != nil {
			t.Fatal(err)
		}
		return true
	}

	for _, theme := range []string{"light", "dark"} {
		ctx, cancel := tab(theme, "")
		if shoot(ctx, "login-"+theme+".jpg", "/auth/login") {
			add("login-"+theme+".jpg", "로그인 · "+theme)
		}
		cancel()
	}
	for _, ro := range roles {
		cookie := webSessionFor(t, e, ro.user)
		for _, theme := range []string{"light", "dark"} {
			ctx, cancel := tab(theme, cookie)
			for _, p := range pages {
				file := fmt.Sprintf("%s-%s-%s.jpg", p.name, ro.user, theme)
				if shoot(ctx, file, p.path) {
					add(file, p.title+" · "+ro.label+" · "+theme)
				}
			}
			if ro.user == "alice" { // the bulk dialog on two selected servers
				file := "servers-bulk-" + theme + ".jpg"
				if shoot(ctx, file, "/servers",
					chromedp.Click(chromedp.CSS(`input[data-host="db-prod-01"]`)),
					chromedp.Click(chromedp.CSS(`input[data-host="db-stg-01"]`)),
					chromedp.Click(chromedp.CSS(`button[data-bulk="agent_update"]`))) {
					add(file, "서버 · 여러 대 agent 업데이트 확인 창 · "+theme)
				}
			}
			cancel()
		}
	}

	idx := `<!doctype html><meta charset="utf-8"><title>dba-agent web UI screenshots</title>
<style>body{font-family:sans-serif;margin:20px;background:#eee}figure{display:inline-block;margin:8px;vertical-align:top;background:#fff;padding:6px}img{width:420px;border:1px solid #ccc}</style>
<h1>dba-agent web UI · ` + time.Now().Format("2006-01-02 15:04") + `</h1>` + strings.Join(gallery, "\n")
	if err := os.WriteFile(filepath.Join(out, "index.html"), []byte(idx), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("gallery: %s", filepath.Join(out, "index.html"))
	if len(outside) > 0 {
		t.Errorf("requests outside the controller (closed network): %v", outside)
	}
	if len(problems) > 0 {
		t.Errorf("page errors: %v", problems)
	}
}

func findChrome() string {
	for _, p := range []string{
		os.Getenv("CHROME_PATH"),
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
	} {
		if p != "" {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	for _, n := range []string{"google-chrome", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// webSessionFor creates a web account and a full session directly in the store and returns
// the cookie value: the login flow has its own test (TestWebLoginFlow).
func webSessionFor(t *testing.T, e *env, user string) string {
	t.Helper()
	now := time.Now()
	if _, err := e.store.GetWebUser(e.ctx, user); err != nil {
		if err := e.store.CreateWebUser(e.ctx, store.WebUser{User: user, PasswordHash: "x", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	raw := fmt.Sprintf("screenshot-%s-%d", user, now.UnixNano())
	sum := sha256.Sum256([]byte(raw))
	err := e.store.CreateWebSession(e.ctx, store.WebSession{IDHash: hex.EncodeToString(sum[:]), User: user,
		Stage: store.SessionFull, CSRF: "screenshot-csrf-token-0000000000000000000000", CreatedAt: now, LastSeen: now,
		ExpiresAt: now.Add(time.Hour), IP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// seedScreens fills the store with a small, varied server fleet: the states the pages
// must show (offline agent, late backup, failed and running jobs, old agent, expiring cert).
func seedScreens(t *testing.T, e *env) {
	t.Helper()
	ctx := e.ctx
	st := e.store
	now := time.Now()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []api.UserRole{
		{User: "alice", Env: api.EnvProd, Role: api.RoleAdmin}, {User: "alice", Env: api.EnvStg, Role: api.RoleAdmin},
		{User: "alice", Env: api.EnvDev, Role: api.RoleAdmin},
		{User: "vic", Env: api.EnvProd, Role: api.RoleViewer}, {User: "vic", Env: api.EnvDev, Role: api.RoleOperator},
	} {
		must(st.SetUserRole(ctx, r))
	}
	mysqlInv := func(ver string, binlog bool, exporterUp bool) api.Inventory {
		return api.Inventory{OSRelease: "Amazon Linux 2023.6.20250203", Kernel: "6.1.127",
			Instances: []api.Instance{{Engine: "mysql", Version: ver + "-1.DBA.amzn2023", Port: 3306, Active: true, Managed: true, Binlog: binlog}},
			Exporters: []api.ExporterStatus{{Name: "node_exporter", Port: 9100, Active: true, Enabled: true},
				{Name: "mysqld_exporter", Port: 9104, Active: exporterUp, Enabled: true}}}
	}
	type host struct {
		name    string
		env     api.Env
		version string
		seen    time.Duration
		offline bool
		cert    time.Duration
		inv     *api.Inventory
	}
	mi := func(v string, b, x bool) *api.Inventory { i := mysqlInv(v, b, x); return &i }
	mongo := api.Inventory{OSRelease: "Amazon Linux 2023.6.20250203",
		Instances: []api.Instance{{Engine: "mongodb", Version: "8.0.4-1.DBA.amzn2023", Port: 27017, Active: true, Managed: true}},
		Exporters: []api.ExporterStatus{{Name: "node_exporter", Port: 9100, Active: true, Enabled: true}, {Name: "mongodb_exporter", Port: 9216, Active: true, Enabled: true}}}
	hosts := []host{
		{"db-prod-01", api.EnvProd, "0.1.1", 12 * time.Second, false, 80 * 24 * time.Hour, mi("8.4.4", true, true)},
		{"db-prod-02", api.EnvProd, "0.1.1", 8 * time.Second, false, 80 * 24 * time.Hour, &mongo},
		{"db-stg-01", api.EnvStg, "0.1.1", 5 * time.Second, false, 11 * 24 * time.Hour, mi("8.4.4", true, false)},
		{"db-stg-restore", api.EnvStg, "0.1.1", 3 * time.Second, false, 80 * 24 * time.Hour, mi("8.4.4", false, true)},
		{"db-dev-01", api.EnvDev, "0.1.0", 14 * time.Minute, true, 60 * 24 * time.Hour, mi("8.4.3", true, true)},
		{"app-dev-02", api.EnvDev, "0.1.1", 4 * time.Second, false, 60 * 24 * time.Hour, nil},
	}
	for i, h := range hosts {
		id := fmt.Sprintf("agent-%02d", i+1)
		must(st.UpsertAgent(ctx, api.Agent{ID: id, Hostname: h.name, Env: h.env, OS: "linux", Arch: "amd64",
			AgentVersion: h.version, CertSerial: fmt.Sprintf("%x", i+1), CertNotAfter: now.Add(h.cert), EnrolledAt: now.Add(-30 * 24 * time.Hour)}))
		_, err := st.TouchAgent(ctx, id, api.HeartbeatRequest{AgentVersion: h.version, OS: "linux", Arch: "amd64",
			Address: fmt.Sprintf("10.0.1.%d", 11+i)}, now.Add(-h.seen))
		must(err)
		if h.offline {
			_, err := st.MarkAgentOffline(ctx, id, now, now.Add(-h.seen+5*time.Minute))
			must(err)
		}
		if h.inv != nil {
			must(st.SetInventory(ctx, id, *h.inv, now.Add(-time.Hour)))
		}
	}
	// policy: the restore test server does not back up
	must(st.PutBackupPolicy(ctx, func() api.BackupPolicy {
		p := api.DefaultBackupPolicy(api.EnvStg, "mysql")
		p.Hostname, p.Enabled, p.UpdatedBy, p.UpdatedAt = "db-stg-restore", false, "alice", now
		return p
	}()))
	backup := func(id, agent, host string, env api.Env, engine string, ago, took time.Duration, status string, verified bool) {
		start := now.Add(-ago)
		b := api.Backup{ID: id, AgentID: agent, Status: status, RecordedAt: start.Add(took),
			Manifest: api.Manifest{BackupID: id, Env: env, Hostname: host, Engine: engine, EngineVersion: "8.4.4-1.DBA",
				Tool: "mysqlsh", StartedAt: start, FinishedAt: start.Add(took), Consistent: true,
				DataBytes: 412 << 30, StoredBytes: 131 << 30, Objects: 2200}}
		if status == api.BackupFailed {
			b.Message = "mysqlsh: dump failed: disk quota exceeded"
		}
		if verified {
			v := start.Add(3 * time.Hour)
			b.VerifiedAt = &v
		}
		must(st.PutBackup(ctx, b))
	}
	backup("20261209T180000Z-a1", "agent-01", "db-prod-01", api.EnvProd, "mysql", 26*time.Hour+40*time.Minute, 39*time.Minute, api.BackupOK, true)
	backup("20261210T180000Z-a1", "agent-01", "db-prod-01", api.EnvProd, "mysql", 2*time.Hour+40*time.Minute, 41*time.Minute, api.BackupOK, false)
	backup("20261210T183000Z-b2", "agent-02", "db-prod-02", api.EnvProd, "mongodb", 2*time.Hour+10*time.Minute, 112*time.Minute, api.BackupOK, false)
	backup("20261210T190000Z-c3", "agent-03", "db-stg-01", api.EnvStg, "mysql", 1*time.Hour+40*time.Minute, 6*time.Minute, api.BackupOK, false)
	backup("20261209T180000Z-e5", "agent-05", "db-dev-01", api.EnvDev, "mysql", 30*time.Hour, 3*time.Minute, api.BackupOK, false)
	backup("20261210T180000Z-e5", "agent-05", "db-dev-01", api.EnvDev, "mysql", 5*time.Hour, 2*time.Minute, api.BackupFailed, false)

	job := func(id, agent, host string, env api.Env, typ, by string, ago time.Duration, params string, events []api.JobEvent, final api.JobState, msg string) {
		created := now.Add(-ago)
		j := api.Job{ID: id, Type: typ, AgentID: agent, Hostname: host, Env: env, State: api.JobPending, CreatedBy: by, CreatedAt: created}
		if params != "" {
			j.Params = json.RawMessage(params)
		}
		must(st.CreateJob(ctx, j))
		prev := api.JobPending
		for _, ev := range events {
			if ev.State != "" && ev.State != prev {
				_, err := st.UpdateJob(ctx, id, store.JobUpdate{From: prev, To: ev.State, Message: ev.Message, Time: ev.Time})
				must(err)
				prev = ev.State
			}
			must(st.AppendJobEvent(ctx, id, ev))
		}
		_ = final
		_ = msg
	}
	at := func(d time.Duration) time.Time { return now.Add(-d) }
	job("j-running", "agent-04", "db-stg-restore", api.EnvStg, "restore_test", "alice", 40*time.Minute,
		`{"engine":"mysql","source_host":"db-prod-01","source_env":"prod","backup_id":"20261210T180000Z-a1"}`,
		[]api.JobEvent{
			{State: api.JobAccepted, Time: at(40 * time.Minute)},
			{State: api.JobPrecheck, Message: "disk free 2.1 TB ≥ need 1.9 TB", Time: at(40 * time.Minute)},
			{State: api.JobRunning, Message: "mysqlsh loadDump threads=8", Time: at(39 * time.Minute)},
			{Message: "loadDump", Progress: 0.41, Time: at(20 * time.Minute)},
			{Message: "loadDump", Progress: 0.62, Time: at(2 * time.Minute)},
		}, "", "")
	job("j-failed", "agent-05", "db-dev-01", api.EnvDev, "update", "bob", 9*time.Hour, `{"engine":"mysql","version":"8.4.4"}`,
		[]api.JobEvent{
			{State: api.JobAccepted, Time: at(9 * time.Hour)},
			{State: api.JobPrecheck, Message: "checking disk and replication", Time: at(9 * time.Hour)},
			{State: api.JobFailed, Message: "precheck: /var/lib/mysql has 1.2 GB free, need 6 GB", Time: at(9*time.Hour - 2*time.Second)},
		}, "", "")
	job("j-ok", "agent-03", "db-stg-01", api.EnvStg, "backup", "alice", 2*time.Hour, `{"engine":"mysql"}`,
		[]api.JobEvent{
			{State: api.JobAccepted, Time: at(2 * time.Hour)},
			{State: api.JobPrecheck, Time: at(2 * time.Hour)},
			{State: api.JobRunning, Message: "mysqlsh dumpInstance", Time: at(2 * time.Hour)},
			{State: api.JobPostcheck, Time: at(2*time.Hour - 6*time.Minute)},
			{State: api.JobSucceeded, Message: "backup 20261210T190000Z-c3", Time: at(2*time.Hour - 6*time.Minute)},
		}, "", "")
	job("j-pending", "agent-01", "db-prod-01", api.EnvProd, "agent_update", "alice", time.Minute, ``, nil, "", "")
}

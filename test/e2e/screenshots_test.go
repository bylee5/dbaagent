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
	"github.com/bylee5/dbaagent/internal/configfile"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/mssqllog"
	"github.com/bylee5/dbaagent/internal/s3store/s3test"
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
	now := time.Now()

	out, _ := filepath.Abs(filepath.Join("out", "screenshots"))
	_ = os.RemoveAll(out)
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}

	type shot struct{ name, path, title string }
	myDiag, mgDiag := diagShotID(t, e, "db-prod-01"), diagShotID(t, e, "db-prod-02")
	pages := []shot{
		{"servers", "/servers", "서버"},
		{"servers-problems", "/servers?problem=offline&problem=backup&problem=cert&problem=exporter&problem=job", "서버 · 문제 있는 서버"},
		{"servers-grouped", "/servers?group=env", "서버 · env로 묶기"},
		{"servers-packages", "/servers?view=packages", "서버 · 패키지 보기"},
		{"server", "/servers/db-prod-01", "서버 상세"},
		{"server-edit", "/servers/db-prod-01/edit", "서버 수정"},
		{"server-review", "/servers/db-prod-01/review?a.mysql=update&a.node_exporter=update", "서버 수정 · 배포 확인"},
		{"packages", "/packages", "패키지"},
		{"changes", "/changes", "패키지 · 배포"},
		{"package", "/packages/node_exporter", "패키지 · node_exporter"},
		{"jobs", "/jobs", "패키지 · 실행이력"},
		{"job-running", "/jobs/j-running", "실행이력 · 실행 중"},
		{"job-failed", "/jobs/j-failed", "실행이력 · 실패"},
		{"job-upgrade-check", "/jobs/j-upcheck", "실행이력 · 메이저 업그레이드 점검"},
		{"server-edit-major", "/servers/db-prod-01/edit?a.mysql=major", "서버 수정 · 메이저 업그레이드"},
		{"backups", "/backups", "DB백업"},
		{"config", "/config?host=db-prod-01&engine=mysql", "파일백업 · 옵션별"},
		{"config-diff", "/config?host=db-prod-01&engine=mysql&view=diff", "파일백업 · 파일 diff"},
		{"alerts", "/alerts", "얼럿로그"},
		{"alert-rules", "/alerts/rules?env=prod", "얼럿설정"},
		{"audit", "/audit", "감사로그"},
		{"policies", "/policies", "백업정책"},
		{"policy-edit", "/policies?edit=prod//mysql", "백업정책 · 정책 수정"},
		{"schedule", "/policies?tab=schedules&schedule=stg-restore-test", "백업정책 · 예약 run"},
		{"schedule-new", "/policies?tab=schedules&new_schedule=1", "백업정책 · 예약 만들기"},
		{"file-policies", "/policies?tab=file", "백업정책 · 파일백업"},
		{"backup-new", "/backups/new?host=db-prod-01", "수동 DB백업"},
		{"restore-test", "/restore?test=1&source=db-prod-01&backup=20261210T180000Z-a1", "DB복구 · DB복구 시험"},
		{"restore", "/restore?backup=20261210T180000Z-a1", "DB복구 · DB백업 골라 둠"},
		{"server-windows", "/servers/win-db-01", "서버 상세 · Windows·MSSQL"},
		{"server-edit-windows", "/servers/win-db-01/edit", "서버 수정 · Windows"},
		{"backup-new-mssql", "/backups/new?host=win-db-01", "수동 DB백업 · MSSQL"},
		{"restore-mssql", "/restore?backup=20261210T160000Z-w7", "DB복구 · MSSQL"},
		{"policy-edit-mssql", "/policies?edit=prod/win-db-01/mssql", "백업정책 · MSSQL 정책 수정"},
		{"storage", "/storage", "스토리지"},
		{"storage-new", "/storage?new=1", "스토리지 · S3 저장소 추가"},
		{"diag", "/diag?host=db-prod-01", "서버진단 · 수집 목록"},
		{"diag-policies", "/diag?tab=policy", "서버진단 · 정책"},
		{"diag-policy", "/diag/policy?host=db-prod-01&engine=mysql", "서버진단 · 정책 수정"},
		{"diag-files", "/diag/" + myDiag, "서버진단 · 파일 목록"},
		{"diag-file", "/diag/" + myDiag + "?tab=files&file=2026_12_21_23_03_57-processlist", "서버진단 · 파일 보기"},
		{"diag-search", "/diag/" + myDiag + "?tab=search&q=Threads_running&context=1", "서버진단 · 검색"},
		{"diag-mongo", "/diag/" + mgDiag, "서버진단 · MongoDB 파일 목록"},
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
					chromedp.Click(chromedp.CSS(`button[data-bulk="agent_update"]`)),
					chromedp.WaitVisible(chromedp.CSS(`[data-rollout-review]`))) {
					add(file, "서버 · 여러 대 agent 업데이트 → 롤아웃 확인 · "+theme)
				}
				file = "backup-confirm-" + theme + ".jpg"
				if shoot(ctx, file, "/backups/new?host=db-prod-01",
					chromedp.SetValue(chromedp.CSS(`input[name=not_before]`), now.In(time.FixedZone("KST", 9*3600)).Add(7*24*time.Hour).Format("2006-01-02")+"T02:00"),
					chromedp.SendKeys(chromedp.CSS(`input[name=note]`), "스키마 변경 전"),
					chromedp.Click(chromedp.CSS(`button[data-next]`)),
					chromedp.WaitVisible(chromedp.CSS(`#confirm-dialog`))) {
					add(file, "수동 DB백업 · prod 확인 창 · "+theme)
				}
				// the 진단 scripts: a policy saved, then a capture started
				file = "diag-policy-saved-" + theme + ".jpg"
				if shoot(ctx, file, "/diag/policy?host=db-stg-01&engine=mysql",
					chromedp.Click(chromedp.CSS(`input[name=enabled]`)),
					// a preset picked in the first blank row fills its variable and values
					chromedp.SendKeys(chromedp.CSS(`tr[data-trigger]:nth-child(5) input[name=t_name]`), "row_lock_waits"),
					chromedp.WaitVisible(chromedp.JSPath(`[...document.querySelectorAll('input[name=t_var]')].filter(e => e.value === 'Innodb_row_lock_current_waits')`)),
					chromedp.Click(chromedp.CSS(`form[data-diag-policy] button[type=submit]`)),
					chromedp.WaitVisible(chromedp.CSS(`a[aria-current=page][href^="/diag?tab=policy"]`)),
					chromedp.WaitVisible(`//*[contains(text(), "Innodb_row_lock_current_waits")]`)) {
					add(file, "진단 · 정책 저장 뒤 목록 · "+theme)
				}
				file = "diag-capture-job-" + theme + ".jpg"
				if shoot(ctx, file, "/diag?host=db-stg-01",
					chromedp.SendKeys(chromedp.CSS(`form[data-diag-capture] input[name=note]`), "화면 시험"),
					chromedp.Click(chromedp.CSS(`form[data-diag-capture] button[type=submit]`)),
					chromedp.WaitVisible(chromedp.CSS(`[data-events]`))) {
					add(file, "진단 · 지금 수집 → 실행 · "+theme)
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
		Stage: store.SessionFull, CSRF: "screenshot-csrf-token-000000000000000000000", CreatedAt: now, LastSeen: now,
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
			// the repository has 8.4.5: an engine update for every MySQL host below it
			Packages: []api.InstalledPackage{{Name: "mysql", EVR: "2:" + ver + "-1.DBA.amzn2023", Arch: "x86_64", Latest: "2:8.4.5-1.DBA.amzn2023"},
				{Name: "mysql-shell", EVR: "2:9.1.0-1.DBA.amzn2023", Arch: "x86_64", Latest: "2:9.1.0-1.DBA.amzn2023"},
				// node_exporter has a newer build; mysqld_exporter is the newest
				{Name: "node-exporter", EVR: "1.8.2-1.DBA.amzn2023", Arch: "x86_64", Latest: "1.9.1-1.DBA.amzn2023"},
				{Name: "mysqld-exporter", EVR: "0.16.0-1.DBA.amzn2023", Arch: "x86_64", Latest: "0.16.0-1.DBA.amzn2023"}},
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
		Packages: []api.InstalledPackage{{Name: "mongodb", EVR: "2:8.0.4-1.DBA.amzn2023", Latest: "2:8.0.4-1.DBA.amzn2023"},
			{Name: "mongodb-tools", EVR: "2:100.10.0-1.DBA.amzn2023", Latest: "2:100.14.0-1.DBA.amzn2023"},
			{Name: "mongosh", EVR: "2:2.3.1-1.DBA.amzn2023", Latest: "2:2.5.0-1.DBA.amzn2023"},
			{Name: "node-exporter", EVR: "1.9.1-1.DBA.amzn2023", Latest: "1.9.1-1.DBA.amzn2023"},
			{Name: "mongodb-exporter", EVR: "0.43.0-1.DBA.amzn2023", Latest: "0.44.0-1.DBA.amzn2023"}},
		Exporters: []api.ExporterStatus{{Name: "mongodb_exporter", Port: 9216, Active: true, Enabled: true}},
		// node_exporter is not installed here but the repository has it
		Available: []api.AvailablePackage{{Name: "node-exporter", Repo: "node-exporter1", Latest: "2:1.9.1-1.DBA.amzn2023"}}}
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
				DataBytes: 412 << 30, StoredBytes: 131 << 30, Objects: 2200, Bucket: "dba-backups",
				// hourly binlog files numbered back from 1000 (see the bucket below)
				Position: api.BackupPosition{ServerUUID: "uuid-" + host, BinlogFile: fmt.Sprintf("mysql-bin.%06d", 1000-int(ago.Hours()))}}}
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
	for d := 2; d <= 6; d++ { // older daily backups: the PITR bars' full-backup ticks
		ago := time.Duration(d)*24*time.Hour + 2*time.Hour + 40*time.Minute
		backup(fmt.Sprintf("old-%d-a1", d), "agent-01", "db-prod-01", api.EnvProd, "mysql", ago, 40*time.Minute, api.BackupOK, false)
		backup(fmt.Sprintf("old-%d-c3", d), "agent-03", "db-stg-01", api.EnvStg, "mysql", ago-time.Hour, 6*time.Minute, api.BackupOK, false)
		backup(fmt.Sprintf("old-%d-e5", d), "agent-05", "db-dev-01", api.EnvDev, "mysql", ago+time.Hour, 3*time.Minute, api.BackupOK, false)
	}
	// the bucket: hourly binlog files; db-stg-01 lost some hours three days ago, db-dev-01
	// stopped shipping when it went offline
	s3 := s3test.New(t)
	e.srv.SetBucket(s3.Store(t, "dba-backups"))
	// my.cnf of db-prod-01: installed by a job, changed by an update, then edited by hand
	cnf := []string{
		"[mysqld]\ndatadir = /data/mysql\nmax_connections = 300\nlog_bin = /data/mysql/binlog/mysql-bin\n\n[client]\npassword = ***\n",
		"[mysqld]\ndatadir = /data/mysql\nmax_connections = 300\ninnodb_buffer_pool_size = 48G\nlog_bin = /data/mysql/binlog/mysql-bin\n\n[client]\npassword = ***\n",
		"[mysqld]\ndatadir = /data/mysql\nmax_connections = 321\ninnodb_buffer_pool_size = 48G\nlog_bin = /data/mysql/binlog/mysql-bin\nslow_query_log_file = /data/mysql/log/slow.log\n\n[client]\npassword = ***\n",
	}
	prefix := configfile.Prefix("prod", "db-prod-01", "mysql")
	for i, c := range cnf {
		at := now.Add(-time.Duration(3-i) * 24 * time.Hour * time.Duration(5-2*i)).Truncate(time.Second)
		sha := configfile.SHA256(c)
		snap := api.ConfigSnapshot{Engine: "mysql", Path: "/etc/my.cnf", SHA256: sha, Size: int64(len(c)), Mode: "0644",
			MTime: at, DetectedAt: at, CheckedAt: now, Change: []string{api.ConfigInitial, api.ConfigModified, api.ConfigModified}[i],
			JobID: []string{"j-install", "j-update", ""}[i], Content: c, Key: configfile.HistoryKey(prefix, at, sha)}
		b, _ := json.Marshal(snap)
		s3.Put("dba-backups", snap.Key, b, at)
		if i == len(cnf)-1 {
			s3.Put("dba-backups", configfile.CurrentKey(prefix), b, now)
		}
	}
	for _, h := range []struct {
		host string
		env  api.Env
		hole []int
		stop time.Duration
	}{{"db-prod-01", api.EnvProd, nil, 20 * time.Second}, {"db-stg-01", api.EnvStg, []int{928, 929, 930, 931, 932}, 40 * time.Second},
		{"db-dev-01", api.EnvDev, nil, 14 * time.Minute}} {
		skip := map[int]bool{}
		for _, n := range h.hole {
			skip[n] = true
		}
		for n := 1000 - 8*24; n <= 1000; n++ {
			mod := now.Add(-time.Duration(1000-n-1) * time.Hour)
			if last := now.Add(-h.stop); mod.After(last) {
				mod = last
			}
			if skip[n] {
				continue
			}
			s3.Put("dba-backups", fmt.Sprintf("backups/%s/%s/mysql/binlog/uuid-%s/mysql-bin.%06d", h.env, h.host, h.host, n), []byte("x"), mod)
		}
	}

	// a Windows server with SQL Server (docs/windows-mssql.md): a native backup of three
	// databases, shop's log chain in the bucket, crm's chain not started yet
	must(st.UpsertAgent(ctx, api.Agent{ID: "agent-07", Hostname: "win-db-01", Env: api.EnvProd, OS: "windows", Arch: "amd64",
		AgentVersion: "0.1.1", CertSerial: "7", CertNotAfter: now.Add(80 * 24 * time.Hour), EnrolledAt: now.Add(-10 * 24 * time.Hour)}))
	_, err := st.TouchAgent(ctx, "agent-07", api.HeartbeatRequest{AgentVersion: "0.1.1", OS: "windows", Arch: "amd64", Address: "10.0.2.21"}, now.Add(-6*time.Second))
	must(err)
	msDBs := []api.InstanceDB{{Name: "shop", Recovery: "FULL", State: "ONLINE", SizeMB: 182 << 10},
		{Name: "crm", Recovery: "FULL", State: "ONLINE", SizeMB: 24 << 10}, {Name: "stats", Recovery: "SIMPLE", State: "ONLINE", SizeMB: 3 << 10}}
	must(st.SetInventory(ctx, "agent-07", api.Inventory{OSRelease: "Windows Server 2022 Standard 21H2 (20348.2966)",
		Instances: []api.Instance{{Engine: "mssql", Name: "MSSQLSERVER", Edition: "Standard Edition (64-bit)", Version: "16.0.4175.1",
			Port: 1433, Active: true, Managed: true, Databases: msDBs}},
		Packages: []api.InstalledPackage{{Name: "windows-exporter", EVR: "0.30.4", Arch: "x86_64", Latest: "0.31.1"},
			{Name: "sql-exporter", EVR: "0.17.1", Arch: "x86_64", Latest: "0.17.1"}},
		Exporters: []api.ExporterStatus{{Name: "windows_exporter", Port: 9182, Active: true, Enabled: true},
			{Name: "sql_exporter", Port: 9399, Active: true, Enabled: true}}}, now.Add(-time.Hour)))
	{
		start := now.Add(-3 * time.Hour).Truncate(time.Second)
		end := start.Add(52 * time.Minute)
		var mdb []api.ManifestDB
		for i, d := range msDBs {
			base := int64(100000000 * (i + 1))
			mdb = append(mdb, api.ManifestDB{Name: d.Name, Recovery: d.Recovery, Size: d.SizeMB << 20,
				FirstLSN: fmt.Sprint(base), LastLSN: fmt.Sprint(base + 500), CheckpointLSN: fmt.Sprint(base), DatabaseBackupLSN: "0"})
		}
		must(st.PutBackup(ctx, api.Backup{ID: "20261210T160000Z-w7", AgentID: "agent-07", Status: api.BackupOK, RecordedAt: end,
			Manifest: api.Manifest{BackupID: "20261210T160000Z-w7", Env: api.EnvProd, Hostname: "win-db-01", Engine: "mssql",
				EngineVersion: "16.0.4175.1", Tool: "sqlserver", Method: api.MethodNative, StartedAt: start, FinishedAt: end, Consistent: true,
				DataBytes: 209 << 30, StoredBytes: 61 << 30, Objects: 24, Bucket: "dba-backups", Databases: mdb}}))
		prefix := mssqllog.Prefix("prod", "win-db-01", "shop")
		for i := 0; end.Add(time.Duration(i+1) * 15 * time.Minute).Before(now); i++ {
			first, last := int64(100000000+i*1000), int64(100000000+(i+1)*1000)
			at := end.Add(time.Duration(i+1) * 15 * time.Minute)
			s3.Put("dba-backups", mssqllog.Key(prefix, at, fmt.Sprint(first), fmt.Sprint(last)), []byte("x"), at)
		}
	}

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
	// a major upgrade check that found a removed option (docs/major-upgrade.md 4)
	job("j-upcheck", "agent-03", "db-stg-01", api.EnvStg, "upgrade_check", "alice", 3*time.Hour, `{"program":"mysql","repo":"mysql97"}`,
		[]api.JobEvent{
			{State: api.JobAccepted, Time: at(3 * time.Hour)},
			{State: api.JobPrecheck, Time: at(3 * time.Hour)},
			{State: api.JobRunning, Message: "checking", Progress: 0.1, Time: at(3 * time.Hour)},
		}, "", "")
	upRes, _ := json.Marshal(api.MajorResult{Program: "mysql", Package: "mysql", From: "2:8.4.13-1.DBA", To: "2:9.7.4.1-8.DBA",
		FromRepo: "mysql84", ToRepo: "mysql97", Findings: []api.UpgradeFinding{
			{Level: api.FindingOK, Code: "path", Message: "mysql84 → mysql97"},
			{Level: api.FindingOK, Code: "target", Message: "mysql 2:8.4.13-1.DBA → 2:9.7.4.1-8.DBA"},
			{Level: api.FindingOK, Code: "disk", Message: "/var/lib/dba-agent/tmp: 114731 MiB free"},
			{Level: api.FindingOK, Code: "running", Message: "mysqld.service runs"},
			{Level: api.FindingOK, Code: "tool_compat", Message: "the installed backup tool fits 9.7.4.1"},
			{Level: api.FindingWarn, Code: "upgrade_checker", Message: "System variable check for deprecation, removal, changes in defaults values or invalid values. (sysVars): 19 problem(s): authentication_ldap_sasl_auth_method_name: default value changed from SCRAM-SHA-1 to SCRAM-SHA-256..; …"},
			{Level: api.FindingOK, Code: "upgrade_checker", Message: "upgrade checker for 9.7.4.1: 0 errors, 19 warnings, 0 notices"},
			{Level: api.FindingBlock, Code: "config", Message: "mysqld 9.7.4.1 does not accept /etc/mysql/my.cnf: [ERROR] [MY-000067] [Server] unknown variable 'mysql_native_password=ON'.; [ERROR] [MY-010119] [Server] Aborting"},
		}})
	_, err = st.UpdateJob(ctx, "j-upcheck", store.JobUpdate{From: api.JobRunning, To: api.JobPostcheck, Time: at(3*time.Hour - 40*time.Second)})
	must(err)
	_, err = st.UpdateJob(ctx, "j-upcheck", store.JobUpdate{From: api.JobPostcheck, To: api.JobSucceeded, Result: upRes, Time: at(3*time.Hour - 40*time.Second)})
	must(err)
	job("j-ok", "agent-03", "db-stg-01", api.EnvStg, "backup", "alice", 2*time.Hour, `{"engine":"mysql"}`,
		[]api.JobEvent{
			{State: api.JobAccepted, Time: at(2 * time.Hour)},
			{State: api.JobPrecheck, Time: at(2 * time.Hour)},
			{State: api.JobRunning, Message: "mysqlsh dumpInstance", Time: at(2 * time.Hour)},
			{State: api.JobPostcheck, Time: at(2*time.Hour - 6*time.Minute)},
			{State: api.JobSucceeded, Message: "backup 20261210T190000Z-c3", Time: at(2*time.Hour - 6*time.Minute)},
		}, "", "")
	job("j-pending", "agent-01", "db-prod-01", api.EnvProd, "agent_update", "alice", time.Minute, ``, nil, "", "")

	// a pkg_versions job that just finished: the new job page reuses it for its version list
	res, _ := json.Marshal(api.PkgVersionsResult{Repo: "mysql84", Name: "mysql", Installed: "2:8.4.4-1.DBA.amzn2023", Versions: []api.PkgVersion{
		{EVR: "2:8.4.3-1.DBA.amzn2023", Arch: "x86_64", Backup: &api.BackupCompat{OK: true, Tool: "2:8.4.3-1.DBA"}},
		{EVR: "2:8.4.4-1.DBA.amzn2023", Arch: "x86_64", Backup: &api.BackupCompat{OK: true, Tool: "2:8.4.4-1.DBA"}},
		{EVR: "2:8.4.5-1.DBA.amzn2023", Arch: "x86_64", Backup: &api.BackupCompat{OK: true, Tool: "2:8.4.5-1.DBA"}},
		{EVR: "2:8.4.6-1.DBA.amzn2023", Arch: "x86_64", Backup: &api.BackupCompat{Need: "mysql-shell >= 8.4.6 from mysqlsh", Reason: "no mysql-shell build for 8.4.6"}},
	}})
	must(st.CreateJob(ctx, api.Job{ID: "j-versions", Type: "pkg_versions", AgentID: "agent-01", Hostname: "db-prod-01", Env: api.EnvProd,
		Params: json.RawMessage(`{"repo":"mysql84"}`), State: api.JobPending, CreatedBy: "alice", CreatedAt: at(2 * time.Minute)}))
	prev := api.JobPending
	for _, s := range []api.JobState{api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck, api.JobSucceeded} {
		u := store.JobUpdate{From: prev, To: s, Time: at(time.Minute)}
		if s == api.JobSucceeded {
			u.Result = res
		}
		_, err := st.UpdateJob(ctx, "j-versions", u)
		must(err)
		prev = s
	}

	// policies: prod's own default and a host override, besides db-stg-restore's above
	pol := func(env api.Env, host, engine, cron string, threads, d, w, m, logs int, by string, ago time.Duration) {
		must(st.PutBackupPolicy(ctx, api.BackupPolicy{Env: env, Hostname: host, Engine: engine, Enabled: true, Cron: cron, TZ: "Asia/Seoul",
			Threads: threads, Retention: api.Retention{Daily: d, Weekly: w, Monthly: m}, BinlogDays: logs, UpdatedBy: by, UpdatedAt: now.Add(-ago)}))
	}
	pol(api.EnvProd, "", "mysql", "0 3 * * *", 8, 7, 4, 6, 14, "alice", 20*24*time.Hour)
	pol(api.EnvProd, "db-prod-02", "mongodb", "30 3 * * *", 4, 7, 4, 6, 14, "alice", 20*24*time.Hour)
	pol(api.EnvDev, "", "mysql", "0 3 * * *", 2, 3, 0, 0, 3, "bob", 69*24*time.Hour)

	// schedules: a nightly restore test with a run in progress, a prod update next week, and
	// a dev agent update that halted
	kst := time.FixedZone("KST", 9*3600)
	tomorrow4 := time.Date(now.In(kst).Year(), now.In(kst).Month(), now.In(kst).Day()+1, 4, 0, 0, 0, kst)
	sched := func(sc api.Schedule, fired time.Time, status string, jobs []api.Job) {
		sc.TZ, sc.Window, sc.Misfire, sc.Enabled, sc.CreatedAt = "Asia/Seoul", 4*time.Hour, api.MisfireSkip, true, now.Add(-10*24*time.Hour)
		next := *sc.NextRunAt
		if !fired.IsZero() {
			sc.NextRunAt = &fired
		}
		must(st.CreateSchedule(ctx, sc))
		if fired.IsZero() {
			return
		}
		var nn *time.Time
		if sc.Kind == api.ScheduleCron {
			nn = &next
		}
		runID := "r-" + sc.ID
		for i := range jobs {
			jobs[i].ScheduleID, jobs[i].RunID = sc.ID, runID
		}
		must(st.FireSchedule(ctx, store.Fire{ScheduleID: sc.ID, ExpectedNext: fired, NewNext: nn, Jobs: jobs,
			Run: api.ScheduleRun{ID: runID, ScheduleID: sc.ID, RunAt: fired, FiredAt: fired, Status: status, MaxParallel: sc.MaxParallel, HaltOnFailure: sc.HaltOnFailure}}))
	}
	sched(api.Schedule{ID: "s-stg-rt", Name: "stg-restore-test", Kind: api.ScheduleCron, Cron: "0 4 * * *", JobType: "restore_test",
		Params: json.RawMessage(`{"engine":"mysql","source_host":"db-prod-01","source_env":"prod"}`),
		Target: api.Target{Env: api.EnvStg, Hosts: []string{"db-stg-restore"}}, MaxParallel: 1, HaltOnFailure: true, CreatedBy: "alice", NextRunAt: &tomorrow4},
		tomorrow4.Add(-24*time.Hour), api.RunStarted, []api.Job{{ID: "j-sched-rt", Type: "restore_test", AgentID: "agent-04", Hostname: "db-stg-restore",
			Env: api.EnvStg, State: api.JobPending, CreatedBy: "schedule", CreatedAt: tomorrow4.Add(-24 * time.Hour),
			Params: json.RawMessage(`{"engine":"mysql","source_host":"db-prod-01","source_env":"prod"}`)}})
	week := tomorrow4.Add(6*24*time.Hour - 2*time.Hour)
	sched(api.Schedule{ID: "s-prod-up", Name: "prod-mysql-8.4.5", Kind: api.ScheduleOnce, RunAt: &week, JobType: "update",
		Params: json.RawMessage(`{"engine":"mysql","version":"8.4.5"}`), Target: api.Target{Env: api.EnvProd},
		MaxParallel: 1, HaltOnFailure: true, CreatedBy: "alice", NextRunAt: &week}, time.Time{}, "", nil)
	past := now.Add(-9 * 24 * time.Hour).Truncate(time.Hour)
	sched(api.Schedule{ID: "s-dev-agent", Name: "dev-agent-0.1.1", Kind: api.ScheduleOnce, RunAt: &past, JobType: "agent_update",
		Target: api.Target{Env: api.EnvDev}, MaxParallel: 2, HaltOnFailure: true, CreatedBy: "bob", NextRunAt: &past}, past, api.RunHalted, nil)
	must(st.SetScheduleEnabled(ctx, "s-dev-agent", false, nil))

	for _, a := range []store.AuditEntry{
		{Time: at(30 * time.Hour), Actor: "alice", Action: "secret.read", Target: "db-prod-01", Env: api.EnvProd, Params: json.RawMessage(`{"name":"mysql-root","version":3}`)},
		{Time: at(20 * time.Hour), Actor: "carol", Action: "web.login_failed", Target: "carol", Params: json.RawMessage(`{"stage":"password","via":"web","ip":"10.20.3.77"}`)},
		{Time: at(20 * time.Hour), Actor: "carol", Action: "web.lock", Target: "carol", Params: json.RawMessage(`{"until":"2026-12-09T09:18:27Z","via":"web","ip":"10.20.3.77"}`)},
		{Time: at(9 * time.Hour), Actor: "bob", Action: "job.create", Target: "db-dev-01", Env: api.EnvDev, Params: json.RawMessage(`{"type":"update","job":"j-failed","via":"web","ip":"10.20.3.12"}`)},
		{Time: at(3 * time.Hour), Actor: "agent:db-prod-01", Action: "config.changed", Target: "db-prod-01", Env: api.EnvProd, Params: json.RawMessage(`{"change":"modified","summary":"~ max_connections=300→321, + slow_query_log_file"}`)},
		{Time: at(40 * time.Minute), Actor: "alice", Action: "job.create", Target: "db-stg-restore", Env: api.EnvStg, Params: json.RawMessage(`{"type":"restore_test","job":"j-running"}`)},
		{Time: at(time.Minute), Actor: "alice", Action: "job.create", Target: "db-prod-01", Env: api.EnvProd, Params: json.RawMessage(`{"type":"agent_update","job":"j-pending","confirm":"db-prod-01","via":"web","ip":"10.20.3.41"}`)},
	} {
		must(st.AppendAudit(ctx, a))
	}
	seedDiag(t, e)
}

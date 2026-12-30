package e2e

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/chromedp"

	"github.com/bylee5/dbaagent/internal/agent"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// TestServerChangeWeb walks the server edit screens in a real browser (docs/server-edit.md 2):
// server list → detail → edit (versions from a pkg_versions job) → review → apply → progress.
// The pages are photographed into out/server-edit.
func TestServerChangeWeb(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium found")
	}
	e := startController(t)
	base := e.startWeb(t)
	if err := e.op.SetRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvStg, Role: api.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	fake := &fakePkg{
		repos: map[string][]pkgmgr.NEVRA{
			"node-exporter1": {build("node-exporter", "1.8.2"), build("node-exporter", "1.9.1")},
			"dba-agent1":     {build("dba-agent", "0.1.0")},
			"mongosh2":       {build("mongosh", "2.14.3")},
		},
		installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "0.1.0"), "mongodb": build("mongodb", "8.3.16")},
	}
	sys := &fakeSystemd{pkg: fake}
	cfg := e.agentConfig(t, "db-web", api.EnvStg)
	actx0, stop := context.WithCancel(e.ctx)
	done := make(chan error, 1)
	go func() {
		done <- agent.RunWith(actx0, cfg, logger(), agent.Options{GOOS: "linux", Packages: fake, System: sys,
			Probe:    func(context.Context, int) error { return nil },
			ToolExec: func(context.Context, string, ...string) ([]byte, error) { return []byte("2.14.3\n"), nil }})
	}()
	t.Cleanup(func() { stop(); <-done })
	waitInventory(t, e, "db-web", func(i *api.Inventory) bool { return len(i.Packages) > 0 })

	out, _ := filepath.Abs(filepath.Join("out", "server-edit"))
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(chrome),
		chromedp.Flag("ignore-certificate-errors", true), chromedp.WindowSize(1400, 900))
	actx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()
	ctx, cancel := chromedp.NewContext(actx)
	defer cancel()
	ctx, cancel = context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	yes := true
	if _, err := chromedp.Call(ctx, network.SetCookie, network.SetCookieParams{Name: "dba_session",
		Value: webSessionFor(t, e, "alice"), Domain: "localhost", Path: "/", Secure: &yes, HTTPOnly: &yes}); err != nil {
		t.Fatal(err)
	}

	eval := func(js string) string {
		t.Helper()
		s, err := chromedp.Run(ctx, chromedp.Evaluate[string](js))
		if err != nil {
			t.Fatalf("%s: %v", js, err)
		}
		return s
	}
	body := func() string {
		t.Helper()
		// a page that is loading has no body, or only part of it, yet
		for i := 0; i < 50 && eval(`document.readyState === 'complete' && document.body ? 'y' : ''`) != "y"; i++ {
			time.Sleep(100 * time.Millisecond)
		}
		return eval(`document.body ? document.body.innerText : ''`)
	}
	do := func(acts ...chromedp.Action[chromedp.Void]) {
		t.Helper()
		if err := chromedp.Do(ctx, acts...); err != nil {
			t.Fatalf("at %s: %v: %.400s", eval(`location.pathname`), err, body())
		}
	}
	// until waits for a JavaScript condition
	until := func(what, js string) {
		t.Helper()
		for i := 0; i < 200; i++ {
			if eval(`(`+js+`) ? 'y' : ''`) == "y" {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("%s: at %s: %.600s", what, eval(`location.pathname`), body())
	}
	shoot := func(name string) {
		t.Helper()
		errs := eval(`(window.__errs || []).join('\n')`)
		if errs != "" {
			t.Errorf("%s: page errors: %s", name, errs)
		}
		buf, err := chromedp.Run(ctx, chromedp.FullScreenshot(90))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(out, name+".png"), buf, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// ① detail, from the server list
	do(chromedp.Navigate(base+"/servers"), chromedp.WaitVisible(chromedp.CSS(`a[href="/servers/db-web"]`)),
		chromedp.Click(chromedp.CSS(`a[href="/servers/db-web"]`)))
	until("detail", `location.pathname === '/servers/db-web' && document.body.innerText.includes('node_exporter')`)
	if b := body(); !strings.Contains(b, "03:00-06:00") || !strings.Contains(b, "mongodb") {
		t.Fatalf("detail: %.800s", b)
	}
	shoot("1-detail")

	// ② edit: install node_exporter 1.8.2 from the version list the agent sent
	do(chromedp.Click(chromedp.CSS(`a[href="/servers/db-web/edit"]`)))
	until("edit", `location.pathname === '/servers/db-web/edit'`)
	// the list comes from the inventory, without asking the agent (docs/server-maintenance.md 5)
	until("versions", `[...document.querySelectorAll('select[name="v.node_exporter"] option')].some(o => o.value.includes('1.8.2'))`)
	if v := eval(`(JSON.parse(document.querySelector('[data-edit]').dataset.versions)['node-exporter1'] || {versions: []}).versions.map(v => v.evr).join(' ')`); !strings.Contains(v, "1.8.2") || !strings.Contains(v, "1.9.1") {
		t.Errorf("node-exporter1 not in the page's version lists: %q", v)
	}
	eval(`(() => { const a = document.querySelector('select[name="a.node_exporter"]'); a.value = 'install';
		a.dispatchEvent(new Event('change', {bubbles: true}));
		const v = document.querySelector('select[name="v.node_exporter"]');
		v.value = [...v.options].find(o => o.value.includes('1.8.2')).value;
		v.dispatchEvent(new Event('change', {bubbles: true})); return ''; })()`)
	if d := eval(`String(document.querySelector('select[name="v.mongosh"]').disabled)`); d != "true" {
		t.Errorf("version select of a kept program is enabled")
	}
	shoot("2-edit")
	do(chromedp.Click(chromedp.CSS(`form[data-edit] button.primary`)))

	// ③ review: both start times, the steps, the command
	until("review", `location.pathname === '/servers/db-web/review'`)
	b := body()
	for _, want := range []string{"node_exporter", "설치", "1.8.2", "즉시 적용", "다음 유지관리 시간", "dbactl change apply --host db-web", "변경 전 파일백업"} {
		if !strings.Contains(b, want) {
			t.Fatalf("review lacks %q: %.1200s", want, b)
		}
	}
	shoot("3-review")
	// the file backup step goes with the checkbox (docs/conf-backup-redesign.md 4.2)
	do(chromedp.Click(chromedp.CSS(`input[name=conf_backup]`)))
	if got := eval(`document.querySelector('[data-conf-step]').hidden + ' ' + [...document.querySelectorAll('[data-cmd-for]')].every(c => c.textContent.includes('--no-conf-backup'))`); got != "true true" {
		t.Fatalf("unchecked: %s", got)
	}
	do(chromedp.Click(chromedp.CSS(`input[name=conf_backup]`)))
	do(chromedp.Click(chromedp.CSS(`input[name=when][value=now]`)), chromedp.Click(chromedp.CSS(`[data-apply-btn]`)))

	// ④ progress: refreshed live until the change is done
	until("change page", `location.pathname.startsWith('/changes/')`)
	until("succeeded", `document.body.innerText.includes('성공') && !document.querySelector('[data-live]') && !document.querySelector('[data-cancel-change]')`)
	shoot("4-change")
	if fake.installed["node-exporter"].Version != "1.8.2" {
		t.Fatalf("installed: %+v", fake.installed["node-exporter"])
	}

	// the detail page lists the change; a stop shows the exporter as stopped
	do(chromedp.Navigate(base + "/servers/db-web"))
	until("detail lists change", `document.body.innerText.includes('node_exporter 설치')`)
	shoot("5-detail-after")

	// the package view of the server list (docs/package-view.md 3): every package, installed
	// or not, and a filter by package state
	do(chromedp.Navigate(base + "/servers?view=packages"))
	until("package view", `document.querySelector('table.pk')`)
	cells := eval(`[...document.querySelectorAll('table.pk tbody tr')].find(r => r.innerText.includes('db-web')).innerText`)
	for _, want := range []string{"8.3.16", "1.8.2", "○"} { // mysql and mongodb have a column each
		if !strings.Contains(cells, want) {
			t.Fatalf("package row lacks %q: %q", want, cells)
		}
	}
	if eval(`String(document.querySelectorAll('table.pk tbody tr .na').length > 0)`) != "true" {
		t.Error("no not-applicable cell (mysql tools on a MongoDB server)")
	}
	shoot("5b-servers-packages")
	do(chromedp.Navigate(base + "/servers?view=packages&pkg=node_exporter&pst=missing"))
	until("package filter", `document.readyState === 'complete' && document.querySelector('table.pk')`)
	if eval(`document.querySelector('table.pk a[href="/servers/db-web"]') ? 'y' : ''`) != "" {
		t.Fatal("db-web listed as missing node_exporter after installing it")
	}
	do(chromedp.Navigate(base + "/servers?view=packages&pkg=mongosh&pst=missing"))
	until("package filter 2", `document.querySelector('table.pk a[href="/servers/db-web"]')`)

	// pending maintenance (docs/server-maintenance.md 4): node_exporter 1.8.2 → 1.9.1, the
	// recommended version first; the buttons go to the review with the start time chosen
	if _, err := e.op.Recommend(e.ctx, api.RecommendRequest{Program: "node_exporter", Version: "1.9.1"}); err != nil {
		t.Fatal(err)
	}
	do(chromedp.Navigate(base + "/servers/db-web"))
	until("pending", `document.querySelector('[data-pending] input[name="a.node_exporter"]')`)
	if b := body(); !strings.Contains(b, "사용 가능") || !strings.Contains(b, "1.9.1 · 최신 · 권장") || !strings.Contains(b, "다음 유지관리") {
		t.Fatalf("pending: %.1500s", b)
	}
	if eval(`String(document.querySelector('[data-pending-go]').disabled)`) != "true" {
		t.Error("apply enabled with nothing picked")
	}
	shoot("5c-detail-pending")
	eval(`(() => { const c = document.querySelector('[data-pending] input[name="a.node_exporter"]'); c.checked = true;
		c.dispatchEvent(new Event('change', {bubbles: true})); return ''; })()`)
	do(chromedp.Click(chromedp.CSS(`[data-pending-go][value=maintenance]`)))
	until("pending review", `location.pathname === '/servers/db-web/review'`)
	if b := body(); !strings.Contains(b, "업그레이드") || !strings.Contains(b, "1.9.1") ||
		eval(`String(document.querySelector('input[name=when][value=maintenance]').checked)`) != "true" {
		t.Fatalf("pending review: %.1200s", b)
	}
	// the package page shows the recommendation
	do(chromedp.Navigate(base + "/packages/node_exporter"))
	until("recommendation", `document.body.innerText.includes('권장 버전') && document.body.innerText.includes('node-exporter1')`)
	shoot("5d-package-recommended")

	// the maintenance window, on the detail page: a stop for the next window waits, and can be
	// canceled
	// a day two days ahead (KST), so that the window is never the one running now
	day := time.Now().In(time.FixedZone("KST", 9*3600)).AddDate(0, 0, 2).Weekday()
	dayKey := []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}[day]
	dayKo := []string{"일", "월", "화", "수", "목", "금", "토"}[day]
	do(chromedp.Navigate(base + "/servers/db-web"))
	until("detail 2", `document.querySelector('[data-maint-edit]')`)
	eval(`(() => { document.querySelector('[data-maint-edit]').click();
		const w = document.querySelector('[data-maint] input[name=window]'); w.value = '` + dayKey + ` 02:00-04:30';
		document.querySelector('[data-maint] button[type=submit]').click(); return ''; })()`)
	until("window saved", `document.body.innerText.includes('`+dayKo+` 02:00-04:30')`)
	do(chromedp.Navigate(base + "/servers/db-web/edit"))
	until("edit 2", `document.querySelector('select[name="a.node_exporter"]')`)
	eval(`(() => { const a = document.querySelector('select[name="a.node_exporter"]'); a.value = 'stop';
		a.dispatchEvent(new Event('change', {bubbles: true})); return ''; })()`)
	do(chromedp.Click(chromedp.CSS(`form[data-edit] button.primary`)))
	until("review 2", `location.pathname === '/servers/db-web/review'`)
	if b := body(); !strings.Contains(b, "중지") || !strings.Contains(b, "02:00") {
		t.Fatalf("review 2: %.1200s", b)
	}
	do(chromedp.Click(chromedp.CSS(`input[name=when][value=maintenance]`)), chromedp.Click(chromedp.CSS(`[data-apply-btn]`)))
	until("waiting", `location.pathname.startsWith('/changes/') && document.body.innerText.includes('대기') && document.body.innerText.includes('에 시작합니다')`)
	shoot("6-change-waiting")
	eval(`(() => { window.confirm = () => true; document.querySelector('[data-cancel-change]').click(); return ''; })()`)
	until("canceled", `document.body.innerText.includes('취소됨') && !document.querySelector('[data-cancel-change]')`)
	shoot("7-change-canceled")
	if !sys.enabled["node_exporter.service"] {
		t.Fatal("canceled stop ran")
	}

	// a stop that ran: a gray "중지됨" chip on the server list and no problem
	c, err := e.op.CreateChange(e.ctx, api.ChangeRequest{Hostname: "db-web", When: api.ChangeNow,
		Items: []api.ChangeItem{{Program: "node_exporter", Action: "stop"}}})
	if err != nil {
		t.Fatal(err)
	}
	if c = waitChange(t, e, c.ID); c.State != api.ChangeSucceeded {
		t.Fatalf("stop: %s %s", c.State, stepStates(c))
	}
	waitInventory(t, e, "db-web", func(i *api.Inventory) bool { return len(i.Exporters) == 1 && i.Exporters[0].Stopped })
	do(chromedp.Navigate(base + "/servers"))
	until("stopped chip", `[...document.querySelectorAll('.chip.off')].some(c => c.textContent.includes('중지됨'))`)
	shoot("8-servers-stopped")
	do(chromedp.Navigate(base + "/servers?problem=exporter"))
	until("no exporter problem", `document.readyState === 'complete'`)
	if eval(`document.querySelector('a[href="/servers/db-web"]') ? 'y' : ''`) != "" {
		t.Fatalf("a stopped exporter is a problem: %.800s", body())
	}
}

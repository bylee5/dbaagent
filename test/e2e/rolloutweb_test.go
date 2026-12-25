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

// browser drives one Chrome tab as a web user and photographs pages into out.
type browser struct {
	t   *testing.T
	ctx context.Context
	out string
}

func newBrowser(t *testing.T, e *env, user, out string) *browser {
	t.Helper()
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium found")
	}
	out, _ = filepath.Abs(filepath.Join("out", out))
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(chrome),
		chromedp.Flag("ignore-certificate-errors", true), chromedp.WindowSize(1400, 900))
	actx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	t.Cleanup(cancel)
	ctx, cancel := chromedp.NewContext(actx)
	t.Cleanup(cancel)
	ctx, cancel = context.WithTimeout(ctx, 90*time.Second)
	t.Cleanup(cancel)
	yes := true
	if _, err := chromedp.Call(ctx, network.SetCookie, network.SetCookieParams{Name: "dba_session",
		Value: webSessionFor(t, e, user), Domain: "localhost", Path: "/", Secure: &yes, HTTPOnly: &yes}); err != nil {
		t.Fatal(err)
	}
	return &browser{t: t, ctx: ctx, out: out}
}

func (b *browser) eval(js string) string {
	b.t.Helper()
	s, err := chromedp.Run(b.ctx, chromedp.Evaluate[string](js))
	if err != nil {
		b.t.Fatalf("%s: %v", js, err)
	}
	return s
}

func (b *browser) body() string { return b.eval(`document.body.innerText`) }

func (b *browser) do(acts ...chromedp.Action[chromedp.Void]) {
	b.t.Helper()
	if err := chromedp.Do(b.ctx, acts...); err != nil {
		b.t.Fatalf("at %s: %v: %.400s", b.eval(`location.pathname`), err, b.body())
	}
}

// until waits for a JavaScript condition.
func (b *browser) until(what, js string) {
	b.t.Helper()
	for i := 0; i < 200; i++ {
		// a page that is loading has no body yet: an exception means "not yet"
		if b.eval(`(() => { try { return (`+js+`) ? 'y' : '' } catch (e) { return '' } })()`) == "y" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	b.t.Fatalf("%s: at %s: %.800s", what, b.eval(`location.pathname`), b.body())
}

func (b *browser) shoot(name string) {
	b.t.Helper()
	if errs := b.eval(`(window.__errs || []).join('\n')`); errs != "" {
		b.t.Errorf("%s: page errors: %s", name, errs)
	}
	buf, err := chromedp.Run(b.ctx, chromedp.FullScreenshot(90))
	if err != nil {
		b.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b.out, name+".png"), buf, 0o644); err != nil {
		b.t.Fatal(err)
	}
}

// TestRolloutWeb walks a rollout in a real browser (docs/package-view.md 5): package page →
// pick servers, action and a version from a pkg_versions job → review → apply → progress →
// the changes list. The pages are photographed into out/rollout.
func TestRolloutWeb(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	e := startController(t)
	base := e.startWeb(t)
	for _, env := range []api.Env{api.EnvStg, api.EnvDev} {
		if err := e.op.SetRole(e.ctx, api.UserRole{User: "alice", Env: env, Role: api.RoleAdmin}); err != nil {
			t.Fatal(err)
		}
	}
	fakes := map[string]*fakePkg{}
	for _, h := range []struct {
		name string
		env  api.Env
	}{{"rw-stg", api.EnvStg}, {"rw-dev", api.EnvDev}} {
		fake := &fakePkg{
			repos: map[string][]pkgmgr.NEVRA{
				"node-exporter1": {build("node-exporter", "1.8.2"), build("node-exporter", "1.9.1")},
				"dba-agent1":     {build("dba-agent", "0.1.0")},
			},
			installed: map[string]pkgmgr.NEVRA{"dba-agent": build("dba-agent", "0.1.0"), "mongodb": build("mongodb", "8.3.16")},
		}
		fakes[h.name] = fake
		cfg := e.agentConfig(t, h.name, h.env)
		ctx, stop := context.WithCancel(e.ctx)
		done := make(chan error, 1)
		go func() {
			done <- agent.RunWith(ctx, cfg, logger(), agent.Options{GOOS: "linux", Packages: fake, System: &fakeSystemd{pkg: fake},
				Probe:    func(context.Context, int) error { return nil },
				ToolExec: func(context.Context, string, ...string) ([]byte, error) { return []byte("\n"), nil }})
		}()
		t.Cleanup(func() { stop(); <-done })
		waitInventory(t, e, h.name, func(i *api.Inventory) bool { return len(i.Packages) > 0 })
	}
	b := newBrowser(t, e, "alice", "rollout")

	// pick both servers, install, version 1.8.2 from the list the dev server sent
	b.do(chromedp.Navigate(base + "/packages/node_exporter"))
	b.until("package page", `document.querySelectorAll('input[data-pick]').length === 2`)
	b.eval(`(() => { const all = document.querySelector('[data-pick-all]'); all.click(); return ''; })()`)
	b.until("picked", `document.querySelector('[data-pick-n]').textContent === '2' && !document.querySelector('[data-pick-go]').disabled`)
	b.eval(`(() => { document.querySelector('[data-pick-version]').dispatchEvent(new Event('focus')); return ''; })()`)
	b.until("versions", `[...document.querySelectorAll('[data-pick-version] option')].some(o => o.value.includes('1.8.2'))`)
	b.eval(`(() => { const v = document.querySelector('[data-pick-version]');
		v.value = [...v.options].find(o => o.value.includes('1.8.2')).value;
		v.dispatchEvent(new Event('change', {bubbles: true})); return ''; })()`)
	b.shoot("1-pick")
	b.do(chromedp.Click(chromedp.CSS(`[data-pick-go]`)))

	// review: dev first, both start times, the command
	b.until("review", `location.pathname === '/packages/node_exporter/review'`)
	body := b.body()
	for _, want := range []string{"node_exporter 설치", "1.8.2", "즉시", "각 서버의 다음 유지관리 시간", "dbactl rollout apply --program node_exporter --action install"} {
		if !strings.Contains(body, want) {
			t.Fatalf("review lacks %q: %.1500s", want, body)
		}
	}
	if i, k := strings.Index(body, "rw-dev"), strings.Index(body, "rw-stg"); i < 0 || k < i {
		t.Fatalf("dev not first: %.1500s", body)
	}
	b.shoot("2-review")
	b.do(chromedp.Click(chromedp.CSS(`input[name=when][value=now]`)), chromedp.Click(chromedp.CSS(`[data-apply-btn]`)))

	// progress: refreshed live until the rollout is done
	b.until("rollout page", `location.pathname.startsWith('/rollouts/')`)
	b.until("succeeded", `document.body.innerText.includes('2/2대 끝남') && !document.querySelector('[data-live]')`)
	b.shoot("3-rollout")
	for h, f := range fakes {
		if f.installed["node-exporter"].Version != "1.8.2" {
			t.Fatalf("%s: %+v", h, f.installed["node-exporter"])
		}
	}

	// the changes list shows the rollout, not its changes one by one
	b.do(chromedp.Navigate(base + "/changes"))
	b.until("changes", `document.querySelector('a[href^="/rollouts/"]')`)
	if n := b.eval(`String(document.querySelectorAll('a[href^="/changes/c-"]').length)`); n != "0" {
		t.Fatalf("rollout changes listed apart: %s", n)
	}
	b.shoot("4-changes")

	// a rollout waiting for the maintenance window can be canceled
	ro, err := e.op.CreateRollout(e.ctx, api.RolloutRequest{Program: "node_exporter", Action: api.ActionStop,
		Hosts: []string{"rw-stg", "rw-dev"}, When: api.ChangeMaintenance})
	if err != nil {
		t.Fatal(err)
	}
	b.do(chromedp.Navigate(base + "/rollouts/" + ro.ID))
	b.until("waiting", `document.querySelector('[data-cancel-rollout]') && document.body.innerText.includes('대기')`)
	b.shoot("5-rollout-waiting")
	b.eval(`(() => { window.confirm = () => true; document.querySelector('[data-cancel-rollout]').click(); return ''; })()`)
	b.until("canceled", `document.body.innerText.includes('취소됨') && !document.querySelector('[data-cancel-rollout]')`)
}

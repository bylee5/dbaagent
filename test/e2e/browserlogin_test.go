package e2e

import (
	"context"
	"encoding/base32"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestWebBrowserLogin walks the first login in a real browser: the forms post with the
// Origin the browser chooses, which the Go client tests set by hand. Under
// "Referrer-Policy: no-referrer" Chrome sent "Origin: null" and every login was refused.
func TestWebBrowserLogin(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode")
	}
	chrome := findChrome()
	if chrome == "" {
		t.Skip("no Chrome or Chromium found")
	}
	e := startController(t)
	base := e.startWeb(t)
	if err := e.op.SetRole(e.ctx, api.UserRole{User: "alice", Env: api.EnvDev, Role: api.RoleAdmin}); err != nil {
		t.Fatal(err)
	}
	temp, err := e.op.CreateWebUser(e.ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}

	opts := append(chromedp.DefaultExecAllocatorOptions[:], chromedp.ExecPath(chrome),
		chromedp.Flag("ignore-certificate-errors", true))
	actx, cancel := chromedp.NewExecAllocator(context.Background(), opts...)
	defer cancel()
	ctx, cancel := chromedp.NewContext(actx)
	defer cancel()
	ctx, cancel = context.WithTimeout(ctx, 60*time.Second)
	defer cancel()

	// path is "" while the page is still loading: its body is empty or only partly there
	path := func() string {
		p, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.readyState === 'complete' ? location.pathname : ''`))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	body := func() string {
		b, _ := chromedp.Run(ctx, chromedp.Evaluate[string](`document.body.innerText`))
		return b
	}
	step := func(want string, acts ...chromedp.Action[chromedp.Void]) {
		t.Helper()
		if err := chromedp.Do(ctx, acts...); err != nil {
			t.Fatalf("%s: %v", path(), err)
		}
		for i := 0; i < 50 && path() != want; i++ {
			time.Sleep(100 * time.Millisecond)
		}
		if p := path(); p != want {
			t.Fatalf("at %s, want %s: %.300s", p, want, body())
		}
	}

	step("/auth/login", chromedp.Navigate(base+"/auth/login"), chromedp.WaitVisible(chromedp.CSS(`input[name=user]`)))
	step("/auth/password",
		chromedp.SendKeys(chromedp.CSS(`input[name=user]`), "alice"),
		chromedp.SendKeys(chromedp.CSS(`input[name=password]`), temp.TempPassword),
		chromedp.Submit(chromedp.CSS(`input[name=password]`)))
	const pw = "correct horse battery staple"
	step("/auth/enroll",
		chromedp.WaitVisible(chromedp.CSS(`input[name=new]`)),
		chromedp.SendKeys(chromedp.CSS(`input[name=new]`), pw),
		chromedp.SendKeys(chromedp.CSS(`input[name=confirm]`), pw),
		chromedp.Submit(chromedp.CSS(`input[name=confirm]`)))
	m := reSecret.FindStringSubmatch(mustHTML(t, ctx))
	if m == nil {
		t.Fatalf("no OTP secret on the enroll page: %.300s", body())
	}
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ReplaceAll(m[1], " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	// the first page after login is 확인할 것 (/)
	step("/",
		chromedp.SendKeys(chromedp.CSS(`input[name=code]`), totpNow(secret, 0)),
		chromedp.Submit(chromedp.CSS(`input[name=code]`)))
	if !strings.Contains(body(), "확인할 것") {
		t.Fatalf("home page: %.300s", body())
	}
	// a post from the logged-in page: logout
	step("/auth/login", chromedp.Click(chromedp.CSS(`form[action="/auth/logout"] button`)))
}

func mustHTML(t *testing.T, ctx context.Context) string {
	t.Helper()
	h, err := chromedp.Run(ctx, chromedp.Evaluate[string](`document.documentElement.outerHTML`))
	if err != nil {
		t.Fatal(err)
	}
	return h
}

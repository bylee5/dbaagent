package server

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// resultNotifier keeps events and lets the test report their delivery, like notify.Slack.
type resultNotifier struct {
	recNotifier
	mu       sync.Mutex
	onResult func(notify.Result)
}

// kTest is the kind of the alerts the tests send.
var kTest = alertKind{"test", "시험", "info"}

func (r *resultNotifier) SetOnResult(f func(notify.Result)) {
	r.mu.Lock()
	r.onResult = f
	r.mu.Unlock()
}
func (r *resultNotifier) report(res notify.Result) {
	r.mu.Lock()
	f := r.onResult
	r.mu.Unlock()
	f(res)
}

func TestAlertLog(t *testing.T) {
	e := newDiagEnv(t)
	n := &resultNotifier{}
	e.s.SetNotifier(n)

	e.s.alert(api.EnvProd, notify.Warning, kTest, "backup failed on db-prod-01")
	e.s.alert(api.EnvDev, notify.Info, kTest, "conf file changed on db-dev-01")
	e.s.alert("", notify.Info, kTest, "retention: 3 deleted")
	evs := n.events()
	if len(evs) != 3 || evs[0].ID == 0 || evs[1].ID == 0 || evs[2].ID == 0 {
		t.Fatalf("every event carries its alert log id: %+v", evs)
	}
	n.report(notify.Result{ID: evs[0].ID, Status: notify.StatusSent, Channel: "prod", Attempts: 2, At: e.clock})
	n.report(notify.Result{ID: evs[1].ID, Status: notify.StatusFailed, Channel: "default", Attempts: 1, Err: "slack: 404", At: e.clock})

	list := func(user, query string, want int) []api.AlertRecord {
		t.Helper()
		w := e.as(user, "GET", "/v1/alerts"+query, nil)
		if want != 0 {
			if w.Code != want {
				t.Fatalf("%s %s: %d %s", user, query, w.Code, w.Body)
			}
			return nil
		}
		return decode[[]api.AlertRecord](t, w)
	}
	all := list("viewer", "", 0)
	if len(all) != 3 || all[0].Text != "retention: 3 deleted" || all[0].Status != notify.StatusQueued {
		t.Fatalf("newest first, still queued: %+v", all)
	}
	prod := all[2]
	if prod.Env != api.EnvProd || prod.Severity != string(notify.Critical) || prod.Status != notify.StatusSent ||
		prod.Channel != "prod" || prod.Attempts != 2 || prod.DoneAt == nil {
		t.Fatalf("prod warning is recorded as critical, then sent: %+v", prod)
	}
	if dev := all[1]; dev.Status != notify.StatusFailed || dev.Error != "slack: 404" {
		t.Fatalf("failed: %+v", dev)
	}
	if l := list("devop", "", 0); len(l) != 2 || l[0].Env != "" || l[1].Env != api.EnvDev {
		t.Fatalf("no prod role, no prod alerts: %+v", l)
	}
	if l := list("viewer", "?env=global", 0); len(l) != 1 || l[0].Env != "" {
		t.Fatalf("global: %+v", l)
	}
	if l := list("viewer", "?status=failed", 0); len(l) != 1 || l[0].Env != api.EnvDev {
		t.Fatalf("failed: %+v", l)
	}
	if l := list("viewer", "?q=DB-PROD", 0); len(l) != 1 || l[0].ID != prod.ID {
		t.Fatalf("text, case ignored: %+v", l)
	}
	if l := list("viewer", "?limit=1", 0); len(l) != 1 {
		t.Fatalf("limit: %+v", l)
	} else if l2 := list("viewer", "?limit=5&before="+strconv.FormatInt(l[0].ID, 10), 0); len(l2) != 2 {
		t.Fatalf("before: %+v", l2)
	}
	list("viewer", "?env=qa", http.StatusBadRequest)
	list("viewer", "?status=lost", http.StatusBadRequest)
	list("viewer", "?severity=fatal", http.StatusBadRequest)
	list("viewer", "?since=yesterday", http.StatusBadRequest)

	// the web page shows the same rows
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"viewer", "devop"} {
		if err := e.st.CreateWebUser(context.Background(), store.WebUser{User: u, PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
			t.Fatal(err)
		}
	}
	page := func(user, path string) string {
		t.Helper()
		c, _ := e.s.testSessionFor(t, user, "full")
		w := call(h, "GET", path, c, nil)
		if w.Code != 200 || strings.Contains(w.Body.String(), `<p class="err">`) {
			t.Fatalf("%s %s: %d %.500s", user, path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	// a summarized alert shows its summary under the text
	sid, _ := e.st.AddAlert(context.Background(), api.AlertRecord{At: e.clock, Env: api.EnvProd, Host: "db-prod-09", Severity: "critical",
		Text: "agent db-prod-09 is offline", Status: "sent"})
	sumID, _ := e.st.AddAlertSummary(context.Background(), api.AlertSummary{AlertID: sid, At: e.clock, Env: api.EnvProd, Host: "db-prod-09",
		Status: api.SummaryRunning, Model: "claude-opus-5-5"})
	_ = e.st.FinishAlertSummary(context.Background(), api.AlertSummary{ID: sumID, Status: api.SummaryDone, Model: "claude-opus-5-5",
		Prompt: "<data>secret prod lines</data>", Response: "무슨 일: 디스크가 찼다", Posted: true})
	body := page("viewer", "/alerts")
	for _, s := range []string{"요약", "무슨 일: 디스크가 찼다", "Slack 스레드에 붙음", "dbactl alert summary " + strconv.FormatInt(sid, 10)} {
		if !strings.Contains(body, s) {
			t.Fatalf("/alerts summary: no %q", s)
		}
	}
	if strings.Contains(body, "secret prod lines") {
		t.Fatal("the web page shows the prompt")
	}
	for _, s := range []string{`href="/alerts"`, "얼럿로그", "backup failed on db-prod-01", "보냄", "2회", "실패", "slack: 404", "보내는 중", "전역"} {
		if !strings.Contains(body, s) {
			t.Fatalf("/alerts: no %q", s)
		}
	}
	if body := page("devop", "/alerts?period=24h"); strings.Contains(body, "backup failed on db-prod-01") || !strings.Contains(body, "changed on db-dev-01") {
		t.Fatal("devop sees prod alerts on the web")
	}
	if body := page("viewer", "/alerts?status=failed"); strings.Contains(body, "backup failed on db-prod-01") || !strings.Contains(body, "changed on db-dev-01") {
		t.Fatal("status filter on the web")
	}

	// without Slack the alert is still recorded
	e.s.SetNotifier(notify.Nop{})
	e.s.alertAbout(api.EnvDev, "off", notify.Info, kTest, "no slack here")
	if l := list("viewer", "?q=no+slack", 0); len(l) != 1 || l[0].Status != notify.StatusOff {
		t.Fatalf("off: %+v", l)
	}
}

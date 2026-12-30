package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// The env's rules hold alerts back (muted, grouped) and the held ones stay in the alert log
// (DESIGN 9.7).
func TestAlertRules(t *testing.T) {
	e := newDiagEnv(t)
	n := &resultNotifier{}
	e.s.SetNotifier(n)
	sent := func() int { return len(n.events()) }
	statusOf := func() string {
		t.Helper()
		l, err := e.st.ListAlerts(context.Background(), store.AlertFilter{Limit: 1})
		if err != nil || len(l) == 0 {
			t.Fatal(err)
		}
		return l[0].Status
	}

	// no rule: sent, then the same alert of the same server within 30 minutes is grouped
	e.s.alertHost(api.EnvDev, "db-dev-01", notify.Warning, kReplicaLag, "lag %ds", 400)
	if sent() != 1 || statusOf() != notify.StatusQueued {
		t.Fatalf("first: %d %s", sent(), statusOf())
	}
	e.clock = e.clock.Add(10 * time.Minute)
	e.s.alertHost(api.EnvDev, "db-dev-01", notify.Warning, kReplicaLag, "lag %ds", 500)
	e.s.alertHost(api.EnvDev, "db-dev-01", notify.Warning, kReplicaLag, "lag %ds", 600)
	if sent() != 1 || statusOf() != notify.StatusGrouped {
		t.Fatalf("grouped: %d %s", sent(), statusOf())
	}
	// another server, a higher severity and another kind are not grouped with it
	e.s.alertHost(api.EnvDev, "db-dev-02", notify.Warning, kReplicaLag, "lag")
	e.s.alertHost(api.EnvDev, "db-dev-01", notify.Critical, kReplicaLag, "lag")
	e.s.alertHost(api.EnvDev, "db-dev-01", notify.Warning, kReplicaProblem, "stopped")
	if sent() != 4 {
		t.Fatalf("not grouped: %d", sent())
	}
	// after the grouping time the next one goes out and says how many were held
	e.clock = e.clock.Add(31 * time.Minute)
	e.s.alertHost(api.EnvDev, "db-dev-02", notify.Warning, kReplicaLag, "lag")
	e.s.alertHost(api.EnvDev, "db-dev-02", notify.Warning, kReplicaLag, "lag")
	e.clock = e.clock.Add(2 * time.Hour)
	e.s.alertHost(api.EnvDev, "db-dev-02", notify.Warning, kReplicaLag, "lag")
	ev := n.events()[sent()-1]
	if !strings.Contains(ev.Text, "같은 알림: 지난 2시간 동안 1건 더") || !strings.Contains(ev.Body, "`2시간`") || !strings.Contains(ev.Body, "`1`건") {
		t.Fatalf("grouped line: %q / %q", ev.Text, ev.Body)
	}

	put := func(user string, r api.AlertRule, want int) {
		t.Helper()
		if w := e.as(user, "PUT", "/v1/alerts/rules", r); w.Code != want {
			t.Fatalf("%s put %+v: %d %s", user, r, w.Code, w.Body)
		}
	}
	six, zero := 6*3600, 0
	put("devop", api.AlertRule{Env: "prod", Kind: "replica.lag", Enabled: true, RepeatSec: &six}, http.StatusForbidden)
	put("devop", api.AlertRule{Env: "dev", Kind: "nope.nope", Enabled: true}, http.StatusBadRequest)
	put("devop", api.AlertRule{Env: "dev", Kind: "replica.lag", Enabled: true, RepeatSec: &zero}, http.StatusOK)
	put("devop", api.AlertRule{Env: "global", Kind: "*", Enabled: true, MinSeverity: "warning"}, http.StatusOK) // operator somewhere
	put("admin", api.AlertRule{Env: "prod", Kind: "agent.offline", Enabled: false}, http.StatusOK)              // prod critical can be off

	// repeat 0: never grouped
	before := sent()
	e.s.alertHost(api.EnvDev, "db-dev-03", notify.Warning, kReplicaLag, "lag")
	e.s.alertHost(api.EnvDev, "db-dev-03", notify.Warning, kReplicaLag, "lag")
	if sent() != before+2 {
		t.Fatalf("repeat 0: %d", sent()-before)
	}
	// off in prod, even critical: muted
	e.s.alertHost(api.EnvProd, "db-prod-01", notify.Critical, kAgentOffline, "offline")
	if sent() != before+2 || statusOf() != notify.StatusMuted {
		t.Fatalf("off: %d %s", sent()-before, statusOf())
	}
	// global minimum warning: an info global alert is muted, a warning one is sent
	e.s.alert("", notify.Info, kVaultExport, "exported")
	if statusOf() != notify.StatusMuted {
		t.Fatalf("min severity: %s", statusOf())
	}
	e.s.alert("", notify.Warning, kVaultRekey, "rekeyed")
	if sent() != before+3 {
		t.Fatalf("warning global: %d", sent()-before)
	}
	if l := decode[[]api.AlertRecord](t, e.as("viewer", "GET", "/v1/alerts?status=muted", nil)); len(l) != 2 || l[0].Kind != "vault.export" || l[1].Kind != "agent.offline" {
		t.Fatalf("muted filter: %+v", l)
	}

	rules := decode[[]api.AlertRule](t, e.as("viewer", "GET", "/v1/alerts/rules", nil))
	if len(rules) != 3 || rules[0].Env != "dev" || rules[0].UpdatedBy != "devop" {
		t.Fatalf("rules: %+v", rules)
	}
	kinds := decode[[]api.AlertKind](t, e.as("viewer", "GET", "/v1/alerts/kinds", nil))
	if len(kinds) != len(alertKinds) || kinds[0].Key == "" || kinds[0].Title == "" {
		t.Fatalf("kinds: %d", len(kinds))
	}
	if w := e.as("devop", "DELETE", "/v1/alerts/rules?env=prod&kind=agent.offline", nil); w.Code != http.StatusForbidden {
		t.Fatalf("devop deletes prod: %d", w.Code)
	}
	if w := e.as("admin", "DELETE", "/v1/alerts/rules?env=prod&kind=agent.offline", nil); w.Code != http.StatusNoContent {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	if w := e.as("admin", "DELETE", "/v1/alerts/rules?env=prod&kind=agent.offline", nil); w.Code != http.StatusNotFound {
		t.Fatalf("delete again: %d", w.Code)
	}
	e.s.alertHost(api.EnvProd, "db-prod-01", notify.Critical, kAgentOffline, "offline")
	if statusOf() == notify.StatusMuted {
		t.Fatal("deleted rule still mutes")
	}
	audit, _ := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "alert_rule.put"})
	if len(audit) != 3 {
		t.Fatalf("audit put: %d", len(audit))
	}
	if del, _ := e.st.ListAudit(context.Background(), store.AuditFilter{Action: "alert_rule.delete"}); len(del) != 1 || del[0].Target != "prod/agent.offline" {
		t.Fatalf("audit delete: %+v", del)
	}
}

// The newest grouped alert goes out when its grouping time ends, so Slack never ends on a
// recovery while the server is down again.
func TestAlertFlush(t *testing.T) {
	e := newDiagEnv(t)
	n := &resultNotifier{}
	e.s.SetNotifier(n)
	ctx := context.Background()
	offline := func(h string) { e.s.alertHost(api.EnvDev, h, notify.Warning, kAgentOffline, "offline") }
	online := func(h string) { e.s.alertAbout(api.EnvDev, h, notify.Info, kAgentOnline, "online") }

	offline("h1")
	online("h1")
	e.clock = e.clock.Add(5 * time.Minute)
	offline("h1") // down again, and it stays down
	offline("h2")
	online("h2")
	e.clock = e.clock.Add(time.Minute)
	offline("h2") // down again, then back: only the last state is worth sending
	online("h2")
	if len(n.events()) != 4 {
		t.Fatalf("sent %d", len(n.events()))
	}
	e.s.flushAlerts(ctx)
	if len(n.events()) != 4 {
		t.Fatal("flushed within the grouping time")
	}
	e.clock = e.clock.Add(31 * time.Minute)
	e.s.flushAlerts(ctx)
	evs := n.events()[4:]
	got := map[string]string{}
	for _, ev := range evs {
		got[ev.Subject] = ev.Kind
		if !strings.Contains(ev.Text, "\n발생: 2026-12-22 10:0") || ev.ID == 0 {
			t.Errorf("flushed event %+v", ev)
		}
	}
	if len(evs) != 2 || got["h1"] != "agent.offline" || got["h2"] != "agent.online" {
		t.Fatalf("flushed %v", got)
	}
	e.s.flushAlerts(ctx)
	if len(n.events()) != 6 {
		t.Fatal("flushed twice")
	}

	// a kind turned off while its alert waits is dropped
	offline("h1")
	if w := e.as("devop", "PUT", "/v1/alerts/rules", api.AlertRule{Env: "dev", Kind: "agent.offline"}); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	e.clock = e.clock.Add(time.Hour)
	e.s.flushAlerts(ctx)
	if len(n.events()) != 6 {
		t.Fatal("sent an alert of a kind that is off")
	}
}

func TestPolicyOfAndDurations(t *testing.T) {
	one := 3600
	rules := map[[2]string]api.AlertRule{
		{"prod", "*"}:           {Env: "prod", Kind: "*", Enabled: false, RepeatSec: &one, MinSeverity: "warning"},
		{"prod", "replica.lag"}: {Env: "prod", Kind: "replica.lag", Enabled: true},
	}
	if p := policyOf(rules, "prod", "replica.lag"); !p.Enabled || p.Repeat != time.Hour || p.MinSeverity != notify.Warning {
		t.Fatalf("kind on, repeat from *: %+v", p)
	}
	if p := policyOf(rules, "prod", "agent.offline"); p.Enabled {
		t.Fatalf("env off: %+v", p)
	}
	if p := policyOf(rules, "dev", "agent.offline"); !p.Enabled || p.Repeat != 30*time.Minute || p.MinSeverity != notify.Info {
		t.Fatalf("defaults: %+v", p)
	}
	for d, want := range map[time.Duration]string{
		35 * time.Minute: "35분", 6 * time.Hour: "6시간", 26*time.Hour + 5*time.Minute: "1일 2시간",
		7 * 24 * time.Hour: "7일", 90 * time.Minute: "1시간 30분", 10 * time.Second: "1분 안",
	} {
		if got := koDuration(d); got != want {
			t.Errorf("koDuration(%v) = %q, want %q", d, got, want)
		}
	}
	if repeatLabel(7*24*time.Hour) != "1주일" || repeatLabel(0) != "묶지 않음" || repeatLabel(30*time.Minute) != "30분" {
		t.Error("repeatLabel")
	}
}

func TestAlertRulesPage(t *testing.T) {
	e := newDiagEnv(t)
	h, err := e.s.WebHandler()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, u := range []string{"viewer", "devop"} {
		if err := e.st.CreateWebUser(ctx, store.WebUser{User: u, PasswordHash: "x", CreatedAt: e.clock, UpdatedAt: e.clock}); err != nil {
			t.Fatal(err)
		}
	}
	custom := 5400
	if err := e.st.PutAlertRule(ctx, api.AlertRule{Env: "dev", Kind: "replica.lag", RepeatSec: &custom, UpdatedBy: "devop", UpdatedAt: e.clock}); err != nil {
		t.Fatal(err)
	}
	e.s.alertHost(api.EnvDev, "db-dev-01", notify.Warning, kReplicaLag, "lag")
	get := func(user, path string) string {
		t.Helper()
		c, _ := e.s.testSessionFor(t, user, "full")
		w := call(h, "GET", path, c, nil)
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: %d", user, path, w.Code)
		}
		return w.Body.String()
	}
	b := get("devop", "/alerts/rules?env=dev")
	for _, want := range []string{`data-env="dev"`, `data-rule="agent.offline"`, `<option value="5400" selected>1시간 30분</option>`,
		"1건 <span class=\"muted small\">(보내지 않음 1)", "data-rule-reset", `<option value="604800">1주일</option>`} {
		if !strings.Contains(b, want) {
			t.Errorf("devop: no %q", want)
		}
	}
	if strings.Contains(b, `plain-set" disabled`) {
		t.Error("devop cannot edit dev")
	}
	if !strings.Contains(get("viewer", "/alerts/rules?env=dev"), `plain-set" disabled`) || !strings.Contains(get("devop", "/alerts/rules"), `plain-set" disabled`) {
		t.Error("a viewer, or devop in prod, can edit")
	}
	if !strings.Contains(get("viewer", "/alerts"), "꺼 둠") {
		t.Error("the alert log does not show muted")
	}
}

// A choice under a Slack message changes the env's rule of that kind only (DESIGN 9.7).
func TestSlackChoice(t *testing.T) {
	e := newDiagEnv(t)
	ctx := context.Background()
	pick := func(c notify.Choice) string {
		t.Helper()
		c.UserID, c.User, c.AlertID = "U0BEN", "ben", 42
		return e.s.SlackChoice(ctx, c)
	}
	rule := func() *api.AlertRule { return e.s.findAlertRule(ctx, "prod", "replica.lag") }

	if got := pick(notify.Choice{Env: "prod", Kind: "replica.lag", Repeat: 6 * time.Hour}); !strings.Contains(got, "반복 묶기: `6시간`") || !strings.Contains(got, "`ben`") || strings.Contains(got, "꺼져") {
		t.Fatalf("reply %q", got)
	}
	if r := rule(); r == nil || !r.Enabled || r.RepeatSec == nil || *r.RepeatSec != 21600 || r.UpdatedBy != "slack:U0BEN" {
		t.Fatalf("rule %+v", r)
	}
	if got := pick(notify.Choice{Env: "prod", Kind: "replica.lag", Off: true}); !strings.Contains(got, "껐습니다") {
		t.Fatalf("reply %q", got)
	}
	if r := rule(); r.Enabled || r.RepeatSec == nil || *r.RepeatSec != 21600 {
		t.Fatalf("off lost the grouping time: %+v", r)
	}
	// an old message: the time changes, the kind stays off, and the reply says so
	if got := pick(notify.Choice{Env: "prod", Kind: "replica.lag", Repeat: 7 * 24 * time.Hour}); !strings.Contains(got, "`1주일`") || !strings.Contains(got, "꺼져 있어") {
		t.Fatalf("reply %q", got)
	}
	if r := rule(); r.Enabled || *r.RepeatSec != 604800 {
		t.Fatalf("rule %+v", r)
	}
	for _, bad := range []notify.Choice{{Env: "prod", Kind: "no.such"}, {Env: "qa", Kind: "replica.lag"}, {Env: "prod", Kind: api.AlertRuleDefault, Off: true}} {
		if got := pick(bad); !strings.Contains(got, "바꾸지 않았습니다") {
			t.Fatalf("%+v: %q", bad, got)
		}
	}
	if rules, _ := e.st.ListAlertRules(ctx); len(rules) != 1 {
		t.Fatalf("rules %+v", rules)
	}
	recs, err := e.st.ListAudit(ctx, store.AuditFilter{Action: "alert_rule.put", Limit: 10})
	if err != nil || len(recs) != 3 {
		t.Fatalf("audit %v %+v", err, recs)
	}
	for _, a := range recs {
		if a.Actor != "slack:U0BEN" || !strings.Contains(string(a.Params), `"via":"slack"`) || !strings.Contains(string(a.Params), `"slack_user":"ben"`) || !strings.Contains(string(a.Params), `"alert_id":42`) {
			t.Fatalf("audit %+v %s", a, a.Params)
		}
	}
}

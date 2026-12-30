package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Alert control (DESIGN 9.7): before an alert goes to Slack, the env's rules may hold it back
// (muted: the env's minimum severity or the kind is off) or group it with the same alert sent a
// moment ago (grouped). Held alerts stay in the alert log.

// alertRuleTTL is how long the rules read from the meta DB are used before they are read again
// (another controller may have changed them; this one reloads at once when it changes them).
const alertRuleTTL = 30 * time.Second

// alertGate holds the rules and what was sent recently.
type alertGate struct {
	mu     sync.Mutex
	rules  map[[2]string]api.AlertRule
	loaded time.Time
	sent   map[string]*alertSent // by env|kind|subject
}

// alertSent is the last alert sent of one env, kind and subject, how many were grouped since, and
// the newest of those: it is sent when the grouping time ends (flushAlerts), so the last thing
// that happened always reaches Slack.
type alertSent struct {
	at        time.Time
	sev       notify.Severity
	grouped   int
	pending   *notify.Event
	pendingAt time.Time
}

// alertPairs are the kinds that end each other: a recovery makes a problem still waiting in its
// group stale, and the other way round.
var alertPairs = func() map[string]string {
	m := map[string]string{}
	for _, p := range [][2]alertKind{{kAgentOffline, kAgentOnline}, {kReplicaProblem, kReplicaRecovered},
		{kReplicaLag, kReplicaLagRecovered}, {kLogSourceProblem, kLogSourceRecovered}} {
		m[p[0].Key], m[p[1].Key] = p[1].Key, p[0].Key
	}
	return m
}()

// alertPolicy is what the rules say for one env and kind.
type alertPolicy struct {
	Enabled     bool
	Repeat      time.Duration
	MinSeverity notify.Severity
}

var sevRank = map[notify.Severity]int{notify.Info: 0, notify.Warning: 1, notify.Critical: 2}

// policyOf resolves the rules of env and kind: the kind's rule, then the env's default "*",
// then on, info and 30 minutes.
func policyOf(rules map[[2]string]api.AlertRule, env, kind string) alertPolicy {
	p := alertPolicy{Enabled: true, Repeat: api.AlertRepeatDefault, MinSeverity: notify.Info}
	if d, ok := rules[[2]string{env, api.AlertRuleDefault}]; ok {
		p.Enabled = d.Enabled
		if d.RepeatSec != nil {
			p.Repeat = time.Duration(*d.RepeatSec) * time.Second
		}
		if d.MinSeverity != "" {
			p.MinSeverity = notify.Severity(d.MinSeverity)
		}
	}
	if kind == "" {
		return p
	}
	if k, ok := rules[[2]string{env, kind}]; ok {
		p.Enabled = k.Enabled
		if k.RepeatSec != nil {
			p.Repeat = time.Duration(*k.RepeatSec) * time.Second
		}
	}
	return p
}

// alertRules returns the rules, reading them again when they are older than alertRuleTTL. A
// read that fails keeps the last rules (none at first: every alert is sent).
func (s *Server) alertRules(ctx context.Context) map[[2]string]api.AlertRule {
	g := &s.gate
	g.mu.Lock()
	fresh := g.rules != nil && s.now().Sub(g.loaded) < alertRuleTTL
	rules := g.rules
	g.mu.Unlock()
	if fresh {
		return rules
	}
	list, err := s.store.ListAlertRules(ctx)
	if err != nil {
		s.log.Warn("alert rules: not read; using the last ones", "err", err)
		return rules
	}
	m := make(map[[2]string]api.AlertRule, len(list))
	for _, r := range list {
		m[[2]string{r.Env, r.Kind}] = r
	}
	g.mu.Lock()
	g.rules, g.loaded = m, s.now()
	g.mu.Unlock()
	return m
}

// forgetAlertRules makes the next alert read the rules again.
func (s *Server) forgetAlertRules() {
	s.gate.mu.Lock()
	s.gate.rules = nil
	s.gate.mu.Unlock()
}

// gateAlert decides whether e goes to Slack: "" sends it (with how many were grouped before it
// and over how long), else the status it is recorded with (muted or grouped).
func (s *Server) gateAlert(ctx context.Context, e notify.Event, now time.Time) (status string, grouped int, since time.Duration) {
	env := api.AlertRuleEnv(e.Env)
	p := policyOf(s.alertRules(ctx), env, e.Kind)
	if sevRank[e.Severity] < sevRank[p.MinSeverity] || !p.Enabled {
		return notify.StatusMuted, 0, 0
	}
	if e.Kind == "" {
		return "", 0, 0
	}
	g := &s.gate
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sent == nil {
		g.sent = map[string]*alertSent{}
	}
	subject := e.Subject
	if subject == "" {
		subject = e.Host
	}
	key := env + "|" + e.Kind + "|" + subject
	if other := g.sent[env+"|"+alertPairs[e.Kind]+"|"+subject]; other != nil {
		other.pending = nil
	}
	last := g.sent[key]
	if last != nil && p.Repeat > 0 && now.Sub(last.at) < p.Repeat && sevRank[e.Severity] <= sevRank[last.sev] {
		last.grouped++
		last.pending, last.pendingAt = &e, now
		return notify.StatusGrouped, 0, 0
	}
	if last != nil {
		grouped, since = last.grouped, now.Sub(last.at)
	}
	g.sent[key] = &alertSent{at: now, sev: e.Severity}
	if len(g.sent) > 10000 { // forget what no grouping can still cover
		for k, v := range g.sent {
			if now.Sub(v.at) > api.AlertRepeatMax {
				delete(g.sent, k)
			}
		}
	}
	return "", grouped, since
}

// flushAlerts sends the newest grouped alert of every group whose grouping time has ended. The
// rules are read again: a kind turned off meanwhile is dropped (its alerts are in the alert log).
func (s *Server) flushAlerts(ctx context.Context) {
	now := s.now()
	rules := s.alertRules(ctx)
	var out []notify.Event
	g := &s.gate
	g.mu.Lock()
	for _, v := range g.sent {
		if v.pending == nil {
			continue
		}
		e := *v.pending
		p := policyOf(rules, api.AlertRuleEnv(e.Env), e.Kind)
		if !p.Enabled || sevRank[e.Severity] < sevRank[p.MinSeverity] {
			v.pending = nil
			continue
		}
		if now.Sub(v.at) < p.Repeat {
			continue
		}
		at := kst(v.pendingAt)
		e = withLine(e, "발생: "+at, "발생: "+notify.Chip(at))
		if v.grouped > 1 {
			e = withGrouped(e, v.grouped-1, now.Sub(v.at))
		}
		out = append(out, e)
		*v = alertSent{at: now, sev: e.Severity}
	}
	g.mu.Unlock()
	for _, e := range out {
		s.deliverAlert(ctx, e, now, "")
	}
}

// withLine adds a line to the end of e.
func withLine(e notify.Event, text, body string) notify.Event {
	if e.Body == "" {
		e.Body = e.Text
	}
	e.Text, e.Body = e.Text+"\n"+text, e.Body+"\n"+body
	return e
}

func withGrouped(e notify.Event, n int, since time.Duration) notify.Event {
	text, body := groupedLine(n, since)
	return withLine(e, text, body)
}

// groupedLine is the line an alert gets when alerts like it were grouped since the last one.
func groupedLine(n int, since time.Duration) (text, body string) {
	return notify.Sprintf("같은 알림: 지난 %s 동안 %d건 더", koDuration(since), n)
}

// koDuration is d in Korean words, to the minute: "35분", "6시간", "1일 2시간", "7일".
func koDuration(d time.Duration) string {
	if d < time.Minute {
		return "1분 안"
	}
	m := int(d / time.Minute)
	days, hours, mins := m/(24*60), m/60%24, m%60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%d일", days))
	}
	if hours > 0 {
		parts = append(parts, fmt.Sprintf("%d시간", hours))
	}
	if mins > 0 && days == 0 {
		parts = append(parts, fmt.Sprintf("%d분", mins))
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%d일", days)
	}
	return strings.Join(parts, " ")
}

// repeatLabel names a grouping time as the lists show it ("묶지 않음", "30분", "1주일").
func repeatLabel(d time.Duration) string {
	switch {
	case d == 0:
		return "묶지 않음"
	case d == 7*24*time.Hour:
		return "1주일"
	}
	return koDuration(d)
}

// handleAlertKinds: GET /v1/alerts/kinds, any role.
func (s *Server) handleAlertKinds(w http.ResponseWriter, _ *http.Request) {
	out := make([]api.AlertKind, 0, len(alertKinds))
	for _, k := range alertKinds {
		out = append(out, api.AlertKind{Key: k.Key, Title: k.Title, Severity: k.Sev})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleListAlertRules: GET /v1/alerts/rules, any role.
func (s *Server) handleListAlertRules(w http.ResponseWriter, r *http.Request) {
	rules, err := s.store.ListAlertRules(r.Context())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, rules)
}

// canRule says whether o may change the rules of env: operator there, or for global the
// operator role in any env.
func (o operator) canRule(env string) bool {
	if env != api.AlertRuleGlobal {
		return o.can(api.Env(env), api.RoleOperator)
	}
	for _, e := range allEnvs {
		if o.can(e, api.RoleOperator) {
			return true
		}
	}
	return false
}

func knownKind(k string) bool { _, ok := kindByKey(k); return ok }

// handlePutAlertRule: PUT /v1/alerts/rules, the env's operator (DESIGN 9.7).
func (s *Server) handlePutAlertRule(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var rule api.AlertRule
	if !readJSON(w, r, &rule) {
		return
	}
	if err := rule.Check(knownKind); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !o.canRule(rule.Env) {
		writeErr(w, http.StatusForbidden, "operator role in "+rule.Env+" required to change its alert rules")
		return
	}
	if err := s.putAlertRule(r.Context(), o.User, rule, nil); err != nil {
		s.storeErr(w, err)
		return
	}
	rule.UpdatedBy, rule.UpdatedAt = o.User, s.now().UTC()
	writeJSON(w, http.StatusOK, rule)
}

// putAlertRule stores a rule and audits it with the value it replaced; extra goes into the
// audit params (the Slack user, the alert).
func (s *Server) putAlertRule(ctx context.Context, actor string, rule api.AlertRule, extra map[string]any) error {
	before := s.findAlertRule(ctx, rule.Env, rule.Kind)
	rule.UpdatedBy, rule.UpdatedAt = actor, s.now()
	if err := s.store.PutAlertRule(ctx, rule); err != nil {
		return err
	}
	s.forgetAlertRules()
	params := map[string]any{"kind": rule.Kind, "enabled": rule.Enabled, "repeat_sec": rule.RepeatSec, "min_severity": rule.MinSeverity}
	if before != nil {
		params["before"] = map[string]any{"enabled": before.Enabled, "repeat_sec": before.RepeatSec, "min_severity": before.MinSeverity}
	}
	for k, v := range extra {
		params[k] = v
	}
	s.audit(ctx, actor, "alert_rule.put", rule.Env+"/"+rule.Kind, ruleAuditEnv(rule.Env), params)
	return nil
}

// findAlertRule reads one rule (nil none).
func (s *Server) findAlertRule(ctx context.Context, env, kind string) *api.AlertRule {
	rules, err := s.store.ListAlertRules(ctx)
	if err != nil {
		return nil
	}
	for _, r := range rules {
		if r.Env == env && r.Kind == kind {
			return &r
		}
	}
	return nil
}

func ruleAuditEnv(env string) api.Env {
	if env == api.AlertRuleGlobal {
		return ""
	}
	return api.Env(env)
}

// handleDeleteAlertRule: DELETE /v1/alerts/rules?env=&kind=, the env's operator. The kind goes
// back to the env's default.
func (s *Server) handleDeleteAlertRule(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	env, kind := r.URL.Query().Get("env"), r.URL.Query().Get("kind")
	if err := (api.AlertRule{Env: env, Kind: kind}).Check(knownKind); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !o.canRule(env) {
		writeErr(w, http.StatusForbidden, "operator role in "+env+" required to change its alert rules")
		return
	}
	before := s.findAlertRule(r.Context(), env, kind)
	if err := s.store.DeleteAlertRule(r.Context(), env, kind); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "no rule for "+env+"/"+kind)
			return
		}
		s.storeErr(w, err)
		return
	}
	s.forgetAlertRules()
	params := map[string]any{"kind": kind}
	if before != nil {
		params["before"] = map[string]any{"enabled": before.Enabled, "repeat_sec": before.RepeatSec, "min_severity": before.MinSeverity}
	}
	s.audit(r.Context(), o.User, "alert_rule.delete", env+"/"+kind, ruleAuditEnv(env), params)
	w.WriteHeader(http.StatusNoContent)
}

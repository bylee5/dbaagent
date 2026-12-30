package server

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// The alert rules page (docs/webui.md 6.17, DESIGN 9.7): one env at a time, its default and
// every kind of alert. A change is saved at once with PUT or DELETE /v1/alerts/rules, which
// check the operator role.

// repeatPresets are the grouping times the page and the Slack list offer.
var repeatPresets = []time.Duration{30 * time.Minute, 6 * time.Hour, 24 * time.Hour, 7 * 24 * time.Hour}

type repeatOption struct {
	Value    string // seconds, "" follows the default
	Label    string
	Selected bool
}

type alertRuleRow struct {
	api.AlertKind
	SevClass    string
	Enabled     bool // what applies now, the env's default included
	HasRule     bool
	Repeats     []repeatOption
	Count, Held int // the last 7 days
	UpdatedBy   string
	UpdatedAt   time.Time
	LogURL      string
}

type alertRulesView struct {
	Env     string
	Envs    []navItem
	CanEdit bool
	Default alertRuleRow
	MinSev  string
	Rows    []alertRuleRow
	Capped  bool // the counts stop at the newest alerts read
	Error   string
}

// repeatOptions lists the choices with cur selected; a value that is no preset is listed too.
func repeatOptions(cur *int, follow string) []repeatOption {
	out := []repeatOption{{Value: "", Label: follow, Selected: cur == nil}}
	found := cur == nil
	for _, d := range append([]time.Duration{0}, repeatPresets...) {
		sec := int(d / time.Second)
		on := cur != nil && *cur == sec
		found = found || on
		out = append(out, repeatOption{Value: strconv.Itoa(sec), Label: repeatLabel(d), Selected: on})
	}
	if !found {
		out = append(out, repeatOption{Value: strconv.Itoa(*cur), Label: repeatLabel(time.Duration(*cur) * time.Second), Selected: true})
	}
	return out
}

func (s *Server) handleAlertRulesPage(w http.ResponseWriter, r *http.Request) {
	env := r.URL.Query().Get("env")
	if env != api.AlertRuleGlobal && !api.Env(env).Valid() {
		env = string(api.EnvProd)
	}
	v := alertRulesView{Env: env, CanEdit: opFrom(r).canRule(env)}
	for _, e := range []string{"prod", "stg", "dev", api.AlertRuleGlobal} {
		label := e
		if e == api.AlertRuleGlobal {
			label = "전역(env 없음)"
		}
		v.Envs = append(v.Envs, navItem{Href: "/alerts/rules?env=" + e, Label: label, Active: e == env})
	}
	var list []api.AlertRule
	if err := s.apiGet(r, "/v1/alerts/rules", &list); err != nil {
		v.Error = err.Error()
	}
	rules := map[[2]string]api.AlertRule{}
	for _, x := range list {
		rules[[2]string{x.Env, x.Kind}] = x
	}
	var recent []api.AlertRecord
	since := s.now().Add(-7 * 24 * time.Hour).UTC().Format(time.RFC3339)
	if err := s.apiGet(r, "/v1/alerts?limit="+strconv.Itoa(alertsWindow)+"&env="+env+"&since="+url.QueryEscape(since), &recent); err != nil && v.Error == "" {
		v.Error = err.Error()
	}
	v.Capped = len(recent) == alertsWindow
	count, held := map[string]int{}, map[string]int{}
	for _, a := range recent {
		count[a.Kind]++
		if a.Status == notify.StatusMuted || a.Status == notify.StatusGrouped {
			held[a.Kind]++
		}
	}
	def := policyOf(rules, env, "")
	v.MinSev = string(def.MinSeverity)
	d, has := rules[[2]string{env, api.AlertRuleDefault}]
	v.Default = alertRuleRow{AlertKind: api.AlertKind{Key: api.AlertRuleDefault}, Enabled: def.Enabled, HasRule: has,
		Repeats: repeatOptions(d.RepeatSec, "정하지 않음 ("+repeatLabel(api.AlertRepeatDefault)+")"), UpdatedBy: d.UpdatedBy, UpdatedAt: d.UpdatedAt}
	for _, k := range alertKinds {
		x, has := rules[[2]string{env, k.Key}]
		row := alertRuleRow{AlertKind: api.AlertKind{Key: k.Key, Title: k.Title, Severity: k.Sev}, Enabled: policyOf(rules, env, k.Key).Enabled,
			HasRule: has, Repeats: repeatOptions(x.RepeatSec, "기본값 ("+repeatLabel(def.Repeat)+")"), Count: count[k.Key], Held: held[k.Key],
			UpdatedBy: x.UpdatedBy, UpdatedAt: x.UpdatedAt}
		if env == string(api.EnvProd) && row.Severity == string(notify.Warning) {
			row.Severity = string(notify.Critical)
		}
		switch row.Severity {
		case string(notify.Critical):
			row.SevClass = "bad"
		case string(notify.Warning):
			row.SevClass = "warn"
		}
		v.Rows = append(v.Rows, row)
	}
	s.render(w, http.StatusOK, "layout", "alertrules", s.appPage(r, "/alerts/rules", v))
}

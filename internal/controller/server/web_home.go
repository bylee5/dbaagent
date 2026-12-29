package server

import (
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// The 확인할 것 page (/, docs/webui.md 6.16): what needs a look now, gathered from the server
// list's problems, the system checks and the last day's alerts. Every line links where it is
// dealt with. Package updates are only counted: they wait for a maintenance window.

const (
	homeAlertsFor  = 24 * time.Hour
	homeAlertsShow = 10
)

type homeItem struct {
	Host  string
	Env   api.Env
	Chips []chip
}

type homeSection struct {
	Key, Title, Hint, Class string // Class: bad or warn, the worst chip's
	MoreURL                 string // the server list with this problem
	Items                   []homeItem
}

type homeAlert struct {
	api.AlertRecord
	SevClass string
}

type homeView struct {
	Now           time.Time
	Servers       int
	Sections      []homeSection
	System        []api.SystemProblem
	SystemChecked bool
	Alerts        []homeAlert
	AlertsTotal   int
	AlertsURL     string
	Updates       int
	UpdatesURL    string
	Running       int
	Errors        []string
	AllClear      bool
}

var homeHints = map[string]string{
	probOffline:  "agent가 5분 넘게 연락이 없습니다",
	probRepl:     "복제가 멈췄거나 늦습니다",
	probBackup:   "켜진 정책인데 26시간 안에 성공한 DB백업이 없습니다",
	probCert:     "agent 인증서가 30일 안에 끝납니다(agent가 스스로 갱신하지 못한 것)",
	probExporter: "exporter가 멈춰 모니터링이 빠집니다",
	probJob:      "서버의 마지막 실행이 실패했습니다",
}

func (s *Server) handleHomePage(w http.ResponseWriter, r *http.Request) {
	now := s.now()
	v := homeView{Now: now}
	rows, _, errs := s.serverRows(r)
	v.Errors = errs
	v.Servers = len(rows)
	for _, key := range problemOrder {
		if key == probUpdate {
			continue
		}
		sec := homeSection{Key: key, Title: problemLabels[key], Hint: homeHints[key], Class: "warn",
			MoreURL: "/servers?" + url.Values{"problem": {key}}.Encode()}
		for _, row := range rows {
			cs := row.ProblemsBy[key]
			if len(cs) == 0 {
				continue
			}
			for _, c := range cs {
				if c.Class == "bad" {
					sec.Class = "bad"
				}
			}
			sec.Items = append(sec.Items, homeItem{Host: row.Host, Env: row.Env, Chips: cs})
		}
		if len(sec.Items) > 0 {
			v.Sections = append(v.Sections, sec)
		}
	}
	for _, row := range rows {
		if row.ProblemKeys[probUpdate] {
			v.Updates++
		}
		if row.ActiveJob != nil {
			v.Running++
		}
	}
	v.UpdatesURL = "/servers?" + url.Values{"problem": {probUpdate}}.Encode()

	if st := s.systemLast(); st != nil {
		v.SystemChecked, v.System = true, st.Problems
	}

	since := now.Add(-homeAlertsFor)
	v.AlertsURL = "/alerts?period=24h&severity=critical&severity=warning"
	var as []api.AlertRecord
	if err := s.apiGet(r, "/v1/alerts?limit=500&since="+url.QueryEscape(since.UTC().Format(time.RFC3339)), &as); err != nil {
		v.Errors = append(v.Errors, "얼럿로그: "+err.Error())
	}
	for _, a := range as {
		if a.Severity != string(notify.Critical) && a.Severity != string(notify.Warning) {
			continue
		}
		v.AlertsTotal++
		if len(v.Alerts) < homeAlertsShow {
			class := "warn"
			if a.Severity == string(notify.Critical) {
				class = "bad"
			}
			v.Alerts = append(v.Alerts, homeAlert{AlertRecord: a, SevClass: class})
		}
	}
	v.AllClear = len(v.Sections) == 0 && len(v.System) == 0 && v.AlertsTotal == 0 && len(v.Errors) == 0
	s.render(w, http.StatusOK, "layout", "home", s.appPage(r, "/", v))
}

// count is "N대", the number of servers in a section.
func (h homeSection) Count() string { return strconv.Itoa(len(h.Items)) + "대" }

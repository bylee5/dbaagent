package server

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// The alert log page (docs/webui.md 6.13): what the controller sent to Slack and how its
// delivery went, newest first, filtered by env, severity, status, text and period.

const alertsPerPage = 100

type alertRow struct {
	api.AlertRecord
	StatusText, StatusClass, SevClass string
	Summary                           *api.AlertSummary // the newest model summary (log-collection.md 10)
}

type alertsView struct {
	Env, Severity, Status, Q, Period string
	Rows                             []alertRow
	NextURL                          string
	Error                            string
	KeepDays                         int
}

// alertStatusText is how a status is shown, and its chip class.
func alertStatusText(st string) (string, string) {
	switch st {
	case notify.StatusSent:
		return "보냄", "ok"
	case notify.StatusFailed:
		return "실패", "bad"
	case notify.StatusDropped:
		return "버림(큐 참)", "bad"
	case notify.StatusNoChannel:
		return "채널 없음", "warn"
	case notify.StatusOff:
		return "기록만(Slack 꺼짐)", "off"
	case notify.StatusQueued:
		return "보내는 중", "run"
	}
	return st, ""
}

func alertsQuery(q url.Values, now time.Time) (string, alertsView) {
	v := alertsView{Env: q.Get("env"), Severity: q.Get("severity"), Status: q.Get("status"), Q: strings.TrimSpace(q.Get("q")),
		Period: q.Get("period"), KeepDays: api.AlertKeepDays}
	p := url.Values{}
	set := func(k, val string) {
		if val != "" {
			p.Set(k, val)
		}
	}
	set("env", v.Env)
	set("severity", v.Severity)
	set("status", v.Status)
	set("q", v.Q)
	switch v.Period {
	case "24h":
		p.Set("since", now.Add(-24*time.Hour).UTC().Format(time.RFC3339))
	case "7d":
		p.Set("since", now.Add(-7*24*time.Hour).UTC().Format(time.RFC3339))
	case "30d":
		p.Set("since", now.Add(-30*24*time.Hour).UTC().Format(time.RFC3339))
	default:
		v.Period = ""
	}
	set("before", q.Get("before"))
	return p.Encode(), v
}

func (s *Server) handleAlertsPage(w http.ResponseWriter, r *http.Request) {
	qs, v := alertsQuery(r.URL.Query(), s.now())
	var as []api.AlertRecord
	if err := s.apiGet(r, "/v1/alerts?limit="+strconv.Itoa(alertsPerPage)+"&"+qs, &as); err != nil {
		v.Error = err.Error()
	}
	for _, a := range as {
		row := alertRow{AlertRecord: a}
		row.StatusText, row.StatusClass = alertStatusText(a.Status)
		switch a.Severity {
		case string(notify.Critical):
			row.SevClass = "bad"
		case string(notify.Warning):
			row.SevClass = "warn"
		}
		if a.Host != "" && a.Severity != string(notify.Info) {
			var ss []api.AlertSummary
			if err := s.apiGet(r, "/v1/alerts/"+strconv.FormatInt(a.ID, 10)+"/summaries", &ss); err == nil && len(ss) > 0 {
				row.Summary = &ss[len(ss)-1]
			}
		}
		v.Rows = append(v.Rows, row)
	}
	if len(as) == alertsPerPage {
		q := cloneValues(r.URL.Query())
		q.Set("before", strconv.FormatInt(as[len(as)-1].ID, 10))
		v.NextURL = "/alerts?" + q.Encode()
	}
	s.render(w, http.StatusOK, "layout", "alerts", s.appPage(r, "/alerts", v))
}

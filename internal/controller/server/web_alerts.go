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
	Href                              string            // the row's panel
	Selected                          bool
}

type alertsView struct {
	Q, Period        string
	Facets           []facet // env, severity, status (docs/webui.md 6.0)
	Shown, Total     int
	Rows             []alertRow
	Page, Pages      int
	PrevURL, NextURL string
	OlderURL         string // the next 500 older than the window
	Error            string
	KeepDays         int
	Detail           *alertRow // the panel's alert (?sel=<id>)
	ListURL          string    // the panel's close link
}

// alertsWindow is how many alerts the page reads at once: the boxes filter and count within it.
const alertsWindow = 500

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
	case notify.StatusMuted:
		return "꺼 둠", "off"
	case notify.StatusGrouped:
		return "묶음", "off"
	}
	return st, ""
}

func alertsQuery(q url.Values, now time.Time) (string, alertsView) {
	v := alertsView{Q: strings.TrimSpace(q.Get("q")), Period: q.Get("period"), KeepDays: api.AlertKeepDays}
	p := url.Values{}
	set := func(k, val string) {
		if val != "" {
			p.Set(k, val)
		}
	}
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
	q := r.URL.Query()
	qs, v := alertsQuery(q, s.now())
	var as []api.AlertRecord
	if err := s.apiGet(r, "/v1/alerts?limit="+strconv.Itoa(alertsWindow)+"&"+qs, &as); err != nil {
		v.Error = err.Error()
	}
	var sevs, sts []facetValue
	for _, sv := range []notify.Severity{notify.Critical, notify.Warning, notify.Info} {
		sevs = append(sevs, facetValue{Value: string(sv), Label: string(sv)})
	}
	for _, st := range []string{notify.StatusSent, notify.StatusFailed, notify.StatusDropped, notify.StatusNoChannel, notify.StatusOff, notify.StatusQueued, notify.StatusMuted, notify.StatusGrouped} {
		text, class := alertStatusText(st)
		sts = append(sts, facetValue{Value: st, Label: text, Class: "t-" + class})
	}
	specs := []facetSpec[api.AlertRecord]{
		envFacet(func(a api.AlertRecord) string {
			if a.Env == "" {
				return "global"
			}
			return string(a.Env)
		}, true),
		{Key: "severity", Label: "등급", Fixed: sevs, Of: func(a api.AlertRecord) string { return a.Severity }},
		{Key: "status", Label: "결과", Fixed: sts, Of: func(a api.AlertRecord) string { return a.Status }},
	}
	var shown []api.AlertRecord
	v.Facets, shown = buildFacets(as, q, specs, nil)
	v.Total, v.Shown = len(as), len(shown)
	v.Pages = max(1, (len(shown)+alertsPerPage-1)/alertsPerPage)
	v.Page, _ = strconv.Atoi(q.Get("page"))
	v.Page = min(max(v.Page, 1), v.Pages)
	pageURL := func(p int) string {
		qq := cloneValues(q)
		qq.Set("page", strconv.Itoa(p))
		return "/alerts?" + qq.Encode()
	}
	if v.Page > 1 {
		v.PrevURL = pageURL(v.Page - 1)
	}
	if v.Page < v.Pages {
		v.NextURL = pageURL(v.Page + 1)
	}
	if len(as) == alertsWindow {
		qq := cloneValues(q)
		qq.Del("page")
		qq.Set("before", strconv.FormatInt(as[len(as)-1].ID, 10))
		v.OlderURL = "/alerts?" + qq.Encode()
	}
	rowURL, list := panelLinks("/alerts", q)
	v.ListURL = list
	sel := q.Get("sel")
	mk := func(a api.AlertRecord) alertRow {
		row := alertRow{AlertRecord: a, Href: rowURL(strconv.FormatInt(a.ID, 10)), Selected: sel != "" && sel == strconv.FormatInt(a.ID, 10)}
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
		return row
	}
	for _, a := range shown[(v.Page-1)*alertsPerPage : min(v.Page*alertsPerPage, len(shown))] {
		row := mk(a)
		if row.Selected {
			d := row
			v.Detail = &d
		}
		v.Rows = append(v.Rows, row)
	}
	if v.Detail == nil && sel != "" { // an alert of the window that is not on this page
		for _, a := range as {
			if strconv.FormatInt(a.ID, 10) == sel {
				d := mk(a)
				v.Detail = &d
				break
			}
		}
	}
	s.render(w, http.StatusOK, "layout", "alerts", s.appPage(r, "/alerts", v))
}

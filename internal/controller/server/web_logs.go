package server

import (
	"fmt"
	"html/template"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The log page (docs/log-collection.md 9, docs/webui.md): search, slow queries by fingerprint,
// query records (general, audit, login failures) and changes (writes per table, DDL, security
// events). It reads through the operator API, so a viewer gets what the API gives a viewer:
// prod statement bodies take an operator of prod.

type logsView struct {
	Tab                               string
	Env, Host, Period, Since, Until   string
	Source, Q, Level                  string
	Kind, User, Op, Client, Group, FP string
	Category, Object                  string
	Res                               api.LogQueryResult
	Error                             string
	Off                               bool
	NextURL                           string
	Graph                             template.HTML
	Legend                            []graphLegend
	Periods                           []periodOpt
	SourceOpts                        []string
	FailedOnly                        bool
	Categories                        []string
	FPURL                             func(string) string
}

type periodOpt struct{ Value, Label string }

type graphLegend struct {
	Name, Class string
	Rows        uint64
}

var logPeriods = []periodOpt{{"-15m", "최근 15분"}, {"-1h", "최근 1시간"}, {"-6h", "최근 6시간"}, {"-24h", "최근 24시간"}, {"-7d", "최근 7일"}, {"-31d", "최근 31일"}}

var logTabs = map[string]string{"search": "search", "slow": "slow", "queries": "queries", "changes": "changes"}

func (s *Server) handleLogsPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := logsView{Tab: logTabs[q.Get("tab")], Env: q.Get("env"), Host: strings.TrimSpace(q.Get("host")), Period: q.Get("period"),
		Since: strings.TrimSpace(q.Get("since")), Until: strings.TrimSpace(q.Get("until")),
		Source: q.Get("source"), Q: strings.TrimSpace(q.Get("q")), Level: q.Get("level"),
		Kind: q.Get("kind"), User: strings.TrimSpace(q.Get("user")), Op: q.Get("op"), Client: strings.TrimSpace(q.Get("client")),
		Group: q.Get("group"), FP: q.Get("fingerprint"), Category: q.Get("category"), Object: strings.TrimSpace(q.Get("object")),
		Periods: logPeriods, Off: !s.logOn(),
		Categories: []string{"dcl", "system_table", "destroy", "routine", "user_admin"}}
	if v.Tab == "" {
		v.Tab = "search"
	}
	if v.Period == "" && v.Since == "" {
		v.Period = "-1h"
	}
	v.FailedOnly = v.Op == "FAILED_CONNECT"
	base := url.Values{}
	set := func(k, val string) {
		if val != "" {
			base.Set(k, val)
		}
	}
	set("env", v.Env)
	set("host", v.Host)
	if v.Since != "" {
		set("since", v.Since)
	} else {
		set("since", v.Period)
	}
	set("until", v.Until)
	common := cloneValues(base) // env, host and period only
	pageQ := cloneValues(q)
	v.FPURL = func(fp string) string {
		p := cloneValues(pageQ)
		p.Set("fingerprint", fp)
		return "/logs?" + p.Encode()
	}
	if v.Off {
		s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
		return
	}
	switch v.Tab {
	case "search":
		set("source", v.Source)
		set("q", v.Q)
		set("level", v.Level)
		set("before", q.Get("before"))
	case "slow":
		set("fingerprint", v.FP)
	case "queries":
		set("kind", v.Kind)
		set("user", v.User)
		set("op", v.Op)
		set("client", v.Client)
		set("group", v.Group)
		set("before", q.Get("before"))
	case "changes":
		set("kind", v.Kind)
		set("category", v.Category)
		set("object", v.Object)
		set("before", q.Get("before"))
	}
	if err := s.apiGet(r, "/v1/logs/"+v.Tab+"?"+base.Encode(), &v.Res); err != nil {
		v.Error = err.Error()
	}
	if v.Tab == "changes" && v.Kind == "" && v.Error == "" {
		g := cloneValues(common)
		g.Set("view", "graph")
		if v.Object != "" {
			g.Set("object", v.Object)
		}
		var gr api.LogQueryResult
		if err := s.apiGet(r, "/v1/logs/changes?"+g.Encode(), &gr); err != nil {
			v.Error = err.Error()
		} else {
			v.Graph, v.Legend = changeGraph(gr.Changes)
		}
	}
	// the next page: rows older than the last one shown
	if v.Res.More {
		var last time.Time
		switch {
		case v.Tab == "search" && len(v.Res.Logs) > 0:
			last = v.Res.Logs[len(v.Res.Logs)-1].TS
		case v.Tab == "queries" && len(v.Res.Queries) > 0:
			last = v.Res.Queries[len(v.Res.Queries)-1].TS
		case v.Tab == "changes" && len(v.Res.Changes) > 0:
			last = v.Res.Changes[len(v.Res.Changes)-1].TS
		}
		if !last.IsZero() {
			p := cloneValues(q)
			p.Set("before", last.UTC().Format(time.RFC3339Nano))
			v.NextURL = "/logs?" + p.Encode()
		}
	}
	s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
}

// graphClass is the line class of the i-th table: the palette of the diag charts (app.css
// ln0..ln7, inline styles are not allowed); ln7, gray, is "(others)".
func graphClass(i int, name string) string {
	if name == "(others)" || i > 6 {
		return "ln7"
	}
	return fmt.Sprintf("ln%d", i)
}

// changeGraph draws rows written per minute for each table as an SVG line chart.
func changeGraph(rows []api.LogChangeRow) (template.HTML, []graphLegend) {
	if len(rows) == 0 {
		return "", nil
	}
	tot := map[string]uint64{}
	series := map[string]map[int64]uint64{}
	var t0, t1 int64 = math.MaxInt64, math.MinInt64
	for _, r := range rows {
		name := strings.TrimPrefix(r.DB+"."+r.Object, ".")
		m := r.TS.Unix() / 60
		t0, t1 = min(t0, m), max(t1, m)
		if series[name] == nil {
			series[name] = map[int64]uint64{}
		}
		series[name][m] += r.Rows
		tot[name] += r.Rows
	}
	names := make([]string, 0, len(tot))
	for n := range tot {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		if names[i] == "(others)" || names[j] == "(others)" {
			return names[j] == "(others)"
		}
		if tot[names[i]] != tot[names[j]] {
			return tot[names[i]] > tot[names[j]]
		}
		return names[i] < names[j]
	})
	var peak uint64 = 1
	for _, sr := range series {
		for _, v := range sr {
			peak = max(peak, v)
		}
	}
	const W, H, L, B, T = 900.0, 220.0, 56.0, 24.0, 8.0
	span := float64(max(t1-t0, 1))
	x := func(m int64) float64 { return L + (W-L-8)*float64(m-t0)/span }
	y := func(v uint64) float64 { return T + (H-T-B)*(1-float64(v)/float64(peak)) }
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="chart tall" viewBox="0 0 %.0f %.0f" role="img" aria-label="테이블별 분당 쓰기 행 수">`, W, H)
	// axes: peak and zero on the left, first and last minute below
	fmt.Fprintf(&b, `<line x1="%.0f" y1="%.0f" x2="%.0f" y2="%.0f" class="axis"/>`, L, H-B, W-8, H-B)
	fmt.Fprintf(&b, `<text x="%.0f" y="%.0f" class="tick" text-anchor="end">%d</text>`, L-6, T+8, peak)
	fmt.Fprintf(&b, `<text x="%.0f" y="%.0f" class="tick" text-anchor="end">0</text>`, L-6, H-B)
	kstT := func(m int64) string { return time.Unix(m*60, 0).In(kstZone).Format("01-02 15:04") }
	fmt.Fprintf(&b, `<text x="%.0f" y="%.0f" class="tick">%s</text>`, L, H-6, kstT(t0))
	fmt.Fprintf(&b, `<text x="%.0f" y="%.0f" class="tick" text-anchor="end">%s</text>`, W-8, H-6, kstT(t1))
	var legend []graphLegend
	for i, n := range names {
		cls := graphClass(i, n)
		legend = append(legend, graphLegend{Name: n, Class: cls, Rows: tot[n]})
		ms := make([]int64, 0, len(series[n]))
		for m := range series[n] {
			ms = append(ms, m)
		}
		sort.Slice(ms, func(i, j int) bool { return ms[i] < ms[j] })
		var pts []string
		for j, m := range ms {
			// a minute without writes between two points drops to zero
			if j > 0 && m-ms[j-1] > 1 {
				pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(ms[j-1]+1), y(0)), fmt.Sprintf("%.1f,%.1f", x(m-1), y(0)))
			}
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", x(m), y(series[n][m])))
		}
		if len(pts) == 1 {
			fmt.Fprintf(&b, `<circle cx="%s" cy="%s" r="2.5" class="%s"><title>%s</title></circle>`,
				strings.Split(pts[0], ",")[0], strings.Split(pts[0], ",")[1], cls, template.HTMLEscapeString(n))
			continue
		}
		fmt.Fprintf(&b, `<polyline fill="none" class="%s" points="%s"><title>%s</title></polyline>`,
			cls, strings.Join(pts, " "), template.HTMLEscapeString(n))
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String()), legend
}

// serverLogsCard is the "최근 오류 로그" card of the server page.
type serverLogsCard struct {
	Host  string
	Rows  []api.LogSearchRow
	Error string
}

func (s *Server) serverLogsCard(r *http.Request, host string) *serverLogsCard {
	if !s.logOn() {
		return nil
	}
	c := &serverLogsCard{Host: host}
	var res api.LogQueryResult
	if err := s.apiGet(r, "/v1/logs/search?level=error&since=-24h&host="+url.QueryEscape(host), &res); err != nil {
		c.Error = err.Error()
		return c
	}
	if len(res.Logs) > 10 {
		res.Logs = res.Logs[:10]
	}
	c.Rows = res.Logs
	return c
}

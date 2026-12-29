package server

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The audit page (docs/webui.md 6.7): read-only, newest first, filtered by who, action,
// target, env and period, a page at a time. The API already hides rows the caller may not
// see (other people's logins unless admin).

const auditPerPage = 100

type auditRow struct {
	api.AuditEntry
	Via, ViaClass string
	IP            string
	Summary       string
	Class         string // bad: failed logins and locks; strong: secret reads, prod job creation
	JSON          string
	Href          string // the row's panel
	Selected      bool
}

type auditView struct {
	Actor, Target, Period string
	Facets                []facet // env, via, action (docs/webui.md 6.0)
	Shown, Total          int
	Rows                  []auditRow
	Page, Pages           int
	PrevURL, NextURL      string
	OlderURL, CSVURL      string
	Oldest                int64 // the window's oldest entry: where the older ones start
	Error                 string
	Detail                *auditRow // the panel's entry (?sel=<id>)
	ListURL               string    // the panel's close link
}

// auditWindow is how many entries the page reads at once: the boxes filter and count within it.
const auditWindow = 500

func auditQuery(q url.Values, now time.Time) (string, auditView) {
	v := auditView{Actor: strings.TrimSpace(q.Get("actor")), Target: strings.TrimSpace(q.Get("target")), Period: q.Get("period")}
	p := url.Values{}
	set := func(k, val string) {
		if val != "" {
			p.Set(k, val)
		}
	}
	set("actor", v.Actor)
	set("target", v.Target)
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

// auditRows reads up to limit entries and keeps those the boxes (env, via, action) let through.
func (s *Server) auditRows(r *http.Request, limit int) ([]auditRow, auditView) {
	q := r.URL.Query()
	qs, v := auditQuery(q, s.now())
	var es []api.AuditEntry
	if err := s.apiGet(r, "/v1/audit?limit="+strconv.Itoa(limit)+"&"+qs, &es); err != nil {
		v.Error = err.Error()
	}
	o := opFrom(r)
	admin := o.adminSomewhere()
	rows := make([]auditRow, 0, len(es))
	for _, e := range es {
		row := auditRow{AuditEntry: e}
		var p map[string]any
		if json.Unmarshal(e.Params, &p) != nil {
			p = nil
		}
		switch via, _ := p["via"].(string); {
		case via == "web":
			row.Via, row.ViaClass = "웹", "run"
		case strings.HasPrefix(e.Actor, "agent:") || e.Actor == "dba-controller" || strings.HasPrefix(e.Actor, "schedule"):
			row.Via = ""
		default:
			row.Via = "CLI"
		}
		row.IP, _ = p["ip"].(string)
		if !admin && e.Actor != o.User { // where others work from is for admins (6.7)
			row.IP = ""
			if _, ok := p["ip"]; ok {
				q := map[string]any{}
				_ = json.Unmarshal(e.Params, &q)
				delete(q, "ip")
				e.Params, _ = json.Marshal(q)
				row.AuditEntry.Params = e.Params
			}
		}
		delete(p, "via")
		delete(p, "ip")
		row.Summary = summarizeParams(p)
		switch {
		case e.Action == "web.login_failed" || e.Action == "web.lock":
			row.Class = "a-bad"
		case e.Action == "secret.read" || (e.Action == "job.create" && e.Env == api.EnvProd):
			row.Class = "a-strong"
		}
		if b, err := json.MarshalIndent(json.RawMessage(e.Params), "", "  "); err == nil && len(e.Params) > 0 && string(e.Params) != "null" {
			row.JSON = string(b)
		}
		rows = append(rows, row)
	}
	via := func(a auditRow) string {
		if a.Via == "" {
			return "auto"
		}
		return a.Via
	}
	specs := []facetSpec[auditRow]{
		envFacet(func(a auditRow) string { return string(a.Env) }, false),
		{Key: "via", Label: "경로", Fixed: []facetValue{{Value: "웹", Label: "웹"}, {Value: "CLI", Label: "CLI"}, {Value: "auto", Label: "agent·자동"}}, Of: via},
		{Key: "action", Label: "동작", Of: func(a auditRow) string { return a.Action }},
	}
	v.Total = len(rows)
	if len(rows) > 0 {
		v.Oldest = rows[len(rows)-1].ID
	}
	v.Facets, rows = buildFacets(rows, q, specs, nil)
	v.Shown = len(rows)
	return rows, v
}

// summarizeParams is "k=v · k=v" with the keys sorted, values cut short.
func summarizeParams(p map[string]any) string {
	if len(p) == 0 {
		return ""
	}
	keys := make([]string, 0, len(p))
	for k := range p {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		var val string
		switch x := p[k].(type) {
		case string:
			val = x
		case nil:
			continue
		default:
			b, _ := json.Marshal(x)
			val = string(b)
		}
		parts = append(parts, k+"="+short(val, 60))
	}
	return short(strings.Join(parts, " · "), 200)
}

func (s *Server) handleAuditPage(w http.ResponseWriter, r *http.Request) {
	all, v := s.auditRows(r, auditWindow)
	q := cloneValues(r.URL.Query())
	v.Pages = max(1, (len(all)+auditPerPage-1)/auditPerPage)
	v.Page, _ = strconv.Atoi(q.Get("page"))
	v.Page = min(max(v.Page, 1), v.Pages)
	pageURL := func(p int) string {
		qq := cloneValues(q)
		qq.Set("page", strconv.Itoa(p))
		return "/audit?" + qq.Encode()
	}
	if v.Page > 1 {
		v.PrevURL = pageURL(v.Page - 1)
	}
	if v.Page < v.Pages {
		v.NextURL = pageURL(v.Page + 1)
	}
	rowURL, list := panelLinks("/audit", q)
	v.ListURL = list
	sel := q.Get("sel")
	for i := range all {
		id := strconv.FormatInt(all[i].ID, 10)
		all[i].Href, all[i].Selected = rowURL(id), id == sel
		if all[i].Selected {
			d := all[i]
			v.Detail = &d
		}
	}
	v.Rows = all[(v.Page-1)*auditPerPage : min(v.Page*auditPerPage, len(all))]
	if v.Total == auditWindow && v.Oldest > 0 {
		qq := cloneValues(q)
		qq.Del("page")
		qq.Set("before", strconv.FormatInt(v.Oldest, 10))
		v.OlderURL = "/audit?" + qq.Encode()
	}
	q.Del("before")
	q.Del("page")
	q.Del("sel")
	v.CSVURL = "/audit.csv?" + q.Encode()
	s.render(w, http.StatusOK, "layout", "audit", s.appPage(r, "/audit", v))
}

// handleAuditCSV downloads up to 500 rows with the page's filters.
func (s *Server) handleAuditCSV(w http.ResponseWriter, r *http.Request) {
	rows, _ := s.auditRows(r, 500)
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="audit-`+s.now().In(kstZone).Format("20060102-1504")+`.csv"`)
	_, _ = w.Write([]byte("\xef\xbb\xbf"))
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"id", "time_kst", "actor", "via", "ip", "action", "target", "env", "params"})
	for _, e := range rows {
		_ = cw.Write([]string{fmt.Sprint(e.ID), e.Time.In(kstZone).Format("2006-01-02 15:04:05"), csvSafe(e.Actor), e.Via, e.IP,
			csvSafe(e.Action), csvSafe(e.Target), string(e.Env), csvSafe(string(e.Params))})
	}
	cw.Flush()
}

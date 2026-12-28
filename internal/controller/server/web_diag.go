package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/diag/parse"
)

// The 진단 menu (docs/diag.md 9): the capture list with its policy tab, a capture's detail with
// its tabs, and a policy's edit page. Pages read through the operator API like the others;
// graphs are drawn here as SVG (no style attributes: CSP style-src 'self').

// apiRaw is apiGet for an answer that is not JSON (a capture's file).
func (s *Server) apiRaw(r *http.Request, path string, limit int64) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, path, nil)
	if err != nil {
		return nil, nil, err
	}
	rec := &bufResponse{h: http.Header{}}
	s.web.op.ServeHTTP(rec, req)
	if rec.code >= 400 {
		var e api.ErrorResponse
		_ = json.Unmarshal(rec.buf.Bytes(), &e)
		return nil, nil, &apiError{Status: rec.code, Msg: e.Error}
	}
	b := rec.buf.Bytes()
	if limit > 0 && int64(len(b)) > limit {
		b = b[:limit]
	}
	return b, rec.h, nil
}

// ---------- list (/diag) ----------

type diagRow struct {
	api.DiagCapture
	TriggerText string
}

type diagDay struct {
	Label  string // 12/21
	Count  int
	X, H   int // bar position and height in the SVG
	Y      int
	Detail string
}

type diagListView struct {
	Tab          string // captures, policy
	Host, Per    string
	Engine       string // the manual capture's engine, from the engine box when one is checked
	Hosts        []hostLink
	Facets       []facet // env, engine, trigger (docs/webui.md 6.0)
	Shown, Total int
	Rows         []diagRow
	Days         []diagDay // the chosen server's captures per day (14 days)
	DaysMax      int
	Policies     []diagPolicyRow
	CanCapture   bool
	CaptureHosts []hostLink
	Errors       []string
}

type diagPolicyRow struct {
	api.DiagPolicy
	Triggers string
	CanEdit  bool
	Edit     string
}

func triggerText(d api.DiagCapture) string {
	if d.Trigger == api.DiagManualTrigger {
		return "수동"
	}
	if v, ok := d.Values[d.Trigger]; ok {
		return d.Trigger + " " + fmtNum(v)
	}
	return d.Trigger
}

func (s *Server) handleDiagPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	o := opFrom(r)
	v := diagListView{Tab: q.Get("tab"), Host: strings.TrimSpace(q.Get("host")), Per: q.Get("period"), Engine: q.Get("engine")}
	var agents []api.Agent
	if err := s.apiGet(r, "/v1/agents", &agents); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	sort.Slice(agents, func(i, j int) bool {
		if agents[i].Env != agents[j].Env {
			return envRank(agents[i].Env) < envRank(agents[j].Env)
		}
		return agents[i].Hostname < agents[j].Hostname
	})
	for _, a := range agents {
		v.Hosts = append(v.Hosts, hostLink{Host: a.Hostname, Env: a.Env, On: a.Hostname == v.Host})
		if o.can(a.Env, api.RoleOperator) {
			v.CaptureHosts = append(v.CaptureHosts, hostLink{Host: a.Hostname, Env: a.Env, On: a.Hostname == v.Host})
		}
	}
	v.CanCapture = len(v.CaptureHosts) > 0
	if v.Tab == "policy" {
		var ps []api.DiagPolicy
		path := "/v1/diag/policies"
		if v.Host != "" {
			path += "?host=" + url.QueryEscape(v.Host)
		}
		if err := s.apiGet(r, path, &ps); err != nil {
			v.Errors = append(v.Errors, err.Error())
		}
		for _, p := range ps {
			v.Policies = append(v.Policies, diagPolicyRow{DiagPolicy: p, Triggers: diagTriggersText(p.Triggers), CanEdit: o.can(p.Env, api.RoleOperator),
				Edit: "/diag/policy?host=" + url.QueryEscape(p.Hostname) + "&engine=" + p.Engine})
		}
		s.render(w, http.StatusOK, "layout", "diag", s.appPage(r, "/diag", v))
		return
	}
	v.Tab = "captures"
	qq := url.Values{}
	exact := false // a whole host name: the API narrows to it, and the page shows its timeline
	for _, h := range v.Hosts {
		exact = exact || h.Host == v.Host
	}
	if exact {
		qq.Set("host", v.Host)
	}
	now := s.now()
	switch v.Per {
	case "24h":
		qq.Set("from", now.Add(-24*time.Hour).UTC().Format(time.RFC3339))
	case "7d":
		qq.Set("from", now.Add(-7*24*time.Hour).UTC().Format(time.RFC3339))
	case "all":
	default:
		v.Per = "14d"
		qq.Set("from", now.Add(-14*24*time.Hour).UTC().Format(time.RFC3339))
	}
	qq.Set("limit", "500")
	var list []api.DiagCapture
	if err := s.apiGet(r, "/v1/diag/captures?"+qq.Encode(), &list); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	specs := []facetSpec[api.DiagCapture]{
		envFacet(func(d api.DiagCapture) string { return string(d.Env) }, false),
		{Key: "engine", Label: "엔진", Of: func(d api.DiagCapture) string { return d.Engine }, Label1: engineName},
		{Key: "trigger", Label: "트리거", Of: func(d api.DiagCapture) string { return d.Trigger },
			Label1: func(t string) string {
				if t == api.DiagManualTrigger {
					return "수동"
				}
				return t
			}},
	}
	var shown []api.DiagCapture
	v.Facets, shown = buildFacets(list, q, specs, func(d api.DiagCapture) bool { return v.Host == "" || exact || glob(v.Host, d.Hostname) })
	v.Total, v.Shown = len(list), len(shown)
	for _, d := range shown {
		v.Rows = append(v.Rows, diagRow{DiagCapture: d, TriggerText: triggerText(d)})
	}
	if exact {
		v.Days, v.DaysMax = s.diagTimeline(r, v.Host, now)
	}
	s.render(w, http.StatusOK, "layout", "diag", s.appPage(r, "/diag", v))
}

// diagTimeline counts a server's captures per day for 14 days (RainGauge's collection graph).
func (s *Server) diagTimeline(r *http.Request, host string, now time.Time) ([]diagDay, int) {
	var list []api.DiagCapture
	from := now.In(kstZone).Add(-13 * 24 * time.Hour)
	from = time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, kstZone)
	if err := s.apiGet(r, "/v1/diag/captures?limit=1000&host="+url.QueryEscape(host)+"&from="+url.QueryEscape(from.UTC().Format(time.RFC3339)), &list); err != nil {
		return nil, 0
	}
	days := make([]diagDay, 14)
	for i := range days {
		d := from.Add(time.Duration(i) * 24 * time.Hour)
		days[i].Label = d.Format("1/2")
	}
	for _, c := range list {
		i := int(c.StartedAt.In(kstZone).Sub(from) / (24 * time.Hour))
		if i >= 0 && i < 14 {
			days[i].Count++
		}
	}
	mx := 1
	for _, d := range days {
		mx = max(mx, d.Count)
	}
	for i := range days {
		days[i].X = 10 + i*40
		days[i].H = days[i].Count * 60 / mx
		days[i].Y = 70 - days[i].H
		days[i].Detail = fmt.Sprintf("%s %d건", days[i].Label, days[i].Count)
	}
	return days, mx
}

func diagTriggersText(ts []api.DiagTrigger) string {
	var out []string
	for _, t := range ts {
		out = append(out, describeTrigger(t))
	}
	return strings.Join(out, " · ")
}

// describeTrigger is "Threads_running > 150 (5초 연속)".
func describeTrigger(t api.DiagTrigger) string {
	what := t.Var
	switch t.Source {
	case api.DiagSourceReplicaLag:
		what = "복제 지연(초)"
	case api.DiagSourceCPU:
		what = "CPU %"
	}
	if t.Delta {
		what += "/초"
	}
	s := fmt.Sprintf("%s %s %s", what, t.Op, fmtNum(t.Value))
	if t.Cycles > 1 {
		s += fmt.Sprintf(" (%d회 연속)", t.Cycles)
	}
	return s
}

// ---------- detail (/diag/{id}) ----------
// v2.0 (docs/diag.md 9.3): the capture's record, its files as they are and a search over them.
// Graphs, summaries and verdicts are the analysis system's.

type diagTab struct {
	Key, Label string
	On         bool
}

type diagFileRow struct {
	api.DiagFile
	Kind string
	On   bool
}

type diagStat struct {
	Name, First, Last string
}

type diagView struct {
	D           api.DiagCapture
	TriggerText string
	Tab         string
	Tabs        []diagTab
	Detail      bool // the caller may read the files
	CanDelete   bool
	Prev, Next  string
	Base        string // /diag/{id}
	Errors      []string
	Notes       []string
	Values      []diagStat // trigger values
	Pages       []int
	Page        int
	PagePrev    int
	PageNext    int
	Files       []diagFileRow
	File        string
	Text        string
	TextCut     bool
	Q           string
	Ctx         int
	Results     []api.DiagSearchFile
	Searched    bool
}

var diagTabs = []diagTab{{"files", "파일", false}, {"search", "검색", false}}

const diagTextMax = 2 << 20 // a file shown in a page is cut here

func (s *Server) handleDiagCapturePage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	o := opFrom(r)
	var d api.DiagCapture
	if err := s.apiGet(r, "/v1/diag/captures/"+url.PathEscape(id), &d); err != nil {
		http.Error(w, "no capture "+id, http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	v := diagView{D: d, TriggerText: triggerText(d), Tab: q.Get("tab"), Detail: canDiagDetail(o, d.Env) && d.Status == api.DiagOK,
		Base: "/diag/" + url.PathEscape(d.ID)}
	v.CanDelete = o.can(d.Env, api.RoleOperator) && d.Env != api.EnvProd || o.can(d.Env, api.RoleAdmin)
	for _, k := range sortedKeysF(d.Values) {
		v.Values = append(v.Values, diagStat{Name: k, Last: fmtNum(d.Values[k])})
	}
	for _, f := range d.Files {
		_, kind, _ := parse.SplitName(f.Name)
		v.Files = append(v.Files, diagFileRow{DiagFile: f, Kind: kind})
	}
	// previous and next capture of the server
	var same []api.DiagCapture
	if err := s.apiGet(r, "/v1/diag/captures?limit=1000&host="+url.QueryEscape(d.Hostname)+"&engine="+d.Engine, &same); err == nil {
		for i, c := range same { // newest first
			if c.ID != d.ID {
				continue
			}
			if i+1 < len(same) {
				v.Prev = "/diag/" + url.PathEscape(same[i+1].ID)
			}
			if i > 0 {
				v.Next = "/diag/" + url.PathEscape(same[i-1].ID)
			}
		}
	}
	if v.Tab != "search" {
		v.Tab = "files"
	}
	for _, t := range diagTabs {
		t.On = t.Key == v.Tab
		v.Tabs = append(v.Tabs, t)
	}
	if v.Detail {
		s.diagTabData(r, &v)
	}
	s.render(w, http.StatusOK, "layout", "diagcapture", s.appPage(r, "/diag", v))
}

func sortedKeysF(m map[string]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (v *diagView) err(err error) {
	if err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
}

// Base0 is the capture's operator API path.
func (v *diagView) Base0() string { return "/v1/diag/captures/" + url.PathEscape(v.D.ID) }

// page picks the ?page= of n pages (1 the first; default def).
func (v *diagView) page(r *http.Request, n int, def int) int {
	p, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || p < 1 || p > n {
		p = def
	}
	v.Pages = nil
	for i := 1; i <= n; i++ {
		v.Pages = append(v.Pages, i)
	}
	v.Page = p
	if p > 1 {
		v.PagePrev = p - 1
	}
	if p < n {
		v.PageNext = p + 1
	}
	return p
}

func (s *Server) diagTabData(r *http.Request, v *diagView) {
	q := r.URL.Query()
	switch v.Tab {
	case "files":
		v.File = q.Get("file")
		for i := range v.Files {
			v.Files[i].On = v.Files[i].Name == v.File
		}
		if v.File != "" {
			s.diagText(r, v)
		}
	case "search":
		v.Q, v.File = strings.TrimSpace(q.Get("q")), q.Get("file")
		v.Ctx, _ = strconv.Atoi(q.Get("context"))
		if v.Ctx < 0 || v.Ctx > parse.MaxGrepContext {
			v.Ctx = 0
		}
		if v.Q != "" {
			v.Searched = true
			path := v.Base0() + "/search?q=" + url.QueryEscape(v.Q) + "&context=" + strconv.Itoa(v.Ctx)
			if v.File != "" {
				path += "&file=" + url.QueryEscape(v.File)
			}
			v.err(s.apiGet(r, path, &v.Results))
		}
	}
}

// diagText loads v.File: the TS page asked for (a file of several pages), else the whole file,
// cut at diagTextMax.
func (s *Server) diagText(r *http.Request, v *diagView) {
	path := v.Base0() + "/files/" + url.PathEscape(v.File)
	p, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if p < 1 {
		p = 1
	}
	b, h, err := s.apiRaw(r, path+"?page="+strconv.Itoa(p), diagTextMax)
	if err == nil {
		if n, _ := strconv.Atoi(h.Get("X-Pages")); n > 1 {
			v.page(r, n, 1)
			v.Text, v.TextCut = string(b), len(b) >= diagTextMax
			return
		}
	} else if e, ok := err.(*apiError); !ok || e.Status != http.StatusNotFound {
		v.err(err)
		return
	}
	b, _, err = s.apiRaw(r, path, diagTextMax)
	if err != nil {
		v.err(err)
		return
	}
	v.Text, v.TextCut = string(b), len(b) >= diagTextMax
}

// ---------- policy edit (/diag/policy) ----------

type diagPolicyView struct {
	P       api.DiagPolicy
	CanEdit bool
	Sources []string
	Rows    []api.DiagTrigger // the triggers and blank rows to add (10 at most)
	Builtin []string          // the default triggers, as a hint
	Presets []diagPreset      // the list of the name box: picking one fills the row
	Vars    []string          // the list of the variable box
}

type diagPreset struct {
	api.DiagTrigger
	Text string // e.g. "Threads_running > 150 (5회 연속)"
}

func (s *Server) handleDiagPolicyPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	host, eng := q.Get("host"), q.Get("engine")
	var p api.DiagPolicy
	if err := s.apiGet(r, "/v1/diag/policies/"+url.PathEscape(host)+"?engine="+url.QueryEscape(eng), &p); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	v := diagPolicyView{P: p, CanEdit: opFrom(r).can(p.Env, api.RoleOperator)}
	v.Sources = []string{api.DiagSourceStatus, api.DiagSourceReplicaLag, api.DiagSourceCPU}
	switch p.Engine {
	case api.EngineMongoDB:
		v.Sources = []string{api.DiagSourceServerStatus, api.DiagSourceCPU}
	case api.EnginePostgreSQL:
		v.Sources = []string{api.DiagSourcePGStat, api.DiagSourceReplicaLag, api.DiagSourceCPU}
	}
	v.Rows = append(v.Rows, p.Triggers...)
	for len(v.Rows) < 10 && len(v.Rows) < len(p.Triggers)+3 {
		v.Rows = append(v.Rows, api.DiagTrigger{Op: ">", Cycles: 5})
	}
	for _, t := range api.DefaultDiagPolicy(p.Env, p.Hostname, p.Engine).Triggers {
		v.Builtin = append(v.Builtin, t.Name+": "+describeTrigger(t))
	}
	for _, t := range api.DiagTriggerPresets(p.Engine) {
		v.Presets = append(v.Presets, diagPreset{t, describeTrigger(t)})
	}
	v.Vars = api.DiagVars(p.Engine)
	s.render(w, http.StatusOK, "layout", "diagpolicy", s.appPage(r, "/diag", v))
}

// ---------- the server page's card ----------

type diagCard struct {
	Engines []diagCardEngine
	Recent  []diagRow
	CanRun  bool
	Host    string
}

type diagCardEngine struct {
	Engine   string
	Enabled  bool
	Custom   bool
	Triggers string
	Edit     string
}

func (s *Server) diagCardOf(r *http.Request, a api.Agent, errs *[]string) *diagCard {
	var ps []api.DiagPolicy
	if err := s.apiGet(r, "/v1/diag/policies?host="+url.QueryEscape(a.Hostname), &ps); err != nil {
		*errs = append(*errs, err.Error())
		return nil
	}
	if len(ps) == 0 {
		return nil
	}
	c := &diagCard{CanRun: opFrom(r).can(a.Env, api.RoleOperator), Host: a.Hostname}
	for _, p := range ps {
		c.Engines = append(c.Engines, diagCardEngine{Engine: p.Engine, Enabled: p.Enabled, Custom: !p.Builtin, Triggers: diagTriggersText(p.Triggers),
			Edit: "/diag/policy?host=" + url.QueryEscape(a.Hostname) + "&engine=" + p.Engine})
	}
	var list []api.DiagCapture
	if err := s.apiGet(r, "/v1/diag/captures?limit=3&host="+url.QueryEscape(a.Hostname), &list); err == nil {
		for _, d := range list {
			c.Recent = append(c.Recent, diagRow{DiagCapture: d, TriggerText: triggerText(d)})
		}
	}
	return c
}

func kstSec(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.In(kstZone).Format("2006-01-02 15:04:05")
}

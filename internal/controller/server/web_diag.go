package server

import (
	"encoding/json"
	"fmt"
	"math"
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
	Tab                             string // captures, policy
	Env, Host, Engine, Trigger, Per string
	Hosts                           []hostLink
	Triggers                        []string
	Rows                            []diagRow
	Days                            []diagDay // the chosen server's captures per day (14 days)
	DaysMax                         int
	Policies                        []diagPolicyRow
	CanCapture                      bool
	CaptureHosts                    []hostLink
	Errors                          []string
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
	v := diagListView{Tab: q.Get("tab"), Env: q.Get("env"), Host: q.Get("host"), Engine: q.Get("engine"), Trigger: q.Get("trigger"), Per: q.Get("period")}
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
	for _, k := range []string{"env", "host", "engine", "trigger"} {
		if x := q.Get(k); x != "" {
			qq.Set(k, x)
		}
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
	seen := map[string]bool{}
	for _, d := range list {
		v.Rows = append(v.Rows, diagRow{DiagCapture: d, TriggerText: triggerText(d)})
		if !seen[d.Trigger] {
			seen[d.Trigger] = true
			v.Triggers = append(v.Triggers, d.Trigger)
		}
	}
	sort.Strings(v.Triggers)
	if v.Trigger != "" && !seen[v.Trigger] {
		v.Triggers = append(v.Triggers, v.Trigger)
	}
	if v.Host != "" {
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

type diagTab struct {
	Key, Label string
	On         bool
}

type diagFileRow struct {
	api.DiagFile
	Kind string
	On   bool
}

type diagChart struct {
	Title   string
	Lines   []diagLine
	Missing []string
	YMax    string
	From    string
	To      string
	Rate    bool
}

type diagLine struct {
	Name   string
	Points string
	Class  string
	Last   string
	Peak   string
}

type diagTable struct {
	Cols []string
	Rows [][]diagCell
}

type diagCell struct {
	Text  string
	Title string // the whole value when Text is cut
	Num   bool
}

type diagQuery struct {
	Who, Time, Text, Title string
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
	Notes       []string   // what the capture lacks: not an error
	Values      []diagStat // trigger values
	Stats       []diagStat // first and last of key series
	Slow        []diagQuery
	Charts      []diagChart
	Presets     []string
	Preset      string
	Table       *diagTable
	Pages       []int
	Page        int
	PagePrev    int
	PageNext    int
	PageTS      string
	ShowAll     bool // processlist Sleep / currentOp background
	Hidden      int  // rows hidden by !ShowAll
	Files       []diagFileRow
	File        string
	Text        string
	TextCut     bool
	Mutex       []parse.MutexDelta
	Lsof        *parse.LsofSummary
	Q           string
	Ctx         int
	Results     []api.DiagSearchFile
	Searched    bool
	OSKinds     []string
	OSKind      string
}

var diagTabsMySQL = []diagTab{{"summary", "요약", false}, {"processlist", "processlist", false}, {"status", "status 그래프", false},
	{"innodb", "InnoDB", false}, {"lock", "lock 대기", false}, {"mutex", "mutex", false}, {"os", "OS", false}, {"files", "파일", false}, {"search", "검색", false}}

var diagTabsMongo = []diagTab{{"summary", "요약", false}, {"currentop", "currentOp", false}, {"serverstatus", "serverStatus 그래프", false},
	{"top", "top", false}, {"os", "OS", false}, {"files", "파일", false}, {"search", "검색", false}}

// diagOSKinds are the server files of the OS tab, in the order shown.
var diagOSKinds = []string{"loadavg", "meminfo", "top", "vmstat", "df", "ps", "diskstats", "procstat", "procvmstat", "netdev", "netsnmp", "interrupts", "lsof", "pmap", "output"}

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
	v.CanDelete = d.Status == api.DiagOK && (o.can(d.Env, api.RoleOperator) && d.Env != api.EnvProd || o.can(d.Env, api.RoleAdmin))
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
	tabs := diagTabsMySQL
	if d.Engine == api.EngineMongoDB {
		tabs = diagTabsMongo
	}
	known := false
	for _, t := range tabs {
		known = known || t.Key == v.Tab
	}
	if !known || !v.Detail {
		v.Tab = "summary"
	}
	for _, t := range tabs {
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

func (v *diagView) fileOf(kind string) string {
	for _, f := range v.Files {
		if f.Kind == kind {
			return f.Name
		}
	}
	return ""
}

func (v *diagView) err(err error) {
	if err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
}

func (s *Server) diagView(r *http.Request, v *diagView, kind string, out any) error {
	return s.apiGet(r, v.Base0()+"/view/"+kind, out)
}

// Base0 is the capture's operator API path.
func (v *diagView) Base0() string { return "/v1/diag/captures/" + url.PathEscape(v.D.ID) }

// page picks the ?page= of n pages (1 the first; default the last).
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
	v.ShowAll = q.Get("all") == "1"
	switch v.Tab {
	case "summary":
		s.diagSummary(r, v)
	case "processlist", "lock":
		kind := map[string]string{"processlist": "processlist", "lock": "lock-waits"}[v.Tab]
		if v.Tab == "lock" && q.Get("view") == "trx" {
			kind = "innodb-trx"
		}
		if v.fileOf(kind) == "" {
			v.Notes = append(v.Notes, "이 수집에는 "+kind+" 파일이 없습니다.")
			return
		}
		var pages []DiagPage
		if err := s.diagView(r, v, kind, &pages); err != nil {
			v.err(err)
			return
		}
		if len(pages) == 0 {
			return
		}
		p := v.page(r, len(pages), 1)
		pg := pages[p-1]
		v.PageTS = kstSec(pg.TS)
		v.Table = rowsTable(pg.Rows, func(row parse.Row) bool {
			return v.Tab == "processlist" && !v.ShowAll && (row.Get("Command") == "Sleep" || row.Get("Command") == "Daemon" && row.Get("User") == "event_scheduler")
		}, &v.Hidden)
	case "status", "serverstatus":
		var sr DiagSeries
		if err := s.diagView(r, v, v.Tab, &sr); err != nil {
			v.err(err)
			return
		}
		v.Preset = q.Get("preset")
		for _, p := range sr.Presets {
			v.Presets = append(v.Presets, p.Name)
		}
		for _, p := range sr.Presets {
			if v.Preset != "" && p.Name != v.Preset {
				continue
			}
			v.Charts = append(v.Charts, seriesChart(p, sr))
		}
	case "currentop":
		var pages []parse.OpPage
		if err := s.diagView(r, v, "currentop", &pages); err != nil {
			v.err(err)
			return
		}
		if len(pages) == 0 {
			return
		}
		p := v.page(r, len(pages), 1)
		pg := pages[p-1]
		v.PageTS = kstSec(pg.TS)
		v.Table = &diagTable{Cols: []string{"opid", "client", "user", "op", "ns", "secs", "plan", "lock 대기", "yields", "command"}}
		for _, op := range pg.Ops {
			if op.Background && !v.ShowAll {
				v.Hidden++
				continue
			}
			v.Table.Rows = append(v.Table.Rows, []diagCell{{Text: op.Opid, Num: true}, cell(op.Client), cell(op.User), cell(op.Op), cell(op.NS),
				{Text: strconv.FormatFloat(op.Secs, 'f', 3, 64), Num: true}, cell(op.PlanSummary), cell(yesNoKo(op.WaitingForLock)),
				{Text: strconv.FormatInt(op.NumYields, 10), Num: true}, cutCell(op.Command, 300)})
		}
	case "innodb":
		n := "1"
		if q.Get("which") == "2" {
			n = "2"
		}
		v.File = v.fileOf("innodbstatus" + n)
		s.diagText(r, v, 0)
	case "mutex":
		if v.fileOf("mutex-status1") == "" || v.fileOf("mutex-status2") == "" {
			v.Notes = append(v.Notes, "이 수집에는 mutex 파일(시작·끝)이 없습니다.")
			return
		}
		v.err(s.diagView(r, v, "mutex", &v.Mutex))
	case "top":
		// "top" in the samples of docs/diag.md 2, taken before the OS collector wrote its own "top"
		if v.File = v.fileOf("mongotop"); v.File == "" {
			v.File = v.fileOf("top")
		}
		s.diagText(r, v, -1)
	case "os":
		for _, k := range diagOSKinds {
			if v.fileOf(k) != "" {
				v.OSKinds = append(v.OSKinds, k)
			}
		}
		kind := q.Get("kind")
		if v.fileOf(kind) == "" && len(v.OSKinds) > 0 {
			kind = v.OSKinds[0]
		}
		v.OSKind, v.File = kind, v.fileOf(kind)
		if kind == "lsof" {
			var l parse.LsofSummary
			if err := s.diagView(r, v, "lsof", &l); err == nil {
				v.Lsof = &l
			}
		}
		s.diagText(r, v, -1)
	case "files":
		v.File = q.Get("file")
		for i := range v.Files {
			v.Files[i].On = v.Files[i].Name == v.File
		}
		if v.File != "" {
			s.diagText(r, v, -1)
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

// diagText loads v.File: a TS page of it (page -1: the page asked for, else the first one;
// a file without TS pages is shown whole), cut at diagTextMax.
func (s *Server) diagText(r *http.Request, v *diagView, page int) {
	if v.File == "" {
		v.Notes = append(v.Notes, "이 수집에는 그 파일이 없습니다.")
		return
	}
	path := v.Base0() + "/files/" + url.PathEscape(v.File)
	if page != 0 {
		// the number of pages comes with the first one
		p, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if p < 1 {
			p = 1
		}
		b, h, err := s.apiRaw(r, path+"?page="+strconv.Itoa(p), diagTextMax)
		if err == nil {
			n, _ := strconv.Atoi(h.Get("X-Pages"))
			if n > 1 {
				v.page(r, n, 1)
			}
			if n == 1 { // one page: the whole file reads better, TS line included
				b, _, err = s.apiRaw(r, path, diagTextMax)
			}
			v.Text, v.TextCut = string(b), len(b) >= diagTextMax
			return
		}
		if e, ok := err.(*apiError); !ok || e.Status != http.StatusNotFound {
			v.err(err)
			return
		}
	}
	b, _, err := s.apiRaw(r, path, diagTextMax)
	if err != nil {
		v.err(err)
		return
	}
	v.Text, v.TextCut = string(b), len(b) >= diagTextMax
}

func cell(s string) diagCell { return diagCell{Text: s} }

func cutCell(s string, n int) diagCell {
	if len([]rune(s)) <= n {
		return diagCell{Text: s}
	}
	return diagCell{Text: string([]rune(s)[:n]) + "…", Title: truncRunes(s, 4000)}
}

func yesNoKo(b bool) string {
	if b {
		return "예"
	}
	return ""
}

// rowsTable makes a table of vertical rows; hide drops rows and counts them in hidden.
func rowsTable(rows []parse.Row, hide func(parse.Row) bool, hidden *int) *diagTable {
	t := &diagTable{}
	idx := map[string]int{}
	for _, row := range rows {
		for _, f := range row {
			if _, ok := idx[f.Name]; !ok {
				idx[f.Name] = len(t.Cols)
				t.Cols = append(t.Cols, f.Name)
			}
		}
	}
	for _, row := range rows {
		if hide != nil && hide(row) {
			*hidden++
			continue
		}
		cells := make([]diagCell, len(t.Cols))
		for _, f := range row {
			c := cutCell(f.Value, 300)
			if _, err := strconv.ParseFloat(f.Value, 64); err == nil {
				c.Num = true
			}
			cells[idx[f.Name]] = c
		}
		t.Rows = append(t.Rows, cells)
	}
	return t
}

// diagSummary fills the 요약 tab: key series first and last, and the longest queries.
func (s *Server) diagSummary(r *http.Request, v *diagView) {
	if v.D.Engine == api.EngineMySQL {
		if v.fileOf("mysqladmin") != "" {
			var sr DiagSeries
			if err := s.diagView(r, v, "status", &sr); err == nil {
				for _, n := range []string{"Threads_running", "Threads_connected", "Innodb_row_lock_current_waits", "Questions", "Innodb_buffer_pool_wait_free"} {
					if st, ok := firstLast(sr, n); ok {
						v.Stats = append(v.Stats, st)
					}
				}
			}
		}
		if v.fileOf("processlist") != "" {
			var pages []DiagPage
			if err := s.diagView(r, v, "processlist", &pages); err == nil {
				best := map[string]diagQuery{}
				secs := map[string]float64{}
				for _, p := range pages {
					for _, row := range p.Rows {
						if row.Get("Command") == "Sleep" || row.Get("Info") == "" || strings.EqualFold(row.Get("Info"), "SHOW FULL PROCESSLIST") {
							continue
						}
						t, _ := strconv.ParseFloat(row.Get("Time"), 64)
						id := row.Get("Id")
						if t >= secs[id] {
							secs[id] = t
							c := cutCell(row.Get("Info"), 200)
							best[id] = diagQuery{Who: row.Get("User") + "@" + row.Get("db"), Time: fmtNum(t) + "초", Text: c.Text, Title: c.Title}
						}
					}
				}
				v.Slow = topQueries(best, secs)
			}
		}
		return
	}
	if v.fileOf("serverstatus") != "" {
		var sr DiagSeries
		if err := s.diagView(r, v, "serverstatus", &sr); err == nil {
			for _, n := range []string{"connections.current", "connections.active", "globalLock.currentQueue.total", "wiredTiger.cache.bytes currently in the cache", "opcounters.query"} {
				if st, ok := firstLast(sr, n); ok {
					v.Stats = append(v.Stats, st)
				}
			}
		}
	}
	if v.fileOf("currentop") != "" {
		var pages []parse.OpPage
		if err := s.diagView(r, v, "currentop", &pages); err == nil {
			best := map[string]diagQuery{}
			secs := map[string]float64{}
			for _, p := range pages {
				for _, op := range p.Ops {
					if op.Background || op.Opid == "" {
						continue
					}
					if op.Secs >= secs[op.Opid] {
						secs[op.Opid] = op.Secs
						c := cutCell(op.Command, 200)
						best[op.Opid] = diagQuery{Who: op.User + " " + op.Client, Time: strconv.FormatFloat(op.Secs, 'f', 2, 64) + "초", Text: op.NS + " " + c.Text, Title: c.Title}
					}
				}
			}
			v.Slow = topQueries(best, secs)
		}
	}
}

func topQueries(best map[string]diagQuery, secs map[string]float64) []diagQuery {
	ids := make([]string, 0, len(best))
	for id := range best {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if secs[ids[i]] != secs[ids[j]] {
			return secs[ids[i]] > secs[ids[j]]
		}
		return ids[i] < ids[j]
	})
	var out []diagQuery
	for _, id := range ids {
		if len(out) == 5 {
			break
		}
		out = append(out, best[id])
	}
	return out
}

func firstLast(sr DiagSeries, name string) (diagStat, bool) {
	vals := sr.Values[name]
	var first, last *float64
	for _, x := range vals {
		if x == nil {
			continue
		}
		if first == nil {
			first = x
		}
		last = x
	}
	if first == nil {
		return diagStat{}, false
	}
	return diagStat{Name: name, First: fmtNum(*first), Last: fmtNum(*last)}, true
}

// chart geometry (viewBox units)
const (
	chartW, chartH = 600, 140
	chartPad       = 8 // above the highest value
	chartLines     = 8
)

// seriesChart draws a preset: counters as a rate per second between samples.
func seriesChart(p DiagPreset, sr DiagSeries) diagChart {
	c := diagChart{Title: p.Name, Missing: p.Missing}
	if len(sr.Times) > 0 && !sr.Times[0].IsZero() {
		c.From, c.To = sr.Times[0].In(kstZone).Format("15:04:05"), sr.Times[len(sr.Times)-1].In(kstZone).Format("15:04:05")
	}
	type line struct {
		name string
		y    []float64 // NaN: no value
	}
	var lines []line
	ymax := 0.0
	for _, name := range p.Vars {
		raw := sr.Values[name]
		y := make([]float64, len(raw))
		for i, x := range raw {
			y[i] = math.NaN()
			if x == nil {
				continue
			}
			if !sr.Counter[name] {
				y[i] = *x
				continue
			}
			c.Rate = true
			if i == 0 || raw[i-1] == nil || *x < *raw[i-1] {
				continue
			}
			dt := 1.0
			if i < len(sr.Times) && !sr.Times[i].IsZero() && !sr.Times[i-1].IsZero() {
				if d := sr.Times[i].Sub(sr.Times[i-1]).Seconds(); d > 0 {
					dt = d
				}
			}
			y[i] = (*x - *raw[i-1]) / dt
		}
		for _, x := range y {
			if !math.IsNaN(x) {
				ymax = math.Max(ymax, x)
			}
		}
		lines = append(lines, line{name, y})
		if len(lines) == chartLines {
			break
		}
	}
	if ymax <= 0 {
		ymax = 1
	}
	c.YMax = fmtNum(math.Round(ymax*100) / 100)
	for i, l := range lines {
		n := len(l.y)
		var pts []string
		var last, peak float64
		has := false
		for j, y := range l.y {
			if math.IsNaN(y) {
				continue
			}
			x := 0.0
			if n > 1 {
				x = float64(j) * chartW / float64(n-1)
			}
			pts = append(pts, fmt.Sprintf("%.1f,%.1f", x, chartH-y/ymax*(chartH-chartPad)))
			last = y
			if !has || y > peak {
				peak = y
			}
			has = true
		}
		dl := diagLine{Name: l.name, Points: strings.Join(pts, " "), Class: "ln" + strconv.Itoa(i)}
		if has {
			dl.Last, dl.Peak = fmtNum(math.Round(last*100)/100), fmtNum(math.Round(peak*100)/100)
		}
		c.Lines = append(c.Lines, dl)
	}
	return c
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
	if p.Engine == api.EngineMongoDB {
		v.Sources = []string{api.DiagSourceServerStatus, api.DiagSourceCPU}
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

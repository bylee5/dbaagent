package server

import (
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

// The log collection page (docs/log-collection.md 9, LA48): four tabs.
//   /logs          수집 현황: is every server and source being collected
//   /logs/policy   수집 정책: what each server sends; the remote sources
//   /logs/sources/new, /logs/sources/{name}: add or change an S3 or CloudWatch source
//   /logs/search   로그 조회: the rows of one table with their fingerprint and digest
//   /logs/storage  저장소: how big each table is and how long it keeps rows
// No counting by pattern, no graphs of the data itself (LA43, LA47): that is the analysis
// system's. Pages read through the operator API, so a viewer gets what the API gives a viewer.

type periodOpt struct{ Value, Label string }

var logPeriods = []periodOpt{{"-15m", "최근 15분"}, {"-1h", "최근 1시간"}, {"-6h", "최근 6시간"}, {"-24h", "최근 24시간"}, {"-7d", "최근 7일"}}

// logTables are the tables of the search tab: URL value, API path, label.
var logTables = []struct{ Key, API, Label string }{
	{"logs", "search", "로그"}, {"slow", "slow", "slow query"}, {"queries", "queries", "쿼리 기록"}, {"changes", "changes", "변경"},
}

// logsBase is what every tab shares.
type logsBase struct {
	Tab   string
	Env   string
	Off   bool
	Error string
}

func (s *Server) logsBase(r *http.Request, tab string) logsBase {
	return logsBase{Tab: tab, Env: r.URL.Query().Get("env"), Off: !s.logOn()}
}

// ---------- ① 수집 현황 ----------

type logStatusRow struct {
	Env              api.Env
	Host, Source     string
	State, StateText string // ok, lag, error, waiting, off
	LastSent         *time.Time
	LagSec           float64
	Gaps             int
	Error            string
	Hourly           []uint64
	HourlyMax        uint64
	LastHour         uint64
	TodayRows        uint64
	TodayBytes       uint64
	SearchURL        string
}

type logStatusSum struct {
	Env                              api.Env
	Sources, OK, Lag, Bad, Wait, Off int
	LastHour, TodayRows, TodayBytes  uint64
}

type logsStatusView struct {
	logsBase
	Sums       []logStatusSum
	Rows       []logStatusRow
	Collectors []api.LogCollector
}

// logLagLimit is when a source that keeps sending counts as late (5.3).
const logLagLimit = 15 * time.Minute

func logStateOf(st api.LogStatus) (string, string) {
	switch st.State {
	case api.LogStateFailing, api.LogStateStopped:
		return "error", "오류"
	case api.LogStateWaiting:
		return "waiting", "없음"
	}
	if st.LagSec > logLagLimit.Seconds() {
		return "lag", "지연"
	}
	return "ok", "정상"
}

func (s *Server) handleLogsPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if t := q.Get("tab"); t != "" { // links of the old page: ?tab=search|slow|queries|changes
		q.Del("tab")
		if t == "search" {
			t = "logs"
		}
		q.Set("table", t)
		http.Redirect(w, r, "/logs/search?"+q.Encode(), http.StatusFound)
		return
	}
	v := logsStatusView{logsBase: s.logsBase(r, "status")}
	if v.Off {
		s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
		return
	}
	var status []api.LogStatus
	var vol []api.LogVolume
	var pols []api.LogPolicy
	var errs []string
	if err := s.apiGet(r, "/v1/log-status", &status); err != nil {
		errs = append(errs, "상태: "+err.Error())
	}
	if err := s.apiGet(r, "/v1/logs/volume", &vol); err != nil {
		errs = append(errs, "받은 양: "+err.Error())
	}
	if err := s.apiGet(r, "/v1/log-policies", &pols); err != nil {
		errs = append(errs, "정책: "+err.Error())
	}
	_ = s.apiGet(r, "/v1/log-collector", &v.Collectors)
	v.Error = strings.Join(errs, " · ")
	envOK := func(e api.Env) bool { return v.Env == "" || string(e) == v.Env }
	byKey := map[string]*logStatusRow{}
	var keys []string
	row := func(env api.Env, host, src string) *logStatusRow {
		k := string(env) + "|" + host + "|" + src
		if x := byKey[k]; x != nil {
			return x
		}
		p := url.Values{"host": {host}, "source": {src}, "env": {string(env)}, "period": {"-1h"}}
		x := &logStatusRow{Env: env, Host: host, Source: src, State: "ok", StateText: "정상", SearchURL: "/logs/search?" + logSearchQuery(src, p)}
		byKey[k] = x
		keys = append(keys, k)
		return x
	}
	for _, st := range status {
		if st.Source == api.LogSrcMySQLAuditVars || !envOK(st.Env) {
			continue
		}
		x := row(st.Env, st.Hostname, st.Source)
		x.State, x.StateText = logStateOf(st)
		x.LastSent, x.LagSec, x.Gaps, x.Error = st.LastSentAt, st.LagSec, st.Gaps, st.Error
	}
	for _, vv := range vol {
		if !envOK(vv.Env) {
			continue
		}
		x := row(vv.Env, vv.Host, vv.Source)
		x.Hourly, x.LastHour, x.TodayRows, x.TodayBytes = vv.Hourly, vv.LastHour, vv.TodayRows, vv.TodayByte
		for _, n := range vv.Hourly {
			x.HourlyMax = max(x.HourlyMax, n)
		}
	}
	for _, p := range pols {
		if !p.Enabled && envOK(p.Env) {
			x := row(p.Env, p.Hostname, "(정책 꺼짐)")
			x.State, x.StateText = "off", "꺼짐"
		}
	}
	rank := map[string]int{"error": 0, "lag": 1, "waiting": 2, "ok": 3, "off": 4}
	for _, k := range keys {
		v.Rows = append(v.Rows, *byKey[k])
	}
	sort.SliceStable(v.Rows, func(i, j int) bool {
		a, b := v.Rows[i], v.Rows[j]
		if ra, rb := rank[a.State], rank[b.State]; ra != rb {
			return ra < rb
		}
		if (a.Gaps > 0) != (b.Gaps > 0) {
			return a.Gaps > 0
		}
		if a.Env != b.Env {
			return envRank(a.Env) < envRank(b.Env)
		}
		if a.Host != b.Host {
			return a.Host < b.Host
		}
		return a.Source < b.Source
	})
	sums := map[api.Env]*logStatusSum{}
	for _, x := range v.Rows {
		sm := sums[x.Env]
		if sm == nil {
			sm = &logStatusSum{Env: x.Env}
			sums[x.Env] = sm
		}
		switch x.State {
		case "off":
			sm.Off++
			continue
		case "error":
			sm.Bad++
		case "lag":
			sm.Lag++
		case "waiting":
			sm.Wait++
		default:
			sm.OK++
		}
		sm.Sources++
		sm.LastHour += x.LastHour
		sm.TodayRows += x.TodayRows
		sm.TodayBytes += x.TodayBytes
	}
	for _, e := range allEnvs {
		if sm := sums[e]; sm != nil {
			v.Sums = append(v.Sums, *sm)
		}
	}
	s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
}

// logSearchQuery is the search tab's query for a source: the table its rows go to.
func logSearchQuery(src string, p url.Values) string {
	t := "logs"
	switch {
	case strings.Contains(src, "slow"):
		t = "slow"
	case strings.Contains(src, "general") || strings.Contains(src, "audit"):
		t = "queries"
	case strings.Contains(src, "binlog") || strings.Contains(src, "oplog"):
		t = "changes"
	}
	p.Set("table", t)
	return p.Encode()
}

// ---------- ② 수집 정책 ----------

type logsPolicyView struct {
	logsBase
	Policies   []logPolicyRow
	Sources    []logSourceRow
	CanAdd     bool // admin of some env: may add an S3 or CloudWatch source
	HostMap    []api.LogHostMap
	Collectors []api.LogCollector
	AllSources []string
}

// logSourceRow is a remote source in the policy tab. Form: an S3 or CloudWatch source, changed
// on its own page; the other kinds are changed with dbactl (their env is found per server).
type logSourceRow struct {
	api.LogSource
	CanEdit bool
	Form    bool
}

type logPolicyRow struct {
	api.LogPolicy
	CanEdit bool
	On      map[string]bool
}

func (s *Server) handleLogsPolicyPage(w http.ResponseWriter, r *http.Request) {
	v := logsPolicyView{logsBase: s.logsBase(r, "policy"), AllSources: api.LogLocalSources}
	o := opFrom(r)
	var pols []api.LogPolicy
	var errs []string
	if err := s.apiGet(r, "/v1/log-policies", &pols); err != nil {
		errs = append(errs, err.Error())
	}
	if !v.Off {
		var srcs []api.LogSource
		_ = s.apiGet(r, "/v1/log-sources", &srcs)
		for _, src := range srcs {
			if v.Env != "" && string(src.Env) != v.Env {
				continue
			}
			v.Sources = append(v.Sources, logSourceRow{LogSource: src, CanEdit: o.canWriteSource(src), Form: logSourceForm(src.Kind)})
		}
		v.CanAdd = len(adminEnvs(o)) > 0
		_ = s.apiGet(r, "/v1/log-host-map", &v.HostMap)
		_ = s.apiGet(r, "/v1/log-collector", &v.Collectors)
	}
	for _, p := range pols {
		if v.Env != "" && string(p.Env) != v.Env {
			continue
		}
		on := map[string]bool{}
		for _, src := range p.Sources {
			on[src] = true
		}
		v.Policies = append(v.Policies, logPolicyRow{LogPolicy: p, CanEdit: o.can(p.Env, api.RoleOperator), On: on})
	}
	v.Error = strings.Join(errs, " · ")
	s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
}

// ---------- ② 원격 출처 등록·수정 (S3·CloudWatch) ----------

// logSourceForm says whether the web form changes sources of kind: S3 and CloudWatch, whose
// rows take the env of the source. rds, ec2 and upload find the env per server and need an admin
// of every env; they stay with dbactl.
func logSourceForm(kind string) bool { return kind == api.LogKindS3 || kind == api.LogKindCloudWatch }

func adminEnvs(o operator) []api.Env {
	var out []api.Env
	for _, e := range allEnvs {
		if o.can(e, api.RoleAdmin) {
			out = append(out, e)
		}
	}
	return out
}

type logSourceView struct {
	logsBase
	New        bool
	CanEdit    bool
	Src        api.LogSource
	Groups     string // one log group a line
	StartAt    string // RFC 3339 UTC
	Formats    []string
	Collectors []api.LogCollector
	Envs       []api.Env // envs the person may save a source in
}

// handleLogSourcePage: GET /logs/sources/new[?kind=s3|cloudwatch], GET /logs/sources/{name}.
// The form saves through PUT /v1/log-sources/{name} after a log_source_check (monitor.js), like
// dbactl log source add|set.
func (s *Server) handleLogSourcePage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	o := opFrom(r)
	v := logSourceView{logsBase: s.logsBase(r, "policy"), New: name == "", Formats: api.LogRemoteFormats, Envs: adminEnvs(o)}
	if v.Off {
		s.render(w, http.StatusOK, "layout", "logsource", s.appPage(r, "/logs", v))
		return
	}
	_ = s.apiGet(r, "/v1/log-collector", &v.Collectors)
	if v.New {
		v.Src = api.LogSource{Kind: api.LogKindCloudWatch, Enabled: true, SkipManaged: true}
		if r.URL.Query().Get("kind") == api.LogKindS3 {
			v.Src.Kind = api.LogKindS3
		}
		if e := api.Env(v.Env); slices.Contains(v.Envs, e) {
			v.Src.Env = e
		} else if len(v.Envs) > 0 {
			v.Src.Env = v.Envs[len(v.Envs)-1] // dev first: the least to lose while trying a source
		}
		v.Src.Location.Region = api.LogDefaultRegion
	} else {
		if err := s.apiGet(r, "/v1/log-sources/"+url.PathEscape(name), &v.Src); err != nil {
			v.Error = err.Error()
			s.render(w, http.StatusNotFound, "layout", "logsource", s.appPage(r, "/logs", v))
			return
		}
		if !logSourceForm(v.Src.Kind) {
			http.Redirect(w, r, "/logs/policy", http.StatusFound)
			return
		}
	}
	v.CanEdit = len(v.Envs) > 0 && (v.New || o.canWriteSource(v.Src))
	v.Groups = strings.Join(v.Src.Location.Groups, "\n")
	if v.Src.StartAt != nil {
		v.StartAt = v.Src.StartAt.UTC().Format(time.RFC3339)
	}
	s.render(w, http.StatusOK, "layout", "logsource", s.appPage(r, "/logs", v))
}

// ---------- ③ 로그 조회 ----------

type logsSearchView struct {
	logsBase
	Table                      string
	Tables                     []struct{ Key, API, Label string }
	Host, Period, Since, Until string
	Source, Q, Level, Digest   string
	Kind, User, Op, Client, DB string
	Category, Object           string
	Periods                    []periodOpt
	Categories                 []string
	Res                        api.LogQueryResult
	NextURL                    string
	DigestURL                  func(string) string
}

func (s *Server) handleLogsSearchPage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	v := logsSearchView{logsBase: s.logsBase(r, "search"), Table: q.Get("table"), Tables: logTables,
		Host: strings.TrimSpace(q.Get("host")), Period: q.Get("period"),
		Since: strings.TrimSpace(q.Get("since")), Until: strings.TrimSpace(q.Get("until")),
		Source: strings.TrimSpace(q.Get("source")), Q: strings.TrimSpace(q.Get("q")), Level: q.Get("level"),
		Digest: strings.TrimSpace(q.Get("digest")), Kind: q.Get("kind"), User: strings.TrimSpace(q.Get("user")),
		Op: strings.TrimSpace(q.Get("op")), Client: strings.TrimSpace(q.Get("client")), DB: strings.TrimSpace(q.Get("db")),
		Category: q.Get("category"), Object: strings.TrimSpace(q.Get("object")), Periods: logPeriods,
		Categories: []string{"dcl", "system_table", "destroy", "routine", "user_admin"}}
	path := ""
	for _, t := range logTables {
		if t.Key == v.Table {
			path = t.API
		}
	}
	if path == "" {
		v.Table, path = "logs", "search"
	}
	if v.Period == "" && v.Since == "" {
		v.Period = "-7d" // every log the search may reach, newest first; the left panel narrows it
	}
	pageQ := cloneValues(q)
	v.DigestURL = func(d string) string {
		p := cloneValues(pageQ)
		p.Del("before")
		p.Del("q")
		p.Set("digest", "0x"+d)
		return "/logs/search?" + p.Encode()
	}
	if v.Off {
		s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
		return
	}
	a := url.Values{}
	set := func(k, val string) {
		if val != "" {
			a.Set(k, val)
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
	set("source", v.Source)
	set("q", v.Q)
	set("digest", v.Digest)
	set("before", q.Get("before"))
	switch v.Table {
	case "logs":
		set("level", v.Level)
	case "slow":
		set("user", v.User)
		set("db", v.DB)
	case "queries":
		set("kind", v.Kind)
		set("user", v.User)
		set("op", v.Op)
		set("client", v.Client)
		set("db", v.DB)
	case "changes":
		set("kind", v.Kind)
		set("category", v.Category)
		set("object", v.Object)
	}
	if err := s.apiGet(r, "/v1/logs/"+path+"?"+a.Encode(), &v.Res); err != nil {
		v.Error = err.Error()
	}
	// the next page: rows older than the last one shown
	if v.Res.More {
		var last time.Time
		switch {
		case len(v.Res.Logs) > 0:
			last = v.Res.Logs[len(v.Res.Logs)-1].TS
		case len(v.Res.Slow) > 0:
			last = v.Res.Slow[len(v.Res.Slow)-1].TS
		case len(v.Res.Queries) > 0:
			last = v.Res.Queries[len(v.Res.Queries)-1].TS
		case len(v.Res.Changes) > 0:
			last = v.Res.Changes[len(v.Res.Changes)-1].TS
		}
		if !last.IsZero() {
			p := cloneValues(q)
			p.Set("before", last.UTC().Format(time.RFC3339Nano))
			v.NextURL = "/logs/search?" + p.Encode()
		}
	}
	s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
}

// ---------- ④ 저장소 ----------

type logsStorageView struct {
	logsBase
	Tables []logStorageRow
	Total  api.LogStorageTable
}

type logStorageRow struct {
	api.LogStorageTable
	Ratio    string
	DailyMax uint64
	Diag     bool
}

func (s *Server) handleLogsStoragePage(w http.ResponseWriter, r *http.Request) {
	v := logsStorageView{logsBase: s.logsBase(r, "storage")}
	if !v.Off {
		var list []api.LogStorageTable
		if err := s.apiGet(r, "/v1/logs/storage", &list); err != nil {
			v.Error = err.Error()
		}
		for _, t := range list {
			if v.Env != "" && string(t.Env) != v.Env {
				continue
			}
			x := logStorageRow{LogStorageTable: t, Diag: strings.HasPrefix(t.Table, "diag_")}
			if t.Bytes > 0 {
				x.Ratio = fmt.Sprintf("%.1f", float64(t.Uncompressed)/float64(t.Bytes))
			}
			for _, d := range t.Daily {
				x.DailyMax = max(x.DailyMax, d.Rows)
			}
			v.Total.Rows += t.Rows
			v.Total.Bytes += t.Bytes
			v.Total.Uncompressed += t.Uncompressed
			v.Tables = append(v.Tables, x)
		}
	}
	s.render(w, http.StatusOK, "layout", "logs", s.appPage(r, "/logs", v))
}

// barsSVG draws small bars (rows by hour or by day) without inline styles (CSP).
func barsSVG(vals []uint64, peak uint64, label string) template.HTML {
	if len(vals) == 0 {
		return ""
	}
	if peak == 0 {
		peak = 1
	}
	const H = 18.0
	w := 3.0
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="spark" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s">`, float64(len(vals))*(w+1), H, template.HTMLEscapeString(label))
	for i, n := range vals {
		h := H * float64(n) / float64(peak)
		if n > 0 && h < 1 {
			h = 1
		}
		fmt.Fprintf(&b, `<rect x="%.0f" y="%.1f" width="%.0f" height="%.1f"><title>%d</title></rect>`, float64(i)*(w+1), H-h, w, h, n)
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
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
	if err := s.apiGet(r, "/v1/logs/search?level=warning&since=-24h&host="+url.QueryEscape(host), &res); err != nil {
		c.Error = err.Error()
		return c
	}
	if len(res.Logs) > 20 {
		res.Logs = res.Logs[:20]
	}
	c.Rows = res.Logs
	return c
}

func dailyRows(d []api.LogDaily) []uint64 {
	out := make([]uint64, len(d))
	for i, x := range d {
		out[i] = x.Rows
	}
	return out
}

// logWhere is where a remote source reads, for display.
// logEvery is the remote source table's read interval: "30초 (기본)" when interval_sec is 0.
func logEvery(src api.LogSource) string {
	n, def := api.LogReadInterval(src.Kind, src.Location.IntervalSec)
	s := fmt.Sprintf("%d초", n)
	if n%60 == 0 {
		s = fmt.Sprintf("%d분", n/60)
	}
	if def {
		s += " (기본)"
	}
	return s
}

func logWhere(l api.LogLocation) string {
	switch {
	case l.Bucket != "":
		return "s3://" + l.Bucket + "/" + l.Prefix
	case len(l.Groups) > 0:
		return strings.Join(l.Groups, ", ")
	case l.GroupPrefix != "":
		if l.StreamPrefix != "" {
			return l.GroupPrefix + "* / " + l.StreamPrefix + "*"
		}
		return l.GroupPrefix + "*"
	case len(l.Engines) > 0:
		return "rds: " + strings.Join(l.Engines, ", ")
	}
	return l.Prefix
}

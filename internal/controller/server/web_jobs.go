package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// The job page (docs/webui.md 6.2): a filtered list, and the selected job with its steps and
// log. A running job's log is polled every 2 seconds for new events only (?after=n).

const jobsPerPage = 50

// Job state groups of the state facet.
var jobStateGroups = []struct{ Key, Label, Class string }{
	{"active", "실행 중", "t-run"},
	{"pending", "대기", ""},
	{"succeeded", "성공", ""},
	{"failed", "실패·롤백됨", "t-bad"},
	{"ended", "취소됨·만료", ""},
}

func jobStateGroup(s api.JobState) string {
	switch s {
	case api.JobPending:
		return "pending"
	case api.JobSucceeded:
		return "succeeded"
	case api.JobFailed, api.JobRolledBack:
		return "failed"
	case api.JobCanceled, api.JobExpired:
		return "ended"
	}
	return "active"
}

func stateClass(s api.JobState) string {
	switch jobStateGroup(s) {
	case "active":
		return "run"
	case "succeeded":
		return "ok"
	case "failed":
		return "bad"
	}
	return ""
}

type jobRow struct {
	Href string // the job's panel, the list kept
	api.Job
	StateClass string
	Requester  string
	Progress   int // -1 unknown
	Summary    string
	SumClass   string
	Selected   bool
}

type jobStep struct {
	Label, Class string
}

type jobDetailView struct {
	Job        api.Job
	StateClass string
	Steps      []jobStep
	Log        []string
	Events     int
	Progress   int
	Live       bool
	CanCancel  bool
	Context    string // restore source and point, schedule
	Params     string
	Result     string
	ScheduleID string
	// Major is the result of upgrade_check and major_upgrade (docs/major-upgrade.md 4.1).
	Major *api.MajorResult
	// Restore is a restore's result when it replayed tables to a point in time (docs/mysql-ops.md 4).
	Restore *api.RestoreResult
}

var findingKo = map[string]struct{ Text, Class string }{
	api.FindingBlock: {"막음", "bad"}, api.FindingWarn: {"경고", "warn"}, api.FindingOK: {"통과", "ok"},
}

type jobsView struct {
	Facets           []facet
	Rows             []jobRow
	Shown, Total     int
	Page, Pages      int
	PrevURL, NextURL string
	Period           string
	Detail           *jobDetailView
	Host, Run        string
	ListURL          string // the list with its filters and page: the panel's close link
	Errors           []string
}

func (s *Server) handleJobsPage(w http.ResponseWriter, r *http.Request) {
	s.renderJobs(w, r, r.URL.Query().Get("job"))
}

func (s *Server) handleJobPage(w http.ResponseWriter, r *http.Request) {
	s.renderJobs(w, r, r.PathValue("id"))
}

func (s *Server) renderJobs(w http.ResponseWriter, r *http.Request, selected string) {
	q := r.URL.Query()
	o := opFrom(r)
	var jobs []api.Job
	var errs []string
	path := "/v1/jobs?limit=500"
	if h := q.Get("host"); h != "" {
		path += "&host=" + url.QueryEscape(h)
	}
	if run := q.Get("run"); run != "" {
		path += "&run=" + url.QueryEscape(run)
	}
	if err := s.apiGet(r, path, &jobs); err != nil {
		errs = append(errs, err.Error())
	}
	v := jobsView{Total: len(jobs), Period: q.Get("period"), Host: q.Get("host"), Run: q.Get("run"), Errors: errs}
	now := s.now()
	var since time.Time
	switch v.Period {
	case "24h":
		since = now.Add(-24 * time.Hour)
	case "7d":
		since = now.Add(-7 * 24 * time.Hour)
	default:
		v.Period = ""
	}

	sel := map[string]map[string]bool{}
	for _, k := range []string{"state", "type", "env", "by"} {
		for _, val := range q[k] {
			if sel[k] == nil {
				sel[k] = map[string]bool{}
			}
			sel[k][val] = true
		}
	}
	values := func(j api.Job, key string) string {
		switch key {
		case "state":
			return jobStateGroup(j.State)
		case "type":
			return j.Type
		case "env":
			return string(j.Env)
		case "by":
			return requester(j)
		}
		return ""
	}
	match := func(j api.Job, skip string) bool {
		if !since.IsZero() && j.CreatedAt.Before(since) {
			return false
		}
		for k, m := range sel {
			if k != skip && len(m) > 0 && !m[values(j, k)] {
				return false
			}
		}
		return true
	}
	// facets
	addFacet := func(key, label string, vals []facetValue) {
		fc := facet{Key: key, Label: label}
		for _, fv := range vals {
			for _, j := range jobs {
				if match(j, key) && values(j, key) == fv.Value {
					fv.Count++
				}
			}
			fv.Checked = sel[key][fv.Value] || len(sel[key]) == 0
			fc.Values = append(fc.Values, fv)
		}
		v.Facets = append(v.Facets, fc)
	}
	var states []facetValue
	for _, g := range jobStateGroups {
		states = append(states, facetValue{Value: g.Key, Label: g.Label, Class: g.Class})
	}
	addFacet("state", "상태", states)
	addFacet("type", "종류", distinctJobs(jobs, func(j api.Job) string { return j.Type }))
	addFacet("env", "env", []facetValue{{Value: "prod", Label: "prod"}, {Value: "stg", Label: "stg"}, {Value: "dev", Label: "dev"}})
	addFacet("by", "요청자", distinctJobs(jobs, requester))

	var shown []api.Job
	for _, j := range jobs {
		if match(j, "") {
			shown = append(shown, j)
		}
	}
	v.Shown = len(shown)
	v.Pages = max(1, (len(shown)+jobsPerPage-1)/jobsPerPage)
	v.Page, _ = strconv.Atoi(q.Get("page"))
	v.Page = min(max(v.Page, 1), v.Pages)
	keep := cloneValues(q) // the row links and the close link keep the filters and page
	keep.Del("job")
	keep.Set("page", strconv.Itoa(v.Page))
	v.ListURL = "/jobs?" + keep.Encode()
	pageURL := func(p int) string {
		qq := cloneValues(q)
		qq.Set("page", strconv.Itoa(p))
		return "/jobs?" + qq.Encode()
	}
	if v.Page > 1 {
		v.PrevURL = pageURL(v.Page - 1)
	}
	if v.Page < v.Pages {
		v.NextURL = pageURL(v.Page + 1)
	}
	for _, j := range shown[(v.Page-1)*jobsPerPage : min(v.Page*jobsPerPage, len(shown))] {
		row := jobRow{Href: "/jobs/" + url.PathEscape(j.ID) + "?" + keep.Encode(), Job: j, StateClass: stateClass(j.State), Requester: requester(j), Progress: -1, Selected: j.ID == selected}
		switch {
		case jobStateGroup(j.State) == "active":
			var d api.JobDetail
			if err := s.apiGet(r, "/v1/jobs/"+url.PathEscape(j.ID), &d); err == nil {
				row.Progress = jobProgress(d.Events)
			}
			if row.Progress < 0 {
				row.Summary = string(j.State)
			}
		case j.State == api.JobFailed || j.State == api.JobRolledBack:
			row.Summary, row.SumClass = short(j.Message, 80), "t-bad"
		case j.StartedAt != nil && j.FinishedAt != nil:
			row.Summary = longDur(j.FinishedAt.Sub(*j.StartedAt))
		case j.State == api.JobPending && j.NotBefore != nil:
			row.Summary = whenKST(*j.NotBefore) + " 이후"
		}
		v.Rows = append(v.Rows, row)
	}

	if selected != "" {
		var d api.JobDetail
		if err := s.apiGet(r, "/v1/jobs/"+url.PathEscape(selected), &d); err != nil {
			v.Errors = append(v.Errors, "Job "+selected+": "+err.Error())
		} else {
			v.Detail = jobDetail(d, o.can(d.Job.Env, api.RoleOperator))
		}
	}
	s.render(w, http.StatusOK, "layout", "jobs", s.appPage(r, "/jobs", v))
}

func requester(j api.Job) string {
	if j.ScheduleID != "" {
		return "schedule"
	}
	return j.CreatedBy
}

func distinctJobs(jobs []api.Job, f func(api.Job) string) []facetValue {
	seen := map[string]bool{}
	var out []facetValue
	for _, j := range jobs {
		if k := f(j); !seen[k] {
			seen[k] = true
			out = append(out, facetValue{Value: k, Label: k})
		}
	}
	sort.Slice(out, func(i, k int) bool { return out[i].Value < out[k].Value })
	return out
}

func short(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

// jobDetail builds the steps of the state machine (DESIGN 5.2) and the log.
func jobDetail(d api.JobDetail, operator bool) *jobDetailView {
	j := d.Job
	v := &jobDetailView{Job: j, StateClass: stateClass(j.State), Events: len(d.Events), Progress: jobProgress(d.Events),
		Live: !j.State.Terminal(), CanCancel: operator && api.CanTransition(j.State, api.JobCanceled), ScheduleID: j.ScheduleID}
	reached := map[api.JobState]time.Time{api.JobPending: j.CreatedAt}
	for _, e := range d.Events {
		if e.State != "" {
			if _, ok := reached[e.State]; !ok {
				reached[e.State] = e.Time
			}
		}
		v.Log = append(v.Log, logLine(e))
	}
	order := []api.JobState{api.JobPending, api.JobAccepted, api.JobPrecheck, api.JobRunning, api.JobPostcheck}
	for i, st := range order {
		step := jobStep{Label: jobKo(st)}
		at, ok := reached[st]
		if ok {
			step.Class = "ok"
			// time spent in the step: until the next one reached
			for _, nx := range append(order[i+1:], api.JobSucceeded, api.JobFailed, api.JobCanceled, api.JobExpired) {
				if t2, ok := reached[nx]; ok {
					if d := t2.Sub(at); d >= time.Second && st != api.JobPending {
						step.Label += " " + longDur(d)
					}
					break
				}
			}
		}
		if st == j.State {
			step.Class = "run"
			if v.Progress >= 0 {
				step.Label += " " + strconv.Itoa(v.Progress) + "%"
			}
		}
		v.Steps = append(v.Steps, step)
	}
	if j.State.Terminal() {
		v.Steps = append(v.Steps, jobStep{Label: jobKo(j.State), Class: stateClass(j.State)})
	}
	v.Context = jobContext(j)
	v.Params = prettyJSON(j.Params)
	v.Result = prettyJSON(j.Result)
	if j.Type == policy.JobRestore && len(j.Result) > 0 {
		var r api.RestoreResult
		if json.Unmarshal(j.Result, &r) == nil && r.Backfill != nil {
			v.Restore = &r
		}
	}
	if (j.Type == policy.JobUpgradeCheck || j.Type == policy.JobMajorUpgrade) && len(j.Result) > 0 {
		var m api.MajorResult
		if json.Unmarshal(j.Result, &m) == nil && len(m.Findings) > 0 {
			v.Major = &m
		}
	}
	return v
}

func logLine(e api.JobEvent) string {
	var b strings.Builder
	b.WriteString(e.Time.In(kstZone).Format("15:04:05"))
	b.WriteString(" ")
	if e.State != "" {
		b.WriteString(jobKo(e.State))
		b.WriteString("  ")
	}
	b.WriteString(e.Message)
	if e.Progress > 0 {
		b.WriteString("  " + strconv.Itoa(int(e.Progress*100)) + "%")
	}
	return strings.TrimRight(b.String(), " ")
}

// jobContext is the one-line summary above the steps: restore source and point, versions.
func jobContext(j api.Job) string {
	var p map[string]any
	_ = json.Unmarshal(j.Params, &p)
	str := func(k string) string { s, _ := p[k].(string); return s }
	var parts []string
	switch j.Type {
	case policy.JobRestore, policy.JobRestoreTest:
		src := str("source_host")
		if src == "" {
			src = j.Hostname
		}
		parts = append(parts, "원본 "+src)
		if b := str("backup_id"); b != "" {
			parts = append(parts, "DB백업 "+b)
		}
		if u := str("until"); u != "" {
			if t, err := time.Parse(time.RFC3339, u); err == nil {
				parts = append(parts, "DB복구 시점 "+t.In(kstZone).Format("2006-01-02 15:04:05")+" KST")
			}
		}
		if m := str("mode"); m != "" {
			parts = append(parts, "방식 "+m)
		}
	case policy.JobInstall, policy.JobUpdate, policy.JobAgentUpdate:
		if ver := str("version"); ver != "" {
			parts = append(parts, "버전 "+ver)
		} else {
			parts = append(parts, "버전: 저장소 최신")
		}
	}
	if e := str("engine"); e != "" && j.Type != policy.JobRestore && j.Type != policy.JobRestoreTest {
		parts = append([]string{e}, parts...)
	}
	return strings.Join(parts, " · ")
}

func prettyJSON(b json.RawMessage) string {
	if len(b) == 0 || string(b) == "null" || string(b) == "{}" {
		return ""
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		return string(b)
	}
	return out.String()
}

package server

import (
	"encoding/json"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/change"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// The server pages (docs/server-edit.md 2): ① detail, ② edit, ③ review, ④ change progress.

// engineRepos are the repositories an engine can be installed from (DESIGN 6.4).
var engineRepos = map[string][]string{
	api.EngineMySQL:      {"mysql84", "mysql97", "mysql2610"},
	api.EngineMongoDB:    {"mongodb83", "mongodb90"},
	api.EnginePostgreSQL: {"postgresql19"},
}

// webAgent finds the host among the agents the operator can see.
func (s *Server) webAgent(w http.ResponseWriter, r *http.Request) (api.Agent, bool) {
	var as []api.Agent
	if err := s.apiGet(r, "/v1/agents", &as); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return api.Agent{}, false
	}
	host := r.PathValue("host")
	for _, a := range as {
		if a.Hostname == host {
			return a, true
		}
	}
	http.Error(w, "no server "+host+" that you can see", http.StatusNotFound)
	return api.Agent{}, false
}

type programRow struct {
	change.Program
	KindLabel   string
	Installed   string // short version
	Latest      string // short, when newer than the installed one
	State       chip
	VersionRepo string // the repository its versions come from
	// edit
	Options []actionOption
	Action  string
	Version string
	Repo    string
	Repos   []string // engine install
	// MajorRepo is the chosen repository of a major upgrade (one of Program.MajorRepos).
	MajorRepo string
}

type actionOption struct {
	Value, Label string
	Selected     bool
}

var kindLabels = map[string]string{change.KindEngine: "엔진", change.KindAgent: "agent", change.KindTool: "도구", change.KindExporter: "exporter", change.KindMonitor: "모니터링"}

func programRows(a api.Agent, q url.Values) []programRow {
	var out []programRow
	for _, p := range change.Programs(a) {
		row := programRow{Program: p, KindLabel: kindLabels[p.Kind], VersionRepo: p.Repo}
		if p.Installed != "" {
			row.Installed = shortEVR(p.Installed)
			if p.Latest != "" && pkgmgr.Vercmp(p.Installed, p.Latest) < 0 {
				row.Latest = shortEVR(p.Latest)
			}
		} else if p.Latest != "" {
			row.Latest = shortEVR(p.Latest)
		}
		switch {
		case p.Installed == "":
			row.State = chip{Text: "없음", Class: "off"}
		case p.Stopped:
			row.State = chip{Text: "중지됨", Class: "off", Title: "서버 수정으로 중지함"}
		case p.Kind == change.KindTool:
			row.State = chip{Text: "설치됨"}
		case p.Active:
			row.State = chip{Text: "실행 중", Class: "ok"}
		default:
			row.State = chip{Text: "멈춤", Class: "warn"}
		}
		if p.Kind == change.KindEngine {
			if p.Installed != "" {
				row.VersionRepo = engineRepo(p.Name, p.Installed)
			} else {
				row.Repos = engineRepos[p.Name]
				row.Repo = q.Get("r." + p.Name)
				if row.Repo == "" && len(row.Repos) > 0 {
					row.Repo = row.Repos[0]
				}
				row.VersionRepo = row.Repo
			}
		}
		row.Action, row.Version = q.Get("a."+p.Name), q.Get("v."+p.Name)
		if row.MajorRepo = q.Get("m." + p.Name); row.MajorRepo == "" && len(p.MajorRepos) > 0 {
			row.MajorRepo = p.MajorRepos[0]
		}
		row.Options = []actionOption{{Value: "", Label: "유지", Selected: row.Action == ""}}
		for _, act := range p.Actions {
			if act == api.ActionConfig { // options are set on the config apply page
				continue
			}
			row.Options = append(row.Options, actionOption{Value: act, Label: change.ActionKo(act), Selected: row.Action == act})
		}
		out = append(out, row)
	}
	return out
}

// itemsFrom reads the edit form: a.<program>=action, v.<program>=version, r.<program>=repo.
func itemsFrom(a api.Agent, q url.Values) []api.ChangeItem {
	var items []api.ChangeItem
	down := q.Get("down") == "1"
	for _, p := range change.Programs(a) {
		act := q.Get("a." + p.Name)
		if act == "" {
			continue
		}
		it := api.ChangeItem{Program: p.Name, Action: act, AllowDowngrade: down}
		if act == api.ActionMajor {
			it.Repo, it.Version, it.AllowDowngrade = q.Get("m."+p.Name), q.Get("v."+p.Name), false
		}
		if act == api.ActionInstall || act == api.ActionUpdate {
			it.Version = q.Get("v." + p.Name)
			if p.Kind == change.KindEngine && act == api.ActionInstall {
				it.Repo = q.Get("r." + p.Name)
			}
		}
		items = append(items, it)
	}
	return items
}

type serverPageView struct {
	Agent      api.Agent
	AgentRPM   string // the installed dba-agent rpm's version ("" without one, as on Windows)
	OS         string
	Window     string
	WindowSet  bool
	Programs   []programRow
	Active     *api.Change
	Changes    []changeRow
	CanOperate bool
	CanFCV     bool // mongodb_fcv: operator, admin in prod (policy.ForJob)
	Errors     []string
	Maint      maintView
	Logs       *serverLogsCard // 최근 오류 로그 (docs/log-collection.md 9)
	Creds      []credCard      // DB 계정 (docs/credential-rotate.md 6)
	// MSSQLInstall: a Windows server without SQL Server the operator may install on (docs/mssql-install.md 5)
	MSSQLInstall bool
	// edit
	Query    string
	Down     bool
	PkgRepos string   // JSON list of the repositories whose versions the edit page shows
	Versions string   // JSON: the version lists the agent reported, by repository
	BackedUp []string // the engines here whose DB backups need a tool: links to their compat rules
}

type changeRow struct {
	api.Change
	StateClass string
	Summary    string
}

func changeClass(state string) string {
	switch state {
	case api.ChangeSucceeded:
		return "ok"
	case api.ChangeRunning:
		return "run"
	case api.ChangeFailed, api.ChangeExpired, api.ChangeDenied:
		return "bad"
	}
	return ""
}

// changeKo names a change state.
func changeKo(state string) string {
	if k, ok := map[string]string{api.ChangePending: "대기", api.ChangeRunning: "진행 중", api.ChangeSucceeded: "성공",
		api.ChangeFailed: "실패", api.ChangeCanceled: "취소됨", api.ChangeExpired: "만료", api.ChangeDenied: "권한 없음"}[state]; ok {
		return k
	}
	return state
}

func changeSummary(c api.Change) string {
	var parts []string
	for _, st := range c.Steps {
		parts = append(parts, st.Program+" "+change.ActionKo(st.Action))
	}
	return strings.Join(parts, " · ")
}

func (s *Server) serverView(w http.ResponseWriter, r *http.Request) (serverPageView, bool) {
	a, ok := s.webAgent(w, r)
	if !ok {
		return serverPageView{}, false
	}
	o := opFrom(r)
	v := serverPageView{Agent: a, AgentRPM: agentRPMVersion(a), OS: shortOS(a), Window: s.maintWindow(a).Ko(), WindowSet: a.MaintWindow != "",
		Programs: programRows(a, r.URL.Query()), CanOperate: o.can(a.Env, api.RoleOperator)}
	v.MSSQLInstall = v.CanOperate && a.OS == "windows" && instanceOf(a, api.EngineMSSQL) == nil
	if need, err := policy.ForJob(policy.JobMongoFCV, a.Env, nil); err == nil {
		v.CanFCV = o.can(a.Env, need.MinRole)
	}
	var cs []api.Change
	if err := s.apiGet(r, "/v1/changes?limit=10&host="+url.QueryEscape(a.Hostname), &cs); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	for i := range cs {
		if !api.ChangeDone(cs[i].State) && v.Active == nil {
			v.Active = &cs[i]
		}
		v.Changes = append(v.Changes, changeRow{Change: cs[i], StateClass: changeClass(cs[i].State), Summary: changeSummary(cs[i])})
	}
	return v, true
}

func (s *Server) handleServerPage(w http.ResponseWriter, r *http.Request) {
	v, ok := s.serverView(w, r)
	if !ok {
		return
	}
	v.Maint = s.maintCard(r, v.Agent, v.CanOperate && v.Active == nil, &v.Errors)
	v.Logs = s.serverLogsCard(r, v.Agent.Hostname)
	v.Creds = s.credCards(r, v.Agent, &v.Errors)
	s.render(w, http.StatusOK, "layout", "server", s.appPage(r, "/servers", v))
}

// credCard is one engine's accounts on the server page.
type credCard struct {
	Engine  string
	Rows    []credRow
	Confirm bool // prod: the host name is typed again
	Due     bool // periodic rotation is on: the table has a due column
}

type credRow struct {
	Account, Changed, ChangedAt, By, Due string
	Version                              int
	Overdue                              bool
}

func (s *Server) credCards(r *http.Request, a api.Agent, errs *[]string) []credCard {
	var sts []api.CredentialStatus
	if err := s.apiGet(r, "/v1/credentials?host="+url.QueryEscape(a.Hostname), &sts); err != nil {
		*errs = append(*errs, err.Error())
		return nil
	}
	now := s.now()
	var out []credCard
	for _, st := range sts {
		if len(out) == 0 || out[len(out)-1].Engine != st.Engine {
			out = append(out, credCard{Engine: st.Engine, Confirm: a.Env == api.EnvProd})
		}
		row := credRow{Account: st.Account, Version: st.Version, Changed: humanSince(now.Sub(st.ChangedAt)),
			ChangedAt: st.ChangedAt.In(kstZone).Format("2006-01-02 15:04"), By: st.ChangedBy}
		c := &out[len(out)-1]
		if st.DueAt != nil {
			row.Due = st.DueAt.In(kstZone).Format("2006-01-02")
			row.Overdue = !now.Before(*st.DueAt)
			c.Due = true
		}
		c.Rows = append(c.Rows, row)
	}
	return out
}

func (s *Server) handleServerEditPage(w http.ResponseWriter, r *http.Request) {
	v, ok := s.serverView(w, r)
	if !ok {
		return
	}
	if !v.CanOperate {
		http.Error(w, "operator role required in "+string(v.Agent.Env), http.StatusForbidden)
		return
	}
	v.Down = r.URL.Query().Get("down") == "1"
	seen := map[string]bool{}
	var repos []string
	for _, p := range v.Programs {
		extra := p.Repos
		if p.Kind == change.KindEngine {
			extra = append(extra, p.MajorRepos...)
			if catalog.BackedUp[p.Name] && p.Installed != "" && !contains(v.BackedUp, p.Name) {
				v.BackedUp = append(v.BackedUp, p.Name)
			}
		}
		for _, rp := range append([]string{p.VersionRepo}, extra...) {
			if rp != "" && !seen[rp] && catalog.Package(rp) != "" {
				seen[rp] = true
				repos = append(repos, rp)
			}
		}
	}
	sort.Strings(repos)
	b, _ := json.Marshal(repos)
	v.PkgRepos = string(b)
	var lists []api.VersionList
	if err := s.apiGet(r, "/v1/agents/"+url.PathEscape(v.Agent.Hostname)+"/versions", &lists); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	v.Versions = versionListsJSON(lists)
	s.render(w, http.StatusOK, "layout", "serveredit", s.appPage(r, "/servers", v))
}

type whenOption struct {
	Value, Label, Detail string
	Selected, Disabled   bool
	Blocks               []string
}

type reviewView struct {
	Agent       api.Agent
	Window      string
	Plan        api.ChangePlan
	Steps       []reviewStep
	Blocks      []string
	When        []whenOption
	Items       string // JSON
	Query       string // back to the edit page
	CanApply    bool
	NeedConfirm bool
	MinRole     api.Role
	Command     string
	Commands    map[string]string
}

type reviewStep struct {
	api.PlanStep
	FromShort, ToLabel string
}

func (s *Server) handleServerReviewPage(w http.ResponseWriter, r *http.Request) {
	a, ok := s.webAgent(w, r)
	if !ok {
		return
	}
	o := opFrom(r)
	q := r.URL.Query()
	items := itemsFrom(a, q)
	now := s.now()
	ctx := r.Context()
	plans := map[string]api.ChangePlan{}
	for _, when := range []string{api.ChangeMaintenance, api.ChangeNow} {
		// with the file backup first: the review's checkbox is on by default
		p, err := s.planChange(ctx, a, api.ChangeRequest{Hostname: a.Hostname, Items: items, When: when, ConfBackup: true}, now)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		plans[when] = p
	}
	p := plans[api.ChangeMaintenance]
	v := reviewView{Agent: a, Window: s.maintWindow(a).Ko(), Plan: p, NeedConfirm: p.NeedConfirm, MinRole: p.MinRole,
		Commands: map[string]string{}}
	// the blocks both start times share are the change's; the rest belong to one start time
	common := map[string]bool{}
	for _, b := range plans[api.ChangeNow].Blocks {
		common[b] = true
	}
	for _, b := range p.Blocks {
		if common[b] {
			v.Blocks = append(v.Blocks, b)
		}
	}
	only := func(pl api.ChangePlan) []string {
		var out []string
		for _, b := range pl.Blocks {
			if !contains(v.Blocks, b) {
				out = append(out, b)
			}
		}
		return out
	}
	m := plans[api.ChangeMaintenance]
	label := "다음 유지관리 시간"
	if m.InWindow {
		label = "지금 유지관리 시간"
	}
	v.When = []whenOption{
		{Value: api.ChangeNow, Label: "즉시 적용", Detail: "지금 시작, " + kstShort(plans[api.ChangeNow].NotAfter) + "까지 시작하지 못한 단계는 취소",
			Blocks: only(plans[api.ChangeNow])},
		{Value: api.ChangeMaintenance, Label: label, Detail: kstRange(m.NotBefore, m.NotAfter, now) + ". " + kstShort(m.NotAfter) + "까지 시작하지 못한 단계는 취소",
			Blocks: only(m), Selected: true},
	}
	for i := range v.When {
		v.When[i].Disabled = len(v.When[i].Blocks) > 0
	}
	if v.When[1].Disabled && !v.When[0].Disabled {
		v.When[0].Selected, v.When[1].Selected = true, false
	}
	// the pending maintenance buttons choose the start time (docs/server-maintenance.md 4)
	if want := q.Get("when"); want != "" {
		for i := range v.When {
			if v.When[i].Value == want && !v.When[i].Disabled {
				v.When[0].Selected, v.When[1].Selected = false, false
				v.When[i].Selected = true
			}
		}
	}
	for _, st := range p.Steps {
		rs := reviewStep{PlanStep: st, FromShort: shortEVR(st.From)}
		switch st.Action {
		case api.ActionInstall, api.ActionUpdate:
			rs.ToLabel = st.To
			if rs.ToLabel == "" {
				rs.ToLabel = "저장소 최신"
			}
		case api.ActionMajor:
			rs.ToLabel = st.To
			if !strings.Contains(st.To, " ") {
				rs.ToLabel += " 최신"
			}
		}
		v.Steps = append(v.Steps, rs)
	}
	b, _ := json.Marshal(items)
	v.Items = string(b)
	v.Query = q.Encode()
	v.CanApply = len(v.Blocks) == 0 && len(p.Steps) > 0 && o.can(a.Env, p.MinRole)
	for _, when := range []string{api.ChangeNow, api.ChangeMaintenance} {
		v.Commands[when] = plans[when].Command
	}
	v.Command = p.Command
	s.render(w, http.StatusOK, "layout", "serverreview", s.appPage(r, "/servers", v))
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// kstShort is "12월 11일(목) 06:00".
func kstShort(t time.Time) string {
	k := t.In(kstZone)
	return k.Format("1월 2일") + "(" + []string{"일", "월", "화", "수", "목", "금", "토"}[k.Weekday()] + ") " + k.Format("15:04")
}

// kstRange is "12월 11일(목) 03:00 ~ 06:00 (13시간 뒤)".
func kstRange(a, b, now time.Time) string {
	out := kstShort(a) + " ~ " + b.In(kstZone).Format("15:04")
	if d := a.Sub(now); d > time.Minute {
		out += " (" + longDur(d) + " 뒤)"
	} else {
		out += " (지금)"
	}
	return out
}

type changeView struct {
	Change     api.Change
	StateClass string
	Steps      []changeStepRow
	Live       bool
	CanCancel  bool
	Start      string
}

type changeStepRow struct {
	api.PlanStep
	Job        *api.Job
	StateClass string
	Progress   int
	FromShort  string
}

func (s *Server) handleChangePage(w http.ResponseWriter, r *http.Request) {
	var c api.Change
	if err := s.apiGet(r, "/v1/changes/"+url.PathEscape(r.PathValue("id")), &c); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	o := opFrom(r)
	v := changeView{Change: c, StateClass: changeClass(c.State), Live: !api.ChangeDone(c.State),
		CanCancel: !api.ChangeDone(c.State) && o.can(c.Env, api.RoleOperator)}
	pending := true
	for i, st := range c.Steps {
		row := changeStepRow{PlanStep: st, Progress: -1, FromShort: shortEVR(st.From)}
		if i < len(c.Jobs) {
			j := c.Jobs[i]
			row.Job, row.StateClass = &j, stateClass(j.State)
			if j.State != api.JobPending {
				pending = false
			}
			if !j.State.Terminal() && j.State != api.JobPending {
				var det api.JobDetail
				if err := s.apiGet(r, "/v1/jobs/"+url.PathEscape(j.ID), &det); err == nil {
					row.Progress = jobProgress(det.Events)
				}
			}
		}
		v.Steps = append(v.Steps, row)
	}
	if pending && v.Live {
		v.Start = kstRange(c.NotBefore, c.NotAfter, s.now())
	}
	s.render(w, http.StatusOK, "layout", "change", s.appPage(r, "/packages", v))
}

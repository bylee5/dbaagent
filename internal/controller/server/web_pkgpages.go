package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/change"
)

// The package pages (docs/package-view.md 5): every package we manage across the servers.

// packageNames are the packages of the package pages, in the server list's column order.
func packageNames() []string {
	var out []string
	for _, c := range packageColumns() {
		out = append(out, c.Key)
	}
	return out
}

func packageKind(name string) string {
	switch {
	case contains(pageEngines, name):
		return kindLabels[change.KindEngine]
	case name == catalog.AgentPackage:
		return kindLabels[change.KindAgent]
	}
	if x, ok := catalog.ExporterByName(name); ok {
		if x.Monitor {
			return kindLabels[change.KindMonitor]
		}
		return kindLabels[change.KindExporter]
	}
	return kindLabels[change.KindTool]
}

// fleetCells are the cells of name on every host, in the server list's order.
type hostCell struct {
	Agent api.Agent
	Cell  pkgCell
}

// sortedAgents are the agents the operator can see, in the server list's order.
func (s *Server) sortedAgents(r *http.Request) ([]api.Agent, []string) {
	var as []api.Agent
	var errs []string
	if err := s.apiGet(r, "/v1/agents", &as); err != nil {
		errs = append(errs, err.Error())
	}
	sort.Slice(as, func(i, k int) bool {
		if envRank(as[i].Env) != envRank(as[k].Env) {
			return envRank(as[i].Env) < envRank(as[k].Env)
		}
		return as[i].Hostname < as[k].Hostname
	})
	return as, errs
}

func fleetCells(r *http.Request, as []api.Agent, name string) []hostCell {
	o := opFrom(r)
	fleet := latestAgentVersion(as)
	var out []hostCell
	for _, a := range as {
		cells := programCells(a, o.can(a.Env, api.RoleOperator))
		c, ok := cells[name]
		if !ok {
			c = naCell(name, name)
		}
		if name == catalog.AgentPackage {
			c = agentCellUpdate(c, a.AgentVersion, agentNewest(a, fleet))
		}
		out = append(out, hostCell{Agent: a, Cell: c})
	}
	return out
}

type pkgSummary struct {
	Name, Kind                                             string
	Label                                                  string // pkgLabel: xtrabackup84 · xtrabackup97
	Installed, Current, Update, Stopped, Down, Missing, NA int
	Newest                                                 string          // the newest build seen in the hosts' repositories
	Hosts                                                  []installedHost // installed, in the server list order
}

// installedHost is one server in the package list's 설치 column, shown as a chip like
// the server list's update chips: "db-dev-01 0.1.0 → 0.1.1".
type installedHost struct {
	Host, Text, Class, Title string
}

func installedChip(host string, c pkgCell) installedHost {
	text := host + " " + c.Installed
	switch c.State {
	case cellUpdate:
		text += " → " + c.Next
	case cellStopped:
		text += " 중지됨"
	case cellDown:
		text += " 멈춤"
	}
	return installedHost{Host: host, Text: text, Class: c.Class, Title: c.Title}
}

type packagesView struct {
	Packages []pkgSummary
	MSSQL    []mssqlPatchRow // SQL Server builds and patches (docs/mssql-patch.md 5.3)
	Errors   []string
}

type mssqlPatchRow struct {
	Host, Env, Build, Branch, Level string
	Suggest                         *api.MSSQLPatch
	Security, BranchChange          bool
	Count                           int // patches that fit
	Reboot                          bool
	Reasons                         string
}

// mssqlPatchRows: one row per SQL Server instance the operator sees.
func mssqlPatchRows(as []api.Agent) []mssqlPatchRow {
	var out []mssqlPatchRow
	for _, a := range as {
		if a.Inventory == nil {
			continue
		}
		for _, in := range a.Inventory.Instances {
			if in.Engine != api.EngineMSSQL {
				continue
			}
			r := mssqlPatchRow{Host: a.Hostname, Env: string(a.Env), Build: in.Build, Branch: in.Branch, Level: in.UpdateLevel,
				Count: len(in.Patches), Reboot: a.Inventory.RebootPending, Reasons: strings.Join(a.Inventory.RebootReasons, ", ")}
			if p := api.BestMSSQLPatch(in.Patches, in.Build); p != nil {
				r.Suggest, r.Security, r.BranchChange = p, p.Security(), p.ChangesBranch(in.Build)
			}
			out = append(out, r)
		}
	}
	return out
}

func (s *Server) handlePackagesPage(w http.ResponseWriter, r *http.Request) {
	as, errs := s.sortedAgents(r)
	v := packagesView{Errors: errs}
	for _, name := range packageNames() {
		hs := fleetCells(r, as, name)
		sm := pkgSummary{Name: name, Kind: packageKind(name)}
		for _, h := range hs {
			c := h.Cell
			if c.is(cellInstalled) {
				sm.Installed++
				sm.Hosts = append(sm.Hosts, installedChip(h.Agent.Hostname, c))
			}
			switch c.State {
			case cellInstalled:
				sm.Current++
			case cellUpdate:
				sm.Update++
			case cellStopped:
				sm.Stopped++
			case cellDown:
				sm.Down++
			case cellMissing:
				sm.Missing++
			case cellNA:
				sm.NA++
			}
			for _, ver := range []string{c.Installed, c.Next} {
				if ver != "" && (sm.Newest == "" || pkgmgr.Vercmp(ver, sm.Newest) > 0) {
					sm.Newest = ver
				}
			}
		}
		var evrs []string
		for _, h := range hs {
			if h.Cell.is(cellInstalled) {
				evrs = append(evrs, h.Cell.Installed)
			}
		}
		sm.Label = pkgLabel(name, evrs)
		v.Packages = append(v.Packages, sm)
	}
	v.MSSQL = mssqlPatchRows(as)
	s.render(w, http.StatusOK, "layout", "packages", s.appPage(r, "/packages", v))
}

type verCount struct {
	Version string
	Count   int
	Pct     int
}

type packageRow struct {
	hostCell
	Window string
	Active *api.Change
	// selection (docs/package-view.md 5.2)
	Pick    bool   // the operator may change this host
	Actions string // the actions the package has here, space separated
	Repo    string // the repository its versions come from
}

type packageView struct {
	pkgSummary
	Rows     []packageRow
	Versions []verCount
	Env, St  string
	States   []struct{ Value, Label string }
	Errors   []string
	Picks    []actionOption // the actions that can be rolled out to some host
	// recommended versions (docs/server-maintenance.md 6)
	Recs    []recRow
	CanRec  bool
	VerJSON string // the version lists by repository
	// the backup tool compatibility rules of an engine whose DB backups need a tool (DESIGN D15, 6.3):
	// read only here, changed with dbactl compat
	BackedUp bool
	Compat   []compatRow
}

type compatRow struct {
	api.CompatRule
	Series string // "8.4", or "전체" for CompatAny
	Min    string // the oldest usable tool version, or "서버와 같은 버전 이상"
}

// compatRows are the rules of one server package, for the package page.
func compatRows(rules []api.CompatRule, pkg string) []compatRow {
	var out []compatRow
	for _, c := range rules {
		if c.ServerPackage != pkg {
			continue
		}
		r := compatRow{CompatRule: c, Series: c.Series, Min: c.MinToolVersion}
		if c.Series == api.CompatAny {
			r.Series = "전체"
		}
		if r.Min == "" {
			r.Min = "서버와 같은 버전 이상"
		}
		out = append(out, r)
	}
	return out
}

type recRow struct {
	Repo    string
	Version string // short, "" when none
	Full    string
	By      string
	Halted  string
	Options []versionChoice
}

func (s *Server) handlePackagePage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !contains(packageNames(), name) {
		http.Error(w, "unknown package "+name, http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	v := packageView{pkgSummary: pkgSummary{Name: name, Kind: packageKind(name)}, Env: q.Get("env"), St: q.Get("st"), States: cellStateLabels}
	as, errs := s.sortedAgents(r)
	hs := fleetCells(r, as, name)
	v.Errors = errs
	var cs []api.Change
	if err := s.apiGet(r, "/v1/changes?active=1&limit=500", &cs); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	active := map[string]*api.Change{}
	for i := range cs {
		active[cs[i].Hostname] = &cs[i]
	}
	vers := map[string]int{}
	can := map[string]bool{}
	for _, h := range hs {
		c := h.Cell
		switch {
		case c.is(cellInstalled):
			v.Installed++
			vers[c.Installed]++
		case c.State == cellMissing:
			v.Missing++
		default:
			v.NA++
		}
		for _, ver := range []string{c.Installed, c.Next} {
			if ver != "" && (v.Newest == "" || pkgmgr.Vercmp(ver, v.Newest) > 0) {
				v.Newest = ver
			}
		}
		if (v.Env != "" && string(h.Agent.Env) != v.Env) || (v.St != "" && !c.is(v.St)) {
			continue
		}
		if v.St == "" && c.State == cellNA {
			continue // not applicable hosts only when asked for
		}
		row := packageRow{hostCell: h, Window: s.maintWindow(h.Agent).Ko(), Active: active[h.Agent.Hostname]}
		if c.State != cellNA && opFrom(r).can(h.Agent.Env, api.RoleOperator) {
			for _, p := range change.Programs(h.Agent) {
				if p.Name != name {
					continue
				}
				var acts []string
				for _, a := range p.Actions {
					if rolloutForbidden(name, a) == "" && a != api.ActionConfig { // config rollouts: dbactl
						acts = append(acts, a)
						can[a] = true
					}
				}
				row.Pick, row.Actions, row.Repo = len(acts) > 0, strings.Join(acts, " "), p.Repo
				if p.Kind == change.KindEngine && p.Installed != "" {
					row.Repo = engineRepo(name, p.Installed)
				}
			}
		}
		v.Rows = append(v.Rows, row)
	}
	for _, a := range []string{api.ActionInstall, api.ActionUpdate, api.ActionStop, api.ActionStart, api.ActionRemove} {
		if can[a] {
			v.Picks = append(v.Picks, actionOption{Value: a, Label: change.ActionKo(a)})
		}
	}
	total := v.Installed + v.Missing
	evrs := make([]string, 0, len(vers))
	for ver := range vers {
		evrs = append(evrs, ver)
	}
	v.Label = pkgLabel(name, evrs)
	for ver, n := range vers {
		v.Versions = append(v.Versions, verCount{Version: ver, Count: n})
	}
	sort.Slice(v.Versions, func(i, k int) bool { return pkgmgr.Vercmp(v.Versions[i].Version, v.Versions[k].Version) > 0 })
	var rs []api.Recommendation
	if err := s.apiGet(r, "/v1/recommendations", &rs); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	recs := map[recKey]api.Recommendation{}
	for _, rc := range rs {
		recs[recKey{rc.Program, rc.Repo}] = rc
	}
	lists := fleetVersionLists(name, as, recs)
	v.VerJSON = versionListsJSON(lists)
	v.CanRec = opFrom(r).adminEverywhere()
	for _, l := range lists {
		rc := recs[recKey{name, l.Repo}]
		row := recRow{Repo: l.Repo, Version: shortEVR(rc.Version), Full: rc.Version}
		if rc.Version != "" {
			row.By = rc.SetBy + " · " + kstShort(rc.SetAt)
		}
		if rc.HaltedAt != nil {
			row.Halted = kstShort(*rc.HaltedAt) + " 자동 업그레이드 멈춤: " + rc.HaltReason
		}
		for _, o := range l.Versions {
			row.Options = append(row.Options, versionChoice{Value: o.EVR, Label: versionLabel(o), Selected: o.EVR == rc.Version})
		}
		v.Recs = append(v.Recs, row)
	}
	if v.BackedUp = catalog.BackedUp[name]; v.BackedUp {
		var rules []api.CompatRule
		if err := s.apiGet(r, "/v1/compat", &rules); err != nil {
			v.Errors = append(v.Errors, err.Error())
		}
		v.Compat = compatRows(rules, name)
	}
	if v.Missing > 0 {
		v.Versions = append(v.Versions, verCount{Version: "미설치", Count: v.Missing})
	}
	for i := range v.Versions {
		if total > 0 {
			v.Versions[i].Pct = v.Versions[i].Count * 100 / total
		}
	}
	s.render(w, http.StatusOK, "layout", "package", s.appPage(r, "/packages", v))
}

// packageURL is the package page filtered by a state.
func packageURL(name, st string) string {
	q := url.Values{}
	if st != "" {
		q.Set("st", st)
	}
	if len(q) == 0 {
		return "/packages/" + name
	}
	return "/packages/" + name + "?" + q.Encode()
}

// rolloutForm reads the package page selection: h=host (repeated), a=action, v=version,
// down=1, and the review page's own fields.
func rolloutForm(name string, q url.Values) api.RolloutRequest {
	req := api.RolloutRequest{Program: name, Action: q.Get("a"), Version: q.Get("v"), Hosts: q["h"],
		AllowDowngrade: q.Get("down") == "1", When: api.ChangeMaintenance}
	if req.Action != api.ActionInstall && req.Action != api.ActionUpdate {
		req.Version, req.AllowDowngrade = "", false
	}
	if req.Action == api.ActionConfig {
		// from the config apply page (docs/config-apply.md 10.1): s=name=value (repeated), restart=1
		for _, kv := range q["s"] {
			if k, v, ok := strings.Cut(kv, "="); ok && strings.TrimSpace(k) != "" {
				if req.Settings == nil {
					req.Settings = map[string]string{}
				}
				req.Settings[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		req.Restart = q.Get("restart") == "1"
	}
	return req
}

type rolloutTargetRow struct {
	api.RolloutTarget
	Order          int
	Start          string
	FromShort, To  string
	ExcludedReason string
}

type rolloutWhen struct {
	whenOption
	Targets  []rolloutTargetRow
	Included int
	Command  string
}

type rolloutReviewView struct {
	Name, Kind, Action, Version string
	Back                        string // the page the selection came from
	Settings                    []string
	Restart                     bool
	Request                     string // JSON of the request without when
	When                        []rolloutWhen
	ConfirmWith                 string
	Blocks                      []string
	CanApply                    bool
	MaxParallel                 int
}

func (s *Server) handlePackageReviewPage(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !contains(packageNames(), name) {
		http.Error(w, "unknown package "+name, http.StatusNotFound)
		return
	}
	q := r.URL.Query()
	req := rolloutForm(name, q)
	if req.Action == "" || len(req.Hosts) == 0 {
		http.Redirect(w, r, "/packages/"+url.PathEscape(name), http.StatusSeeOther)
		return
	}
	o := opFrom(r)
	now := s.now()
	v := rolloutReviewView{Name: name, Kind: packageKind(name), Action: req.Action, Version: req.Version, MaxParallel: 1}
	confirm := map[string]bool{}
	common := map[string]int{}
	for _, when := range []string{api.ChangeMaintenance, api.ChangeNow} {
		rq := req
		rq.When = when
		p, _, err := s.planRollout(r.Context(), o, rq, now)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rw := rolloutWhen{Included: p.Included, Command: p.Command}
		rw.Value = when
		if when == api.ChangeNow {
			rw.Label, rw.Detail = "즉시", "지금부터 한 대씩(동시 대수만큼) 시작합니다. "+kstShort(now.Add(change.ImmediateWindow))+"까지 시작하지 못한 서버는 취소"
		} else {
			rw.Label, rw.Detail, rw.Selected = "각 서버의 다음 유지관리 시간", "서버마다 자기 유지관리 시간에 시작합니다", true
		}
		n := 0
		for _, t := range p.Targets {
			row := rolloutTargetRow{RolloutTarget: t, ExcludedReason: t.Excluded}
			if t.Excluded == "" {
				n++
				row.Order = n
				if when == api.ChangeNow {
					row.Start = "즉시"
				} else {
					row.Start = kstRange(t.NotBefore, t.NotAfter, now)
				}
				for _, st := range t.Steps {
					if st.Program == name {
						row.FromShort, row.To = shortEVR(st.From), st.To
						if row.To == "" && (st.Action == api.ActionInstall || st.Action == api.ActionUpdate) {
							row.To = "저장소 최신"
						}
					}
				}
			}
			rw.Targets = append(rw.Targets, row)
		}
		for _, b := range p.Blocks {
			common[b]++
		}
		if p.ConfirmWith != "" {
			for _, e := range strings.Split(p.ConfirmWith, ",") {
				confirm[e] = true
			}
		}
		v.When = append(v.When, rw)
	}
	for b, n := range common {
		if n == len(v.When) {
			v.Blocks = append(v.Blocks, b)
		}
	}
	sort.Strings(v.Blocks)
	for i := range v.When {
		v.When[i].Disabled = v.When[i].Included == 0
	}
	if v.When[0].Disabled && !v.When[1].Disabled {
		v.When[0].Selected, v.When[1].Selected = false, true
	}
	var envs []string
	for _, e := range []string{"dev", "stg", "prod"} {
		if confirm[e] {
			envs = append(envs, e)
		}
	}
	v.ConfirmWith = strings.Join(envs, ",")
	v.CanApply = len(v.Blocks) == 0
	req.When = ""
	b, _ := json.Marshal(req)
	v.Request = string(b)
	back := url.Values{}
	for k, vs := range q {
		if k == "h" || k == "a" || k == "v" || k == "down" {
			back[k] = vs
		}
	}
	v.Back = "/packages/" + url.PathEscape(name) + "?" + back.Encode()
	if req.Action == api.ActionConfig {
		for k, val := range req.Settings {
			v.Settings = append(v.Settings, k+" = "+val)
		}
		sort.Strings(v.Settings)
		v.Restart = req.Restart
		v.Back = "/config/apply?" + url.Values{"host": {req.Hosts[0]}, "engine": {name}}.Encode()
	}
	s.render(w, http.StatusOK, "layout", "packagereview", s.appPage(r, "/packages", v))
}

type rolloutChangeRow struct {
	api.Change
	StateClass string
	Job        *api.Job // the step of the program
	Progress   int
	Start      string
}

type rolloutView struct {
	Rollout    api.Rollout
	StateClass string
	Done       int
	Rows       []rolloutChangeRow
	Excluded   []struct{ Host, Why string }
	Live       bool
	CanCancel  bool
	Counts     string
	Note       string
}

func rolloutClass(state string) string {
	switch state {
	case api.RolloutSucceeded:
		return "ok"
	case api.RolloutRunning:
		return "run"
	case api.RolloutFailed:
		return "bad"
	}
	return ""
}

// rolloutCountsKo counts a rollout's changes by state: "성공 2 · 실패 1".
func rolloutCountsKo(cs []api.Change) string {
	n := map[string]int{}
	for _, c := range cs {
		n[c.State]++
	}
	var parts []string
	for _, st := range []string{api.ChangeSucceeded, api.ChangeFailed, api.ChangeExpired, api.ChangeDenied,
		api.ChangeCanceled, api.ChangeRunning, api.ChangePending} {
		if n[st] > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", changeKo(st), n[st]))
		}
	}
	return strings.Join(parts, " · ")
}

// rolloutNote is the rollout's message when a person wrote it (a cancel), not the summary.
func rolloutNote(ro api.Rollout) string {
	if ro.State == api.RolloutCanceled {
		if i := strings.Index(ro.Message, ":"); i > 0 {
			return ro.Message[:i]
		}
		return ro.Message
	}
	return ""
}

func rolloutKo(state string) string {
	if k, ok := map[string]string{api.RolloutRunning: "진행 중", api.RolloutSucceeded: "성공", api.RolloutFailed: "실패",
		api.RolloutCanceled: "취소됨"}[state]; ok {
		return k
	}
	return state
}

func (s *Server) handleRolloutPage(w http.ResponseWriter, r *http.Request) {
	var ro api.Rollout
	if err := s.apiGet(r, "/v1/rollouts/"+url.PathEscape(r.PathValue("id")), &ro); err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	o := opFrom(r)
	now := s.now()
	v := rolloutView{Rollout: ro, StateClass: rolloutClass(ro.State), Live: !api.RolloutDone(ro.State),
		Counts: rolloutCountsKo(ro.Changes), Note: rolloutNote(ro)}
	v.CanCancel = v.Live
	for _, c := range ro.Changes {
		if api.ChangeDone(c.State) {
			v.Done++
		} else if !o.can(c.Env, api.RoleOperator) {
			v.CanCancel = false
		}
		row := rolloutChangeRow{Change: c, StateClass: changeClass(c.State), Progress: -1}
		for i, st := range c.Steps {
			if st.Program == ro.Program && i < len(c.Jobs) {
				j := c.Jobs[i]
				row.Job = &j
			}
		}
		if row.Job == nil && len(c.Jobs) > 0 {
			row.Job = &c.Jobs[len(c.Jobs)-1]
		}
		if j := row.Job; j != nil && !j.State.Terminal() && j.State != api.JobPending {
			var det api.JobDetail
			if err := s.apiGet(r, "/v1/jobs/"+url.PathEscape(j.ID), &det); err == nil {
				row.Progress = jobProgress(det.Events)
			}
		}
		if c.State == api.ChangePending {
			row.Start = kstRange(c.NotBefore, c.NotAfter, now)
		}
		v.Rows = append(v.Rows, row)
	}
	for h, why := range ro.Excluded {
		v.Excluded = append(v.Excluded, struct{ Host, Why string }{h, why})
	}
	sort.Slice(v.Excluded, func(i, k int) bool { return v.Excluded[i].Host < v.Excluded[k].Host })
	s.render(w, http.StatusOK, "layout", "rollout", s.appPage(r, "/packages", v))
}

type changesView struct {
	Rollouts []rolloutListRow
	Changes  []changeRow
	Errors   []string
}

type rolloutListRow struct {
	api.Rollout
	StateClass string
	Done       int
	Counts     string
}

// handleChangesPage lists rollouts and the changes made one server at a time.
func (s *Server) handleChangesPage(w http.ResponseWriter, r *http.Request) {
	var v changesView
	var rs []api.Rollout
	if err := s.apiGet(r, "/v1/rollouts?limit=30", &rs); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	for _, ro := range rs {
		row := rolloutListRow{Rollout: ro, StateClass: rolloutClass(ro.State), Counts: rolloutCountsKo(ro.Changes)}
		for _, c := range ro.Changes {
			if api.ChangeDone(c.State) {
				row.Done++
			}
		}
		v.Rollouts = append(v.Rollouts, row)
	}
	var cs []api.Change
	if err := s.apiGet(r, "/v1/changes?limit=100", &cs); err != nil {
		v.Errors = append(v.Errors, err.Error())
	}
	for _, c := range cs {
		if c.RolloutID != "" {
			continue // shown under its rollout
		}
		v.Changes = append(v.Changes, changeRow{Change: c, StateClass: changeClass(c.State), Summary: changeSummary(c)})
	}
	s.render(w, http.StatusOK, "layout", "changes", s.appPage(r, "/packages", v))
}

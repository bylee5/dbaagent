package change

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// Engines are the database servers a change can install, update, stop, start or remove.
var Engines = []string{api.EngineMySQL, api.EngineMongoDB, api.EnginePostgreSQL}

// Minimum time left before the window ends for a step to start (docs/server-edit.md 4.2).
const (
	EngineMinLeft = 30 * time.Minute
	OtherMinLeft  = 5 * time.Minute
	// MajorMinLeft is for an engine's major upgrade (docs/major-upgrade.md 6): a slow
	// shutdown and the first start of the new major take long.
	MajorMinLeft = 60 * time.Minute
)

// BackupMaxAge is how recent a successful full backup must be to remove an engine.
const BackupMaxAge = 24 * time.Hour

// Host is what planning needs to know about the server.
type Host struct {
	Agent api.Agent
	// LastBackup is the end of the newest successful backup per engine.
	LastBackup map[string]time.Time
	Now        time.Time
}

// Kind of a program.
const (
	KindEngine   = "engine"
	KindAgent    = "agent"
	KindTool     = "tool"
	KindExporter = "exporter"
	// KindMonitor is a monitoring agent (datadog-agent, amazon-cloudwatch-agent): planned and run like an exporter.
	KindMonitor = "monitor"
)

// Program is one row of the server edit table: a program the server has or could have.
type Program struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Engine    string `json:"engine,omitempty"` // the engine a tool or exporter belongs to
	Repo      string `json:"repo,omitempty"`
	Installed string `json:"installed,omitempty"` // EVR
	Latest    string `json:"latest,omitempty"`    // newest in the repository, when known
	Active    bool   `json:"active"`
	Stopped   bool   `json:"stopped,omitempty"` // stopped on purpose
	// Actions are what may be chosen for it now ("" is keep).
	Actions []string `json:"actions"`
	// Note says why an action is missing (e.g. the backup tool cannot be removed).
	Note string `json:"note,omitempty"`
	// MajorRepos are the repositories a major upgrade may go to (docs/major-upgrade.md 2).
	MajorRepos []string `json:"major_repos,omitempty"`
}

// evrVersion is the version of an EVR: 2:9.7.1-1.DBA → 9.7.1.
func evrVersion(evr string) string {
	if i := strings.IndexByte(evr, ':'); i >= 0 {
		evr = evr[i+1:]
	}
	if i := strings.IndexByte(evr, '-'); i >= 0 {
		evr = evr[:i]
	}
	return evr
}

// majorRepos are the repositories pkg installed at evr may move to: the next steps of
// catalog.MajorPaths for an engine, the next major of the family for the rest.
func majorRepos(pkg, evr string) []string {
	if !catalog.MajorPackage(pkg) || evr == "" {
		return nil
	}
	from := catalog.RepoForVersion(pkg, evrVersion(evr))
	if from == "" {
		return nil
	}
	if to, ok := catalog.MajorPaths[from]; ok {
		return to
	}
	// MySQL and MongoDB move only along MajorPaths; PostgreSQL goes to the next major with
	// pg_upgrade (docs/postgresql.md 15)
	if pkg == api.EngineMySQL || pkg == api.EngineMongoDB {
		return nil
	}
	if to := catalog.NextMajor(from); to != "" {
		return []string{to}
	}
	return nil
}

// withMajor adds the major action after update when a major upgrade applies.
func withMajor(p Program, pkg string) Program {
	if p.MajorRepos = majorRepos(pkg, p.Installed); len(p.MajorRepos) > 0 {
		var acts []string
		for _, a := range p.Actions {
			acts = append(acts, a)
			if a == api.ActionUpdate {
				acts = append(acts, api.ActionMajor)
			}
		}
		p.Actions = acts
	}
	return p
}

type state struct {
	pkgs      map[string]api.InstalledPackage
	exporters map[string]api.ExporterStatus
	instances map[string]api.Instance
	avail     map[string]api.AvailablePackage
}

func stateOf(a api.Agent) state {
	st := state{pkgs: map[string]api.InstalledPackage{}, exporters: map[string]api.ExporterStatus{},
		instances: map[string]api.Instance{}, avail: map[string]api.AvailablePackage{}}
	if a.Inventory == nil {
		return st
	}
	for _, p := range a.Inventory.Packages {
		st.pkgs[p.Name] = p
	}
	for _, e := range a.Inventory.Exporters {
		st.exporters[e.Name] = e
	}
	for _, in := range a.Inventory.Instances {
		st.instances[in.Engine] = in
	}
	for _, av := range a.Inventory.Available {
		st.avail[av.Name] = av
	}
	return st
}

// installed says whether the engine's server package is on the host; SQL Server is no
// package of ours, so its instance counts.
func (st state) installed(engine string) bool {
	if _, ok := st.pkgs[engine]; ok {
		return true
	}
	_, ok := st.instances[engine]
	return ok && engine == api.EngineMSSQL
}

// osOf is the agent's OS as its heartbeat reports it; linux for older agents.
func osOf(a api.Agent) string {
	if a.OS == "" {
		return "linux"
	}
	return a.OS
}

// Programs lists the server's programs for the edit table: every engine (a host may run MySQL
// and MongoDB side by side), dba-agent, and the tools and exporters of the installed engines.
func Programs(a api.Agent) []Program {
	st := stateOf(a)
	goos := osOf(a)
	var out []Program
	engines := Engines
	if goos == "windows" { // SQL Server is installed and updated on the server by hand (docs/windows-mssql.md 4.1)
		engines = nil
		if in, ok := st.instances[api.EngineMSSQL]; ok {
			out = append(out, Program{Name: api.EngineMSSQL, Kind: KindEngine, Installed: in.Version, Active: in.Active,
				Note: "sqlserver 패치·설치는 서버 상세의 sqlserver 패치·설치 카드에서 합니다"})
			if in.Managed && in.Active {
				out[len(out)-1].Actions = []string{api.ActionConfig}
			}
		}
	}
	for _, e := range engines {
		p := Program{Name: e, Kind: KindEngine}
		if pk, ok := st.pkgs[e]; ok {
			in := st.instances[e]
			p.Installed, p.Latest, p.Active, p.Stopped = pk.EVR, pk.Latest, in.Active, in.Stopped
			p.Actions = []string{api.ActionUpdate}
			if in.Active {
				p.Actions = append(p.Actions, api.ActionStop)
			} else {
				p.Actions = append(p.Actions, api.ActionStart)
			}
			p.Actions = append(p.Actions, api.ActionRemove)
			if in.Managed && in.Active {
				p.Actions = append(p.Actions, api.ActionConfig)
			}
			p = withMajor(p, e)
		} else {
			p.Actions = []string{api.ActionInstall}
		}
		out = append(out, p)
	}
	ag := Program{Name: catalog.AgentPackage, Kind: KindAgent, Repo: catalog.AgentRepo, Active: true,
		Actions: []string{api.ActionUpdate}, Note: "dba-agent는 업데이트·메이저 업그레이드만 할 수 있습니다"}
	if pk, ok := st.pkgs[catalog.AgentPackage]; ok {
		ag.Installed, ag.Latest = pk.EVR, pk.Latest
	} else {
		ag.Installed = a.AgentVersion
	}
	if goos != "windows" {
		// Windows agents update from a zip (windows/dba-agent1/), with no major update yet
		ag.Repo = catalog.RepoOfInstalled(catalog.AgentPackage, evrVersion(ag.Installed), catalog.AgentRepo)
		ag = withMajor(ag, catalog.AgentPackage)
	}
	out = append(out, ag)
	for _, t := range catalog.Tools {
		if !t.ForOS(goos) || (t.Engine != "" && !st.installed(t.Engine)) {
			continue
		}
		p := Program{Name: t.Package, Kind: KindTool, Engine: t.Engine, Repo: t.Repo}
		if t.EngineMajor { // from the engine's major: xtrabackup97 next to MySQL 9.7
			p.Repo = t.RepoFor(evrVersion(st.pkgs[t.Engine].EVR))
		}
		if pk, ok := st.pkgs[t.Package]; ok && t.EngineMajor {
			p.Installed, p.Latest = pk.EVR, pk.Latest
			p.Actions = []string{api.ActionUpdate, api.ActionRemove}
		} else if ok {
			p.Installed, p.Latest = pk.EVR, pk.Latest
			p.Actions = []string{api.ActionUpdate}
			if t.Backup {
				p.Note = "DB백업 도구는 엔진이 있는 동안 삭제할 수 없습니다"
			} else {
				p.Actions = append(p.Actions, api.ActionRemove)
			}
			p.Repo = catalog.RepoOfInstalled(t.Package, evrVersion(pk.EVR), t.Repo)
			p = withMajor(p, t.Package)
		} else {
			p.Latest = st.avail[t.Package].Latest
			p.Actions = []string{api.ActionInstall}
		}
		out = append(out, p)
	}
	for _, e := range catalog.Exporters {
		if !e.ForOS(goos) || (e.Engine != "" && !st.installed(e.Engine)) {
			continue
		}
		p := Program{Name: e.Name, Kind: KindExporter, Engine: e.Engine, Repo: e.Repo}
		if e.Monitor {
			p.Kind = KindMonitor
		}
		if ex, ok := st.exporters[e.Name]; ok {
			p.Installed, p.Active, p.Stopped = ex.EVR, ex.Active, ex.Stopped
			if p.Installed == "" { // older agents report the exporter without its build
				p.Installed = st.pkgs[e.Package].EVR
			}
			p.Latest = st.pkgs[e.Package].Latest
			p.Actions = []string{api.ActionUpdate}
			if ex.Active {
				p.Actions = append(p.Actions, api.ActionStop)
			} else {
				p.Actions = append(p.Actions, api.ActionStart)
			}
			p.Actions = append(p.Actions, api.ActionRemove)
			p.Repo = catalog.RepoOfInstalled(e.Package, evrVersion(p.Installed), e.Repo)
			p = withMajor(p, e.Package)
		} else {
			p.Latest = st.avail[e.Package].Latest
			p.Actions = []string{api.ActionInstall}
		}
		out = append(out, p)
	}
	return out
}

// ServiceKind reports whether programs of kind run as a service that can be stopped and
// started: engines, exporters and monitoring agents.
func ServiceKind(kind string) bool {
	return kind == KindEngine || kind == KindExporter || kind == KindMonitor
}

// order ranks steps (docs/server-edit.md 4.1).
func order(kind, action string) int {
	if kind == KindMonitor {
		kind = KindExporter
	}
	switch {
	case kind == KindEngine && action == api.ActionStart:
		return 1
	case kind == KindEngine && action == api.ActionInstall:
		return 2
	case kind == KindEngine && (action == api.ActionUpdate || action == api.ActionMajor || action == api.ActionConfig):
		return 3
	case kind == KindTool && (action == api.ActionInstall || action == api.ActionUpdate || action == api.ActionMajor):
		return 4
	case kind == KindExporter && (action == api.ActionInstall || action == api.ActionUpdate || action == api.ActionStart || action == api.ActionMajor):
		return 5
	case (kind == KindExporter || kind == KindTool) && (action == api.ActionStop || action == api.ActionRemove):
		return 6
	case kind == KindEngine && action == api.ActionStop:
		return 7
	case kind == KindEngine && action == api.ActionRemove:
		return 8
	case kind == KindAgent:
		return 9
	}
	return 10
}

type planned struct {
	api.PlanStep
	kind string
	rank int
}

// Plan turns the chosen items into ordered steps. blocks lists why the change cannot be
// created (empty: it can). Steps are returned even when blocked, so the screen can show them.
func Plan(h Host, items []api.ChangeItem) (steps []api.PlanStep, blocks []string) {
	progs := map[string]Program{}
	for _, p := range Programs(h.Agent) {
		progs[p.Name] = p
	}
	st := stateOf(h.Agent)
	chosen := map[string]api.ChangeItem{}
	var ps []planned
	block := func(format string, a ...any) { blocks = append(blocks, fmt.Sprintf(format, a...)) }

	for _, it := range items {
		if it.Action == "" {
			continue
		}
		if _, dup := chosen[it.Program]; dup {
			block("%s: 한 번만 고를 수 있습니다", it.Program)
			continue
		}
		chosen[it.Program] = it
	}
	removingEngine := map[string]bool{}
	for name, it := range chosen {
		p, ok := progs[name]
		if !ok {
			block("%s: 이 서버에서 다룰 수 없는 프로그램입니다", name)
			continue
		}
		if !contains(p.Actions, it.Action) {
			block("%s: %s 할 수 없습니다%s", name, actionKo(it.Action), noteSuffix(p.Note))
			continue
		}
		if p.Kind == KindEngine && it.Action == api.ActionRemove {
			removingEngine[name] = true
		}
	}

	add := func(p Program, it api.ChangeItem, auto string) {
		s, err := step(p, it, h, st)
		if err != nil {
			block("%s", err.Error())
			return
		}
		s.Auto = auto
		ps = append(ps, planned{PlanStep: s, kind: p.Kind, rank: order(p.Kind, it.Action)})
	}
	for name, it := range chosen {
		p, ok := progs[name]
		if !ok || !contains(p.Actions, it.Action) {
			continue
		}
		if removingEngine[p.Engine] {
			if it.Action != api.ActionRemove {
				block("%s: %s를 삭제하므로 함께 삭제됩니다", name, p.Engine)
			}
			continue // added below with the engine
		}
		add(p, it, "")
	}
	for _, removingEngine := range sortedKeys(removingEngine) {
		p := progs[removingEngine]
		// a server that is down but was not stopped on purpose (it failed) is stopped too:
		// the agent removes only a server stopped by a service job
		if !p.Stopped {
			add(p, api.ChangeItem{Program: removingEngine, Action: api.ActionStop}, "삭제하려면 먼저 중지합니다")
		}
		var backupTools []string
		for _, q := range Programs(h.Agent) {
			if q.Engine != removingEngine || q.Installed == "" {
				continue
			}
			switch t, _ := catalog.ToolByPackage(q.Name); {
			case q.Name == removingEngine:
				add(q, api.ChangeItem{Program: q.Name, Action: api.ActionRemove}, "")
			case t.Backup:
				// the agent keeps a backup tool while its engine is installed: engine_remove
				// removes both in one transaction
				backupTools = append(backupTools, q.Name)
			default:
				add(q, api.ChangeItem{Program: q.Name, Action: api.ActionRemove}, removingEngine+"와 함께 삭제합니다")
			}
		}
		if len(backupTools) > 0 {
			for i := range ps {
				if ps[i].Program == removingEngine && ps[i].Action == api.ActionRemove {
					ps[i].Impact += ". DB백업 도구 " + strings.Join(backupTools, ", ") + "도 함께 삭제"
				}
			}
		}
		last, ok := h.LastBackup[removingEngine]
		if !ok || h.Now.Sub(last) > BackupMaxAge {
			block("%s 삭제: 24시간 안에 성공한 전체 DB백업이 없습니다", removingEngine)
		}
	}
	for name, it := range chosen {
		// a backup tool may go only with its engine
		if t, ok := catalog.ToolByPackage(name); ok && t.Backup && it.Action == api.ActionRemove && !removingEngine[t.Engine] {
			block("%s: DB백업 도구는 엔진이 있는 동안 삭제할 수 없습니다", name)
		}
	}
	sort.SliceStable(ps, func(i, k int) bool {
		if ps[i].rank != ps[k].rank {
			return ps[i].rank < ps[k].rank
		}
		return ps[i].Program < ps[k].Program
	})
	for i := range ps {
		ps[i].Step = i + 1
		steps = append(steps, ps[i].PlanStep)
	}
	if len(steps) == 0 && len(blocks) == 0 {
		block("고른 작업이 없습니다")
	}
	return steps, blocks
}

func step(p Program, it api.ChangeItem, h Host, st state) (api.PlanStep, error) {
	s := api.PlanStep{Program: p.Name, Action: it.Action, From: p.Installed, To: it.Version,
		MinLeftMinutes: int(OtherMinLeft / time.Minute)}
	if p.Kind == KindEngine {
		s.MinLeftMinutes = int(EngineMinLeft / time.Minute)
	}
	var params any
	switch {
	case it.Action == api.ActionStop || it.Action == api.ActionStart:
		s.Type, params = policy.JobService, api.ServiceParams{Program: p.Name, Action: it.Action}
	case p.Kind == KindEngine && it.Action == api.ActionInstall:
		if it.Repo == "" {
			return s, fmt.Errorf("%s 설치: 저장소(repo)를 골라야 합니다", p.Name)
		}
		if catalog.Package(it.Repo) != p.Name {
			return s, fmt.Errorf("%s 설치: %s는 %s 저장소가 아닙니다", p.Name, it.Repo, p.Name)
		}
		s.Type, params = policy.JobInstall, api.InstallParams{Engine: p.Name, Repo: it.Repo, Version: it.Version, Settings: it.Settings}
	case p.Kind == KindAgent && it.Action == api.ActionMajor:
		// dba-agent cannot replace itself with major_upgrade (it would stop mid-job): agent_update
		// switches the repository and resumes in the new agent (docs/major-upgrade.md 11)
		mp, err := majorStep(p, it, h)
		if err != nil {
			return s, err
		}
		s.Type, params = policy.JobAgentUpdate, struct {
			Version string `json:"version,omitempty"`
			Repo    string `json:"repo"`
		}{it.Version, mp.Repo}
		s.To = mp.Repo
		if it.Version != "" {
			s.To = mp.Repo + " " + it.Version
		}
		b, err := json.Marshal(params)
		if err != nil {
			return s, err
		}
		s.Params = b
		s.Impact = fmt.Sprintf("저장소를 %s로 바꾸고 새 메이저를 설치한 뒤 agent가 다시 시작합니다(DB는 영향 없음). 설치가 실패하면 이전 저장소로 되돌립니다", mp.Repo)
		return s, nil
	case it.Action == api.ActionMajor:
		mp, err := majorStep(p, it, h)
		if err != nil {
			return s, err
		}
		if p.Kind == KindEngine {
			s.MinLeftMinutes = int(MajorMinLeft / time.Minute)
		}
		s.Type, params = policy.JobMajorUpgrade, mp
		s.To = mp.Repo
		if it.Version != "" {
			s.To = mp.Repo + " " + it.Version
		}
		b, err := json.Marshal(params)
		if err != nil {
			return s, err
		}
		s.Params = b
		s.Impact = majorImpact(p, mp, h)
		return s, nil
	case p.Kind == KindEngine && it.Action == api.ActionConfig:
		if len(it.Settings) == 0 {
			return s, fmt.Errorf("%s 설정 적용: 바꿀 값이 없습니다", p.Name)
		}
		s.Type, params = policy.JobConfigApply, api.ConfigApplyParams{Engine: p.Name, Set: it.Settings, Restart: it.Restart}
		s.To = settingsText(it.Settings)
		s.MinLeftMinutes = int(OtherMinLeft / time.Minute)
		b, err := json.Marshal(params)
		if err != nil {
			return s, err
		}
		s.Params = b
		s.Impact = "실행 중인 서버에 바로 반영합니다. 재시작이 필요한 값이면 아무것도 바꾸지 않고 실패합니다"
		if it.Restart {
			s.Impact = "실행 중인 서버에 반영하고, 재시작이 필요한 값이면 재시작합니다(그동안 접속이 끊김)"
		}
		return s, nil
	case p.Kind == KindEngine && it.Action == api.ActionUpdate:
		s.Type, params = policy.JobUpdate, api.UpdateParams{Engine: p.Name, Version: it.Version, AllowDowngrade: it.AllowDowngrade}
	case p.Kind == KindEngine && it.Action == api.ActionRemove:
		s.Type, params = policy.JobEngineRemove, api.RemoveParams{Program: p.Name}
	case p.Kind == KindAgent:
		s.Type, params = policy.JobAgentUpdate, struct {
			Version        string `json:"version,omitempty"`
			AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
		}{it.Version, it.AllowDowngrade}
	case p.Kind == KindTool && it.Action == api.ActionInstall:
		s.Type, params = policy.JobToolInstall, api.ToolInstallParams{Tool: p.Name, Version: it.Version}
	case p.Kind == KindTool && it.Action == api.ActionUpdate:
		s.Type, params = policy.JobToolUpdate, api.ToolUpdateParams{Tool: p.Name, Version: it.Version, AllowDowngrade: it.AllowDowngrade}
	case p.Kind == KindTool && it.Action == api.ActionRemove:
		s.Type, params = policy.JobToolRemove, api.RemoveParams{Program: p.Name}
	case (p.Kind == KindExporter || p.Kind == KindMonitor) && it.Action == api.ActionInstall:
		s.Type, params = policy.JobExporterInstall, api.ExporterParams{Exporter: p.Name, Version: it.Version}
	case (p.Kind == KindExporter || p.Kind == KindMonitor) && it.Action == api.ActionUpdate:
		s.Type, params = policy.JobExporterUpdate, api.ExporterParams{Exporter: p.Name, Version: it.Version, AllowDowngrade: it.AllowDowngrade}
	case (p.Kind == KindExporter || p.Kind == KindMonitor) && it.Action == api.ActionRemove:
		s.Type, params = policy.JobExporterRemove, api.RemoveParams{Program: p.Name}
	default:
		return s, fmt.Errorf("%s: %s 할 수 없습니다", p.Name, actionKo(it.Action))
	}
	b, err := json.Marshal(params)
	if err != nil {
		return s, err
	}
	s.Params = b
	s.Impact = impact(p, it)
	return s, nil
}

const cloudWatchProgram = "amazon-cloudwatch-agent"

func impact(p Program, it api.ChangeItem) string {
	switch p.Kind {
	case KindEngine:
		switch it.Action {
		case api.ActionInstall:
			return "엔진 설치·초기화, 계정과 exporter·도구 설치"
		case api.ActionUpdate:
			switch p.Name {
			case api.EngineMySQL:
				return "mysqld 재시작(수 초~수 분), binlog 수집 잠시 멈춤"
			case api.EnginePostgreSQL:
				return "PostgreSQL 재시작(수 초), WAL 수집 잠시 멈춤"
			}
			return "mongod 재시작(수 초~수 분), oplog 수집 잠시 멈춤"
		case api.ActionStop:
			return "DB 접속 불가. DB백업·binlog·oplog·WAL 수집 멈춤(알림 없음)"
		case api.ActionStart:
			return "DB 기동, 수집과 백업정책 다시 시작"
		case api.ActionRemove:
			return "패키지만 삭제. 데이터 디렉터리와 설정은 남음"
		}
	case KindAgent:
		return "agent 재시작, DB는 영향 없음"
	case KindTool:
		if it.Action == api.ActionRemove {
			return "명령어 삭제, DB는 영향 없음"
		}
		return "DB는 영향 없음"
	case KindMonitor:
		if p.Name == cloudWatchProgram {
			switch it.Action {
			case api.ActionStop:
				return "CloudWatch 지표·로그 수집 멈춤(알림 없음)"
			case api.ActionRemove:
				return "CloudWatch 수집 멈춤, 패키지 삭제. 설정은 남음"
			case api.ActionInstall:
				return catalog.CloudWatchConfig + "이 있으면 적용하고 시작, 없으면 설치만 하고 시작하지 않음"
			case api.ActionStart:
				return "적용한 설정이 없으면 " + catalog.CloudWatchConfig + "을 적용하고 시작"
			}
			return "다시 시작하고 상태 확인. 적용한 설정은 그대로"
		}
		switch it.Action {
		case api.ActionStop:
			return "Datadog 수집 멈춤(알림 없음)"
		case api.ActionRemove:
			return "Datadog 수집 멈춤, 패키지 삭제. datadog.yaml은 남음"
		case api.ActionInstall:
			return "datadog.yaml이 없으면 만들고(API 키), datadog-agent health 확인"
		}
		return "datadog-agent health 확인"
	case KindExporter:
		switch it.Action {
		case api.ActionStop:
			return "모니터링 수집 멈춤(알림 없음)"
		case api.ActionRemove:
			return "모니터링 수집 멈춤, 패키지 삭제"
		}
		if e, ok := catalog.ExporterByName(p.Name); ok {
			return fmt.Sprintf(":%d 응답 확인", e.Port)
		}
	}
	return ""
}

// majorStep checks a major upgrade item: the repository is one of p.MajorRepos (the only one
// when the item names none) and the path is allowed.
func majorStep(p Program, it api.ChangeItem, h Host) (api.MajorParams, error) {
	pkg := p.Name
	if e, ok := catalog.ExporterByName(p.Name); ok {
		pkg = e.Package
	}
	repo := it.Repo
	if repo == "" {
		if len(p.MajorRepos) != 1 {
			return api.MajorParams{}, fmt.Errorf("%s 메이저 업그레이드: 저장소(repo)를 골라야 합니다", p.Name)
		}
		repo = p.MajorRepos[0]
	}
	from := catalog.RepoForVersion(pkg, evrVersion(p.Installed))
	if err := catalog.CheckMajorPath(pkg, from, repo); err != nil {
		return api.MajorParams{}, fmt.Errorf("%s 메이저 업그레이드: %v", p.Name, err)
	}
	return api.MajorParams{Program: p.Name, Repo: repo, Version: it.Version}, nil
}

func majorImpact(p Program, mp api.MajorParams, h Host) string {
	from := catalog.RepoForVersion(p.Name, evrVersion(p.Installed))
	switch p.Kind {
	case KindEngine:
		s := fmt.Sprintf("%s → %s: 서버를 멈추고 패키지를 바꾼 뒤 새 메이저로 시작합니다. 새 서버가 데이터를 바꾼 뒤에는 DB백업 복원으로만 되돌릴 수 있습니다", from, mp.Repo)
		if p.Name == api.EngineMongoDB {
			s = fmt.Sprintf("%s → %s: 서버를 멈추고 패키지를 바꾼 뒤 새 메이저로 시작합니다. featureCompatibilityVersion은 그대로 두며 따로 올립니다", from, mp.Repo)
		}
		if last, ok := h.LastBackup[p.Name]; !ok || h.Now.Sub(last) > BackupMaxAge {
			s += ". 경고: 24시간 안에 성공한 전체 DB백업이 없습니다"
		}
		return s
	case KindExporter, KindMonitor:
		return fmt.Sprintf("저장소를 %s로 바꾸고 새 메이저를 설치한 뒤 다시 시작합니다. 실패하면 이전 저장소와 버전으로 되돌립니다", mp.Repo)
	}
	return fmt.Sprintf("저장소를 %s로 바꾸고 새 메이저를 설치합니다. 실패하면 이전 저장소와 버전으로 되돌립니다", mp.Repo)
}

// ActionKo is the Korean label of an action.
func ActionKo(a string) string { return actionKo(a) }

func actionKo(a string) string {
	switch a {
	case api.ActionInstall:
		return "설치"
	case api.ActionUpdate:
		return "업그레이드"
	case api.ActionRemove:
		return "삭제"
	case api.ActionStop:
		return "중지"
	case api.ActionStart:
		return "시작"
	case api.ActionConfBackup:
		return "변경 전 파일백업"
	case api.ActionDBBackup:
		return "변경 전 DB백업"
	case api.ActionMajor:
		return "메이저 업그레이드"
	case api.ActionConfig:
		return "설정 적용"
	}
	return a
}

// settingsText is the options of a config step, name=value in name order.
func settingsText(set map[string]string) string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		keys[i] = k + "=" + set[k]
	}
	return strings.Join(keys, ", ")
}

func noteSuffix(n string) string {
	if n == "" {
		return ""
	}
	return " (" + n + ")"
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// Requirement is the role and confirmation a set of steps needs in env: the highest role
// any step needs, and a confirmation if any step needs one.
func Requirement(steps []api.PlanStep, env api.Env) (api.Role, bool, error) {
	var role api.Role
	confirm := false
	for _, s := range steps {
		r, err := policy.ForJob(s.Type, env, s.Params)
		if err != nil {
			return "", false, err
		}
		if r.MinRole.Rank() > role.Rank() {
			role = r.MinRole
		}
		confirm = confirm || r.NeedConfirm
	}
	return role, confirm, nil
}

// Command is the dbactl command that makes the same change.
func Command(host, when string, items []api.ChangeItem) string {
	var b strings.Builder
	fmt.Fprintf(&b, "dbactl change apply --host %s --at %s", host, when)
	down := false
	for _, it := range items {
		if it.Action == "" {
			continue
		}
		v := it.Program + ":" + it.Action
		if it.Version != "" {
			v += ":" + it.Version
		}
		if it.Repo != "" {
			v += "@" + it.Repo
		}
		fmt.Fprintf(&b, " --item %s", v)
		down = down || it.AllowDowngrade
	}
	if down {
		b.WriteString(" --allow-downgrade")
	}
	return b.String()
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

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
var Engines = []string{api.EngineMySQL, api.EngineMongoDB}

// Minimum time left before the window ends for a step to start (docs/server-edit.md 4.2).
const (
	EngineMinLeft = 30 * time.Minute
	OtherMinLeft  = 5 * time.Minute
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
	// KindMonitor is a monitoring agent (datadog-agent): planned and run like an exporter.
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

func (st state) engine() string {
	for _, e := range Engines {
		if _, ok := st.pkgs[e]; ok {
			return e
		}
	}
	return ""
}

// Programs lists the server's programs for the edit table: the engine (installed, or both
// engines when none is), dba-agent, and the tools and exporters that fit the engine.
func Programs(a api.Agent) []Program {
	st := stateOf(a)
	eng := st.engine()
	var out []Program
	engines := Engines
	if eng != "" {
		engines = []string{eng}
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
		} else {
			p.Actions = []string{api.ActionInstall}
		}
		out = append(out, p)
	}
	ag := Program{Name: catalog.AgentPackage, Kind: KindAgent, Repo: catalog.AgentRepo, Active: true,
		Actions: []string{api.ActionUpdate}, Note: "dba-agent는 업그레이드만 할 수 있습니다"}
	if pk, ok := st.pkgs[catalog.AgentPackage]; ok {
		ag.Installed, ag.Latest = pk.EVR, pk.Latest
	} else {
		ag.Installed = a.AgentVersion
	}
	out = append(out, ag)
	for _, t := range catalog.Tools {
		if eng == "" || t.Engine != eng {
			continue
		}
		p := Program{Name: t.Package, Kind: KindTool, Engine: t.Engine, Repo: t.Repo}
		if pk, ok := st.pkgs[t.Package]; ok {
			p.Installed, p.Latest = pk.EVR, pk.Latest
			p.Actions = []string{api.ActionUpdate}
			if t.Backup {
				p.Note = "백업 도구는 엔진이 있는 동안 삭제할 수 없습니다"
			} else {
				p.Actions = append(p.Actions, api.ActionRemove)
			}
		} else {
			p.Latest = st.avail[t.Package].Latest
			p.Actions = []string{api.ActionInstall}
		}
		out = append(out, p)
	}
	for _, e := range catalog.Exporters {
		if e.Engine != "" && e.Engine != eng {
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
	case kind == KindEngine && action == api.ActionUpdate:
		return 3
	case kind == KindTool && (action == api.ActionInstall || action == api.ActionUpdate):
		return 4
	case kind == KindExporter && (action == api.ActionInstall || action == api.ActionUpdate || action == api.ActionStart):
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
	installingEngine := ""
	removingEngine := ""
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
		if p.Kind == KindEngine && it.Action == api.ActionInstall {
			installingEngine = name
		}
		if p.Kind == KindEngine && it.Action == api.ActionRemove {
			removingEngine = name
		}
	}
	installs := 0
	for name, it := range chosen {
		if p, ok := progs[name]; ok && p.Kind == KindEngine && it.Action == api.ActionInstall {
			installs++
		}
	}
	if installs > 1 {
		block("엔진은 하나만 설치할 수 있습니다")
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
		if installingEngine != "" && p.Engine == installingEngine && it.Action == api.ActionInstall {
			block("%s: %s 설치가 함께 설치합니다", name, installingEngine)
			continue
		}
		if removingEngine != "" && p.Engine == removingEngine {
			if it.Action != api.ActionRemove {
				block("%s: %s를 삭제하므로 함께 삭제됩니다", name, removingEngine)
			}
			continue // added below with the engine
		}
		add(p, it, "")
	}
	if removingEngine != "" {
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
					ps[i].Impact += ". 백업 도구 " + strings.Join(backupTools, ", ") + "도 함께 삭제"
				}
			}
		}
		last, ok := h.LastBackup[removingEngine]
		if !ok || h.Now.Sub(last) > BackupMaxAge {
			block("%s 삭제: 24시간 안에 성공한 전체 백업이 없습니다", removingEngine)
		}
	}
	for name, it := range chosen {
		// a backup tool may go only with its engine
		if t, ok := catalog.ToolByPackage(name); ok && t.Backup && it.Action == api.ActionRemove && removingEngine != t.Engine {
			block("%s: 백업 도구는 엔진이 있는 동안 삭제할 수 없습니다", name)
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

func impact(p Program, it api.ChangeItem) string {
	switch p.Kind {
	case KindEngine:
		switch it.Action {
		case api.ActionInstall:
			return "엔진 설치·초기화, 계정과 exporter·도구 설치"
		case api.ActionUpdate:
			if p.Name == api.EngineMySQL {
				return "mysqld 재시작(수 초~수 분), binlog 수집 잠시 멈춤"
			}
			return "mongod 재시작(수 초~수 분), oplog 수집 잠시 멈춤"
		case api.ActionStop:
			return "DB 접속 불가. 백업·binlog·oplog 수집 멈춤(알림 없음)"
		case api.ActionStart:
			return "DB 기동, 수집과 백업 정책 다시 시작"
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
	}
	return a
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

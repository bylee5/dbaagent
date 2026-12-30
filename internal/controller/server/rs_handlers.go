package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// MongoDB switchover (docs/ha.md 7.2) and member removal (7.3): one job on the PRIMARY each.

// planChecks returns the check helpers of a plan.
func planChecks(pl *api.ReplicaPlan) (add func(name, level, format string, args ...any), okSoFar func() bool) {
	pl.Checks = []api.RestoreCheck{}
	add = func(name, level, format string, args ...any) {
		pl.Checks = append(pl.Checks, api.RestoreCheck{Name: name, Level: level, Message: fmt.Sprintf(format, args...)})
	}
	okSoFar = func() bool {
		for _, c := range pl.Checks {
			if c.Level == checkError {
				return false
			}
		}
		return true
	}
	return
}

// rsAgent looks up an agent by hostname for a replica set plan.
func (s *Server) rsAgent(ctx context.Context, o operator, add func(name, level, format string, args ...any), role, host string) (api.Agent, bool) {
	a, err := s.store.GetAgentByHostname(ctx, host)
	switch {
	case errors.Is(err, store.ErrNotFound):
		add(role, checkError, "%s 에 등록된 agent가 없습니다", host)
	case err != nil:
		add(role, checkError, "%v", err)
	case !o.can(a.Env, api.RoleViewer):
		add(role, checkError, "%s 을(를) 볼 권한이 없습니다", host)
	default:
		return a, true
	}
	return a, false
}

// rsPrimary checks that a is the managed PRIMARY of a replica set and returns its replication.
func rsPrimary(a api.Agent, add func(name, level, format string, args ...any)) *api.Replication {
	i := instanceOf(a, api.EngineMongoDB)
	switch {
	case i == nil || !i.Managed || !i.Active:
		add("primary", checkError, "%s 의 MongoDB를 agent가 관리하지 않거나 멈춰 있습니다", a.Hostname)
	case i.Replication == nil || i.Replication.Role != api.RolePrimary:
		add("primary", checkError, "%s 은(는) replica set의 PRIMARY가 아닙니다", a.Hostname)
	default:
		return i.Replication
	}
	return nil
}

func memberOf(r *api.Replication, name string) *api.ReplMember {
	for i := range r.Members {
		if r.Members[i].Name == name {
			return &r.Members[i]
		}
	}
	return nil
}

// policyChecks folds the policy of the jobs into the plan.
func policyChecks(o operator, pl *api.ReplicaPlan, add func(name, level, format string, args ...any), typ string, a api.Agent) {
	need, err := policy.ForJob(typ, a.Env, nil)
	if err != nil {
		add("policy", checkError, "%v", err)
		return
	}
	if pl.Role == "" || policy.Allows(need.MinRole, pl.Role) {
		pl.Role = need.MinRole
	}
	pl.Confirm = pl.Confirm || need.NeedConfirm
	if !o.can(a.Env, need.MinRole) {
		add("policy", checkError, "%s: %s 에서 %s 권한이 필요합니다", typ, a.Env, need.MinRole)
	}
}

func (s *Server) stepDownPlan(ctx context.Context, o operator, req api.SwitchoverRequest) (pl api.ReplicaPlan, pri api.Agent, target string) {
	add, okSoFar := planChecks(&pl)
	defer func() { pl.OK = okSoFar() }()
	if req.Primary == "" || req.Replica == "" || req.Primary == req.Replica {
		add("hosts", checkError, "PRIMARY와 SECONDARY 서버를 서로 다르게 지정하세요")
		return
	}
	var ok bool
	if pri, ok = s.rsAgent(ctx, o, add, "primary", req.Primary); !ok {
		return
	}
	rep, ok := s.rsAgent(ctx, o, add, "replica", req.Replica)
	if !ok {
		return
	}
	if pri.Env != rep.Env {
		add("env", checkError, "두 서버의 환경이 다릅니다 (%s, %s)", pri.Env, rep.Env)
		return
	}
	r := rsPrimary(pri, add)
	if r == nil {
		return
	}
	add("primary", checkOK, "%s: replica set %s 의 PRIMARY, 대상이 따라잡으면 SECONDARY로 물러납니다", pri.Hostname, r.SetName)
	target = addrOf(rep, api.EngineMongoDB, 27017)
	switch m := memberOf(r, target); {
	case m == nil:
		add("replica", checkError, "%s 은(는) %s 의 replica set 멤버가 아닙니다", target, pri.Hostname)
	case m.State != "SECONDARY" || !m.Healthy:
		add("replica", checkError, "%s 은(는) %s 입니다: 건강한 SECONDARY만 PRIMARY가 됩니다", target, m.State)
	case m.LagSeconds < 0 || m.LagSeconds > 60:
		add("replica", checkError, "%s 의 지연이 %d초입니다: 60초 이하일 때 전환합니다", target, m.LagSeconds)
	default:
		add("replica", checkOK, "%s: 지연 %d초, priority를 가장 높게 올려 PRIMARY가 되게 합니다 (투표권 없는 멤버면 agent가 거절)", target, m.LagSeconds)
	}
	add("app", checkWarn, "선거 동안 몇 초 쓰기가 실패할 수 있습니다. replica set 연결 문자열을 쓰는 드라이버는 새 PRIMARY를 스스로 찾습니다")
	policyChecks(o, &pl, add, policy.JobRSStepDown, pri)
	if okSoFar() {
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (PRIMARY 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
	return
}

// stepDown makes rs_stepdown for a MongoDB switchover.
func (s *Server) stepDown(w http.ResponseWriter, r *http.Request, o operator, req api.SwitchoverRequest) {
	ctx := r.Context()
	pl, pri, target := s.stepDownPlan(ctx, o, req)
	if r.URL.Query().Get("dry_run") != "" || !pl.OK {
		writePlan(w, r, pl)
		return
	}
	if pl.Confirm && req.Confirm != pri.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("a switchover of %s (%s) requires --confirm %s", pri.Hostname, pri.Env, pri.Hostname))
		return
	}
	params, _ := json.Marshal(api.RSStepDownParams{Engine: api.EngineMongoDB, Target: target})
	j, ok := s.createRSJob(ctx, w, o, pri, policy.JobRSStepDown, params)
	if !ok {
		return
	}
	s.audit(ctx, o.User, "replica.switchover", pri.Hostname, pri.Env, map[string]any{"engine": api.EngineMongoDB, "new_primary": target, "job": j.ID})
	s.alertAbout(pri.Env, j.ID, notify.Warning, kMongoSwitchoverStarted, "MongoDB 전환을 시작했습니다.\n사용자: %s\nPRIMARY: %s -> %s\n실행: %s", o.User, pri.Hostname, target, j.ID)
	j.Params = nil
	pl.Jobs = []api.Job{j}
	writeJSON(w, http.StatusCreated, pl)
}

func writePlan(w http.ResponseWriter, r *http.Request, pl api.ReplicaPlan) {
	status := http.StatusOK
	if !pl.OK && r.URL.Query().Get("dry_run") == "" {
		status = http.StatusBadRequest
	}
	writeJSON(w, status, pl)
}

func (s *Server) createRSJob(ctx context.Context, w http.ResponseWriter, o operator, a api.Agent, typ string, params json.RawMessage) (api.Job, bool) {
	now := s.now()
	j := api.Job{ID: newID("j-", now), Type: typ, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, Params: params,
		State: api.JobPending, CreatedBy: o.User, CreatedAt: now}
	if err := s.store.CreateJob(ctx, j); err != nil {
		s.storeErr(w, err)
		return j, false
	}
	s.notify.notify(a.ID)
	return j, true
}

// handleRemoveMember: POST /v1/replicas/remove (docs/ha.md 7.3).
func (s *Server) handleRemoveMember(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.ReplicaRemoveRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	pl, pri := s.removePlan(ctx, o, req)
	if r.URL.Query().Get("dry_run") != "" || !pl.OK {
		writePlan(w, r, pl)
		return
	}
	if pl.Confirm && req.Confirm != pri.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("removing a member of %s (%s) requires --confirm %s", pri.Hostname, pri.Env, pri.Hostname))
		return
	}
	params, _ := json.Marshal(api.RSMemberRemoveParams{Engine: api.EngineMongoDB, Member: req.Member})
	j, ok := s.createRSJob(ctx, w, o, pri, policy.JobRSMemberRemove, params)
	if !ok {
		return
	}
	s.audit(ctx, o.User, "replica.remove", pri.Hostname, pri.Env, map[string]any{"member": req.Member, "job": j.ID})
	s.alertAbout(pri.Env, j.ID, notify.Warning, kMongoRemoveStarted, "MongoDB replica set에서 멤버 제거를 시작했습니다.\n사용자: %s\nreplica set: %s\n멤버: %s\n실행: %s", o.User, pri.Hostname, req.Member, j.ID)
	j.Params = nil
	pl.Jobs = []api.Job{j}
	writeJSON(w, http.StatusCreated, pl)
}

func (s *Server) removePlan(ctx context.Context, o operator, req api.ReplicaRemoveRequest) (pl api.ReplicaPlan, pri api.Agent) {
	add, okSoFar := planChecks(&pl)
	defer func() { pl.OK = okSoFar() }()
	if req.Engine == "" {
		req.Engine = api.EngineMongoDB
	}
	if req.Engine != api.EngineMongoDB {
		add("engine", checkError, "멤버 제거는 MongoDB만 됩니다 (MySQL replica는 복제를 멈추고 서버를 정리하세요)")
		return
	}
	if req.Primary == "" || !strings.Contains(req.Member, ":") {
		add("hosts", checkError, "PRIMARY 서버와 뺄 멤버(host:port)를 지정하세요")
		return
	}
	var ok bool
	if pri, ok = s.rsAgent(ctx, o, add, "primary", req.Primary); !ok {
		return
	}
	r := rsPrimary(pri, add)
	if r == nil {
		return
	}
	m := memberOf(r, req.Member)
	switch {
	case m == nil:
		add("member", checkError, "%s 은(는) %s 의 replica set 멤버가 아닙니다", req.Member, pri.Hostname)
		return
	case m.Self || m.State == "PRIMARY":
		add("member", checkError, "%s 은(는) PRIMARY입니다: 먼저 다른 멤버로 전환하세요 (dbactl replica switchover --engine mongodb)", req.Member)
		return
	}
	healthy := 0
	for _, x := range r.Members {
		if x.Name != req.Member && x.Healthy {
			healthy++
		}
	}
	add("member", checkOK, "%s (%s): replica set에서 빠지고 그 mongod는 REMOVED 상태로 남습니다", req.Member, m.State)
	add("votes", checkWarn, "남는 멤버 %d개 가운데 건강한 것 %d개. 투표 멤버가 짝수가 되면 동기화를 마친 투표권 없는 멤버에 투표권을 주고, 없으면 그대로 둡니다 (agent가 과반을 잃는 제거는 거절)", len(r.Members)-1, healthy)
	if h, _, _ := strings.Cut(req.Member, ":"); h != "" {
		if a, err := s.store.GetAgentByHostname(ctx, h); err == nil {
			add("agent", checkWarn, "%s agent는 등록된 채 남습니다: 서버를 쓰지 않으면 따로 등록을 해제하세요", a.Hostname)
		}
	}
	policyChecks(o, &pl, add, policy.JobRSMemberRemove, pri)
	if okSoFar() {
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (PRIMARY 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
	return
}

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// MongoDB replica set rolling major upgrade (docs/ha.md 7.6): every SECONDARY first (the one
// that takes over first of all), then a switchover to it, then the old PRIMARY, which is a
// SECONDARY by then. Each job runs after the one before; the featureCompatibilityVersion stays
// the old major's until mongodb_fcv, so mixed majors work and a failed member goes back alone.
//
//	major_upgrade (replica) → major_upgrade (other secondaries) → rs_stepdown (primary) →
//	major_upgrade (old primary)

// rsMemberAgents maps the members of a replica set (host:port) to their agents.
func (s *Server) rsMemberAgents(ctx context.Context) (map[string]api.Agent, error) {
	list, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]api.Agent{}
	for _, a := range list {
		if i := instanceOf(a, api.EngineMongoDB); i != nil && i.Managed {
			out[addrOf(a, api.EngineMongoDB, 27017)] = a
		}
	}
	return out, nil
}

// mongoRollingPlan plans the jobs; order is the agents to upgrade, the old primary last.
func (s *Server) mongoRollingPlan(ctx context.Context, o operator, req api.RollingUpgradeRequest) (pl api.ReplicaPlan, pri api.Agent, order []api.Agent, target string) {
	add, okSoFar := planChecks(&pl)
	defer func() { pl.OK = okSoFar() }()
	if req.Primary == "" || req.Replica == "" || req.Primary == req.Replica {
		add("hosts", checkError, "PRIMARY와 먼저 PRIMARY를 넘겨받을 SECONDARY 서버를 서로 다르게 지정하세요")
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
	r := rsPrimary(pri, add)
	if r == nil {
		return
	}
	pi := instanceOf(pri, api.EngineMongoDB)
	from := catalog.RepoForVersion(api.EngineMongoDB, evrVersionOf(pi.Version))
	switch {
	case req.Repo == "":
		add("major", checkError, "대상 저장소(--repo)를 지정하세요 (%s 에서 갈 수 있는 곳: %v)", from, catalog.MajorPaths[from])
		return
	default:
		if err := catalog.CheckMajorPath(api.EngineMongoDB, from, req.Repo); err != nil {
			add("major", checkError, "%v", err)
			return
		}
	}
	agents, err := s.rsMemberAgents(ctx)
	if err != nil {
		add("members", checkError, "%v", err)
		return
	}
	target = addrOf(rep, api.EngineMongoDB, 27017)
	if m := memberOf(r, target); m == nil {
		add("replica", checkError, "%s 은(는) %s 의 replica set %s 멤버가 아닙니다", target, pri.Hostname, r.SetName)
		return
	}
	// the replica first, then the other secondaries in the set's order, the primary last
	order = []api.Agent{rep}
	for _, m := range r.Members {
		a, known := agents[m.Name]
		switch {
		case m.State == "PRIMARY":
			if !known || a.ID != pri.ID {
				add("members", checkError, "%s 이(가) PRIMARY입니다 (%s 이(가) 아님)", m.Name, pri.Hostname)
			}
			continue
		case !known:
			add("members", checkError, "%s (%s) 을(를) agent가 관리하지 않습니다: 모든 멤버를 같은 메이저로 올려야 합니다", m.Name, m.State)
			continue
		case m.State != "SECONDARY" || !m.Healthy:
			add("members", checkError, "%s 은(는) %s 입니다: 건강한 SECONDARY만 올립니다", m.Name, m.State)
			continue
		case a.Env != pri.Env:
			add("members", checkError, "%s 의 환경(%s)이 PRIMARY(%s)와 다릅니다", a.Hostname, a.Env, pri.Env)
			continue
		}
		if !o.can(a.Env, api.RoleViewer) {
			add("members", checkError, "%s 을(를) 볼 권한이 없습니다", a.Hostname)
			continue
		}
		if i := instanceOf(a, api.EngineMongoDB); !sameSeriesEVR(i.Version, evrVersionOf(pi.Version)) {
			add("members", checkError, "%s 은(는) MongoDB %s, PRIMARY는 %s 입니다: 같은 메이저에서 시작합니다", a.Hostname, evrVersionOf(i.Version), evrVersionOf(pi.Version))
			continue
		}
		if a.ID != rep.ID {
			order = append(order, a)
		}
	}
	if !okSoFar() {
		return
	}
	order = append(order, pri)
	names := make([]string, len(order))
	for i, a := range order {
		names[i] = a.Hostname
	}
	add("major", checkOK, "%s → %s: %v 순서로, %s 다음에 PRIMARY를 %s(으)로 넘깁니다", from, req.Repo, names, order[len(order)-2].Hostname, target)
	for _, a := range order {
		policyChecks(o, &pl, add, policy.JobMajorUpgrade, a)
	}
	policyChecks(o, &pl, add, policy.JobRSStepDown, pri)
	add("fcv", checkOK, "featureCompatibilityVersion은 그대로 둡니다: 섞인 메이저로 돌고, 실패한 멤버는 혼자 과거 빌드로 돌아갑니다. 다 끝나고 잘 돌면 mongodb_fcv로 올리세요")
	add("vote", checkWarn, "%s 에 투표권이 없으면 전환 Job에서 agent가 거절합니다(그 전까지 올린 SECONDARY는 새 메이저로 남음)", target)
	add("check", checkWarn, "Job의 사전 확인이 업그레이드 검사를 다시 하지만, 막히는 항목은 먼저 dbactl upgrade check --host 로 멤버마다 확인하세요")
	add("window", checkWarn, "변경 시간대(window)를 보지 않고 바로 시작합니다. 전환 동안 몇 초 쓰기가 실패할 수 있고, 끝나면 %s 이(가) PRIMARY로 남습니다", target)
	if okSoFar() {
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (PRIMARY 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
	return
}

func (s *Server) mongoRollingUpgrade(w http.ResponseWriter, r *http.Request, o operator, req api.RollingUpgradeRequest) {
	ctx := r.Context()
	pl, pri, order, target := s.mongoRollingPlan(ctx, o, req)
	if r.URL.Query().Get("dry_run") != "" || !pl.OK {
		writePlan(w, r, pl)
		return
	}
	if pl.Confirm && req.Confirm != pri.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("a rolling upgrade of %s (%s) requires --confirm %s", pri.Hostname, pri.Env, pri.Hostname))
		return
	}
	mp, _ := json.Marshal(api.MajorParams{Program: api.EngineMongoDB, Repo: req.Repo, Version: req.Version})
	sp, _ := json.Marshal(api.RSStepDownParams{Engine: api.EngineMongoDB, Target: target})
	now := s.now()
	job := func(a api.Agent, typ string, p json.RawMessage) api.Job {
		return api.Job{ID: newID("j-", now), Type: typ, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, Params: p}
	}
	var jobs []api.Job
	for _, a := range order[:len(order)-1] {
		jobs = append(jobs, job(a, policy.JobMajorUpgrade, mp))
	}
	jobs = append(jobs, job(pri, policy.JobRSStepDown, sp), job(pri, policy.JobMajorUpgrade, mp))
	if !s.createChain(ctx, w, o.User, jobs) {
		return
	}
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	s.audit(ctx, o.User, "replica.rolling_upgrade", pri.Hostname, pri.Env, map[string]any{"engine": api.EngineMongoDB, "new_primary": target,
		"repo": req.Repo, "version": req.Version, "jobs": ids})
	s.alert(pri.Env, notify.Warning, "MongoDB 순차 메이저 업그레이드 시작", "%s started a MongoDB rolling upgrade to %s: %d secondaries first, then a switchover to %s, then %s (jobs %s)",
		o.User, req.Repo, len(order)-1, target, pri.Hostname, jobs[0].ID)
	pl.Jobs = jobs
	for i := range pl.Jobs {
		pl.Jobs[i].Params = nil
	}
	writeJSON(w, http.StatusCreated, pl)
}

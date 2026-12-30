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

// handleRollingUpgrade: POST /v1/rolling-upgrades (docs/ha.md 7.5, MongoDB 7.6). A MySQL source and its
// replica go to the next major with five jobs, each after the one before:
//
//	major_upgrade (replica) → switchover_demote (source) → switchover_promote (replica) →
//	major_upgrade (old source) → replica_start (old source)
//
// The old source replicates again only once it runs the new major: a replica of an older
// major than its source is not supported by MySQL.
func (s *Server) handleRollingUpgrade(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.RollingUpgradeRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Engine == api.EngineMongoDB {
		s.mongoRollingUpgrade(w, r, o, req)
		return
	}
	ctx := r.Context()
	pl, pri, rep := s.rollingPlan(ctx, o, req)
	if r.URL.Query().Get("dry_run") != "" || !pl.OK {
		writePlan(w, r, pl)
		return
	}
	if pl.Confirm && req.Confirm != pri.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("a rolling upgrade of %s (%s) requires --confirm %s", pri.Hostname, pri.Env, pri.Hostname))
		return
	}
	pw, err := s.sharedReplPassword(ctx, o.User, api.EngineMySQL, pri, rep)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "replication password: "+err.Error())
		return
	}
	sw, err := s.switchoverJobs(pri, rep, pw)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	mp, _ := json.Marshal(api.MajorParams{Program: api.EngineMySQL, Repo: req.Repo, Version: req.Version})
	now := s.now()
	major := func(a api.Agent) api.Job {
		return api.Job{ID: newID("j-", now), Type: policy.JobMajorUpgrade, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, Params: mp}
	}
	jobs := []api.Job{major(rep), sw[0], sw[1], major(pri), sw[2]}
	if !s.createChain(ctx, w, o.User, jobs) {
		return
	}
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	s.audit(ctx, o.User, "replica.rolling_upgrade", pri.Hostname, pri.Env, map[string]any{"replica": rep.Hostname, "repo": req.Repo,
		"version": req.Version, "jobs": ids})
	s.alert(pri.Env, notify.Warning, "순차 메이저 업그레이드 시작", "%s started a rolling upgrade to %s: %s first, then a switchover, then %s (jobs %s)", o.User, req.Repo, rep.Hostname, pri.Hostname, jobs[0].ID)
	pl.Jobs = jobs
	for i := range pl.Jobs {
		pl.Jobs[i].Params = nil
	}
	writeJSON(w, http.StatusCreated, pl)
}

func (s *Server) rollingPlan(ctx context.Context, o operator, req api.RollingUpgradeRequest) (pl api.ReplicaPlan, pri, rep api.Agent) {
	if req.Engine == "" {
		req.Engine = api.EngineMySQL
	}
	pl, pri, rep = s.switchoverPlan(ctx, o, api.SwitchoverRequest{Engine: req.Engine, Primary: req.Primary, Replica: req.Replica})
	add := func(name, level, format string, args ...any) {
		pl.Checks = append(pl.Checks, api.RestoreCheck{Name: name, Level: level, Message: fmt.Sprintf(format, args...)})
	}
	defer func() {
		pl.OK = true
		for _, c := range pl.Checks {
			if c.Level == checkError {
				pl.OK = false
			}
		}
	}()
	if req.Engine != api.EngineMySQL {
		add("engine", checkError, "순차 메이저 업그레이드는 MySQL과 MongoDB만 됩니다")
		return
	}
	if !pl.OK {
		return
	}
	// the switchover's own "can run" line; the whole plan's comes last
	checks := pl.Checks[:0]
	for _, c := range pl.Checks {
		if c.Name != "policy" || c.Level != checkOK {
			checks = append(checks, c)
		}
	}
	pl.Checks = checks
	pi, ri := instanceOf(pri, api.EngineMySQL), instanceOf(rep, api.EngineMySQL)
	from := catalog.RepoForVersion(api.EngineMySQL, evrVersionOf(pi.Version))
	switch {
	case !sameSeriesEVR(ri.Version, evrVersionOf(pi.Version)):
		add("major", checkError, "원본은 MySQL %s, replica는 %s 입니다: 같은 메이저에서 시작합니다", evrVersionOf(pi.Version), evrVersionOf(ri.Version))
	case req.Repo == "":
		add("major", checkError, "대상 저장소(--repo)를 지정하세요 (%s 에서 갈 수 있는 곳: %v)", from, catalog.MajorPaths[from])
	default:
		if err := catalog.CheckMajorPath(api.EngineMySQL, from, req.Repo); err != nil {
			add("major", checkError, "%v", err)
		} else {
			add("major", checkOK, "%s → %s: %s 를 먼저, 전환 뒤 %s 를 올립니다", from, req.Repo, rep.Hostname, pri.Hostname)
		}
	}
	for _, a := range []api.Agent{rep, pri} {
		policyChecks(o, &pl, add, policy.JobMajorUpgrade, a)
	}
	add("order", checkOK, "과거 원본은 새 메이저로 올린 뒤에 새 원본의 replica가 됩니다 (과거 메이저 replica는 MySQL이 지원하지 않음)")
	add("check", checkWarn, "Job의 사전 확인이 업그레이드 검사(upgrade check)를 다시 하지만, 막히는 항목은 먼저 dbactl upgrade check --host 로 두 서버 모두 확인하세요")
	add("window", checkWarn, "변경 시간대(window)를 보지 않고 바로 시작합니다. 원본 업그레이드 동안 응용은 새 원본(%s)으로 옮겨 두어야 합니다", rep.Hostname)
	ok := true
	for _, c := range pl.Checks {
		ok = ok && c.Level != checkError
	}
	if ok {
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (원본 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
	return
}

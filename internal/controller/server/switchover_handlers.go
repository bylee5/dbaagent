package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// handleSwitchover: POST /v1/switchovers (docs/ha.md 7.1; MongoDB 7.2 in rs_handlers.go). switchover_demote on the source,
// switchover_promote on the replica, replica_start on the old source, each after the one
// before. ?dry_run=1 returns the plan only.
func (s *Server) handleSwitchover(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.SwitchoverRequest
	if !readJSON(w, r, &req) {
		return
	}
	if req.Engine == api.EngineMongoDB {
		s.stepDown(w, r, o, req)
		return
	}
	ctx := r.Context()
	pl, pri, rep := s.switchoverPlan(ctx, o, req)
	if r.URL.Query().Get("dry_run") != "" || !pl.OK {
		status := http.StatusOK
		if !pl.OK && r.URL.Query().Get("dry_run") == "" {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, pl)
		return
	}
	if pl.Confirm && req.Confirm != pri.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("a switchover of %s (%s) requires --confirm %s", pri.Hostname, pri.Env, pri.Hostname))
		return
	}
	if req.Engine == "" {
		req.Engine = api.EngineMySQL
	}
	pw, err := s.sharedReplPassword(ctx, o.User, req.Engine, pri, rep)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "replication password: "+err.Error())
		return
	}
	var jobs []api.Job
	if req.Engine == api.EnginePostgreSQL {
		jobs, err = s.pgSwitchoverJobs(pri, rep, pw)
	} else {
		jobs, err = s.switchoverJobs(pri, rep, pw)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.createChain(ctx, w, o.User, jobs) {
		return
	}
	s.audit(ctx, o.User, "replica.switchover", pri.Hostname, pri.Env, map[string]any{"new_source": rep.Hostname, "engine": req.Engine,
		"jobs": []string{jobs[0].ID, jobs[1].ID, jobs[2].ID}})
	s.alert(pri.Env, notify.Warning, "전환 시작", "%s started a switchover: %s becomes the source, %s its replica (jobs %s)", o.User, rep.Hostname, pri.Hostname, jobs[0].ID)
	pl.Jobs = jobs
	for i := range pl.Jobs {
		pl.Jobs[i].Params = nil
	}
	writeJSON(w, http.StatusCreated, pl)
}

// switchoverJobs are switchover_demote on pri, switchover_promote on rep and replica_start on
// pri, with the replication password sealed to each agent's job key; not chained yet.
func (s *Server) switchoverJobs(pri, rep api.Agent, pw string) ([]api.Job, error) {
	priAddr, repAddr := addrOf(pri, api.EngineMySQL, 3306), addrOf(rep, api.EngineMySQL, 3306)
	sealPri, err1 := jobkey.Seal(pri.Inventory.JobKey, []byte(pw))
	sealRep, err2 := jobkey.Seal(rep.Inventory.JobKey, []byte(pw))
	if err := errors.Join(err1, err2); err != nil {
		return nil, fmt.Errorf("job key: %w", err)
	}
	demote, _ := json.Marshal(api.SwitchoverParams{Engine: api.EngineMySQL, Peer: repAddr, Password: sealPri})
	promote, _ := json.Marshal(api.SwitchoverParams{Engine: api.EngineMySQL, Peer: priAddr, Password: sealRep})
	start, _ := json.Marshal(api.ReplicaStartParams{Engine: api.EngineMySQL, SourceHost: rep.Hostname,
		SourcePort: instanceOf(rep, api.EngineMySQL).Port, Password: sealPri})
	now := s.now()
	return []api.Job{
		{ID: newID("j-", now), Type: policy.JobSwitchoverDemote, AgentID: pri.ID, Hostname: pri.Hostname, Env: pri.Env, Params: demote},
		{ID: newID("j-", now), Type: policy.JobSwitchoverPromote, AgentID: rep.ID, Hostname: rep.Hostname, Env: rep.Env, Params: promote},
		{ID: newID("j-", now), Type: policy.JobReplicaStart, AgentID: pri.ID, Hostname: pri.Hostname, Env: pri.Env, Params: start},
	}, nil
}

// createChain creates jobs each waiting for the one before (Job.after) and wakes their agents.
func (s *Server) createChain(ctx context.Context, w http.ResponseWriter, by string, jobs []api.Job) bool {
	now := s.now()
	for i := range jobs {
		jobs[i].State, jobs[i].CreatedBy, jobs[i].CreatedAt = api.JobPending, by, now
		if i > 0 {
			jobs[i].After = jobs[i-1].ID
		}
		if err := s.store.CreateJob(ctx, jobs[i]); err != nil {
			s.storeErr(w, fmt.Errorf("job %d of %d: %w", i+1, len(jobs), err))
			return false
		}
	}
	for _, j := range jobs {
		s.notify.notify(j.AgentID)
	}
	return true
}

func addrOf(a api.Agent, engine string, def int) string {
	port := def
	if i := instanceOf(a, engine); i != nil && i.Port > 0 {
		port = i.Port
	}
	return fmt.Sprintf("%s:%d", a.Hostname, port)
}

// sharedReplPassword is the replication password from whichever agent's vault has it, put
// under the other too so that the next switchover finds it on either side.
func (s *Server) sharedReplPassword(ctx context.Context, by, engine string, agents ...api.Agent) (string, error) {
	name := api.ReplSecretFor(engine)
	var pw string
	var missing []api.Agent
	for _, a := range agents {
		sv, err := s.openSecret(ctx, a.ID, name, 0)
		switch {
		case err == nil && pw == "":
			pw = sv.Value
		case err == nil:
		case errors.Is(err, store.ErrNotFound):
			missing = append(missing, a)
		default:
			return "", err
		}
	}
	if pw == "" {
		return "", fmt.Errorf("no %s in the vault of %s or %s (was the replica set up with dbactl replica setup?)", name, agents[0].Hostname, agents[1].Hostname)
	}
	for _, a := range missing {
		v, err := s.putSecret(ctx, a.ID, name, by, pw)
		if err != nil {
			return "", err
		}
		s.audit(ctx, by, "secret.create", a.Hostname+"/"+name, a.Env, map[string]int{"version": v})
	}
	return pw, nil
}

func (s *Server) switchoverPlan(ctx context.Context, o operator, req api.SwitchoverRequest) (pl api.ReplicaPlan, pri, rep api.Agent) {
	pl.Checks = []api.RestoreCheck{}
	add := func(name, level, format string, args ...any) {
		pl.Checks = append(pl.Checks, api.RestoreCheck{Name: name, Level: level, Message: fmt.Sprintf(format, args...)})
	}
	okSoFar := func() bool {
		for _, c := range pl.Checks {
			if c.Level == checkError {
				return false
			}
		}
		return true
	}
	defer func() { pl.OK = okSoFar() }()
	if req.Engine == "" {
		req.Engine = api.EngineMySQL
	}
	if req.Engine != api.EngineMySQL && req.Engine != api.EnginePostgreSQL {
		add("engine", checkError, "전환은 MySQL, MongoDB, PostgreSQL만 됩니다")
		return
	}
	if req.Primary == "" || req.Replica == "" || req.Primary == req.Replica {
		add("hosts", checkError, "원본(primary)과 replica 서버를 서로 다르게 지정하세요")
		return
	}
	get := func(role, host string) (api.Agent, bool) {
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
	var ok bool
	if pri, ok = get("primary", req.Primary); !ok {
		return
	}
	if rep, ok = get("replica", req.Replica); !ok {
		return
	}
	if pri.Env != rep.Env {
		add("env", checkError, "두 서버의 환경이 다릅니다 (%s, %s)", pri.Env, rep.Env)
		return
	}
	pi, ri := instanceOf(pri, api.EngineMySQL), instanceOf(rep, api.EngineMySQL)
	switch {
	case req.Engine == api.EnginePostgreSQL:
		pgSwitchoverChecks(pri, rep, add)
	case pi == nil || !pi.Managed || !pi.Active:
		add("primary", checkError, "%s 의 MySQL을 agent가 관리하지 않거나 멈춰 있습니다", pri.Hostname)
	case pi.Replication == nil || pi.Replication.Role != api.RolePrimary:
		add("primary", checkError, "%s 은(는) 원본(primary)이 아닙니다", pri.Hostname)
	case len(pi.Replication.Replicas) != 1:
		add("primary", checkError, "%s 의 replica가 %d개입니다: replica가 하나일 때만 전환합니다 (다른 replica가 과거 원본에 남지 않게)", pri.Hostname, len(pi.Replication.Replicas))
	default:
		add("primary", checkOK, "%s: 쓰기를 멈추고 replica가 따라잡으면 새 원본의 replica가 됩니다", pri.Hostname)
	}
	switch {
	case req.Engine == api.EnginePostgreSQL:
	case ri == nil || !ri.Managed || !ri.Active:
		add("replica", checkError, "%s 의 MySQL을 agent가 관리하지 않거나 멈춰 있습니다", rep.Hostname)
	case ri.Replication == nil || ri.Replication.Role != api.RoleReplica:
		add("replica", checkError, "%s 은(는) replica가 아닙니다", rep.Hostname)
	case ri.Replication.Source != addrOf(pri, api.EngineMySQL, 3306):
		add("replica", checkError, "%s 의 source는 %s 입니다 (%s 가 아님)", rep.Hostname, ri.Replication.Source, pri.Hostname)
	case ri.Replication.IO != "Yes" || ri.Replication.SQL != "Yes":
		add("replica", checkError, "%s 의 복제가 돌지 않습니다 (IO %s, SQL %s)", rep.Hostname, ri.Replication.IO, ri.Replication.SQL)
	case ri.Replication.LagSeconds < 0 || ri.Replication.LagSeconds > 60:
		add("replica", checkError, "%s 의 지연이 %d초입니다: 60초 이하일 때 전환합니다", rep.Hostname, ri.Replication.LagSeconds)
	default:
		add("replica", checkOK, "%s: 지연 %d초, 새 원본이 됩니다", rep.Hostname, ri.Replication.LagSeconds)
	}
	for _, a := range []api.Agent{pri, rep} {
		if a.Inventory == nil || a.Inventory.JobKey == "" {
			add("job-key", checkError, "%s agent가 job key를 보내지 않았습니다", a.Hostname)
		}
	}
	found := false
	for _, a := range []api.Agent{pri, rep} {
		if _, err := s.store.GetSecret(ctx, a.ID, api.ReplSecretFor(req.Engine), 0); err == nil {
			found = true
		}
	}
	if !found {
		add("secret", checkError, "두 서버의 vault에 %s 이(가) 없습니다 (dbactl replica setup으로 만든 복제만 전환합니다)", api.ReplSecretFor(req.Engine))
	}
	add("app", checkWarn, "전환하는 동안 쓰기가 멈춥니다. 응용 접속(DNS·프록시)은 끝난 뒤 %s 로 직접 바꾸세요", rep.Hostname)
	for _, j := range []struct {
		typ string
		a   api.Agent
	}{{policy.JobSwitchoverDemote, pri}, {policy.JobSwitchoverPromote, rep}, {policy.JobReplicaStart, pri}} {
		need, err := policy.ForJob(j.typ, j.a.Env, nil)
		if err != nil {
			add("policy", checkError, "%v", err)
			continue
		}
		if pl.Role == "" || policy.Allows(need.MinRole, pl.Role) {
			pl.Role = need.MinRole
		}
		pl.Confirm = pl.Confirm || need.NeedConfirm
		if !o.can(j.a.Env, need.MinRole) {
			add("policy", checkError, "%s: %s 에서 %s 권한이 필요합니다", j.typ, j.a.Env, need.MinRole)
		}
	}
	if okSoFar() {
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (원본 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
	return
}

// switchoverEnded handles a switchover_promote that failed or was canceled after the demote
// succeeded: before the promote, the old source writes again through switchover_revert;
// after it, only an alert (docs/ha.md 7.1).
func (s *Server) switchoverEnded(ctx context.Context, j api.Job) {
	if j.Type != policy.JobSwitchoverPromote || (j.State != api.JobFailed && j.State != api.JobCanceled) || j.After == "" {
		return
	}
	var res api.SwitchoverResult
	_ = json.Unmarshal(j.Result, &res)
	var jp api.SwitchoverParams
	_ = json.Unmarshal(j.Params, &jp)
	engine := jp.Engine
	if engine == "" {
		engine = api.EngineMySQL
	}
	if res.Promoted {
		s.alertHost(j.Env, j.Hostname, notify.Critical, "전환 뒤 확인 필요", "switchover: %s was promoted but job %s ended %s: %s. Check both servers before writing", j.Hostname, j.ID, j.State, j.Message)
		return
	}
	demote, err := s.store.GetJob(ctx, j.After)
	if err != nil || demote.State != api.JobSucceeded {
		return // the demote wrote again itself, or never stopped writing
	}
	fail := func(why string) {
		s.log.Error("switchover revert", "job", j.ID, "err", why)
		hand := "set read_only=OFF by hand"
		if engine == api.EnginePostgreSQL {
			hand = "start PostgreSQL there by hand"
		}
		s.alertHost(demote.Env, demote.Hostname, notify.Critical, "전환 되돌리기 실패", "switchover: %s stopped taking writes after job %s ended %s, and the revert could not be made (%s): %s once %s is known not to take writes", demote.Hostname, j.ID, j.State, why, hand, j.Hostname)
	}
	pri, err1 := s.store.GetAgent(ctx, demote.AgentID)
	rep, err2 := s.store.GetAgent(ctx, j.AgentID)
	if err := errors.Join(err1, err2); err != nil {
		fail(err.Error())
		return
	}
	pw, err := s.sharedReplPassword(ctx, "controller", engine, pri, rep)
	if err != nil {
		fail(err.Error())
		return
	}
	if pri.Inventory == nil {
		fail("no inventory")
		return
	}
	sealed, err := jobkey.Seal(pri.Inventory.JobKey, []byte(pw))
	if err != nil {
		fail(err.Error())
		return
	}
	defPort := map[string]int{api.EngineMySQL: 3306, api.EnginePostgreSQL: 5432}[engine]
	params, _ := json.Marshal(api.SwitchoverParams{Engine: engine, Peer: addrOf(rep, engine, defPort), Password: sealed})
	now := s.now()
	rj := api.Job{ID: newID("j-", now), Type: policy.JobSwitchoverRevert, AgentID: pri.ID, Hostname: pri.Hostname, Env: pri.Env,
		Params: params, State: api.JobPending, CreatedBy: "controller", CreatedAt: now}
	if err := s.store.CreateJob(ctx, rj); err != nil {
		fail(err.Error())
		return
	}
	s.notify.notify(pri.ID)
	s.audit(ctx, "controller", "job.create", rj.ID, rj.Env, map[string]any{"type": rj.Type, "host": rj.Hostname, "after_failed": j.ID})
	s.alertHost(pri.Env, pri.Hostname, notify.Critical, "전환 취소, 원본 쓰기 재개", "switchover: job %s on %s ended %s before the promote: %s writes again through job %s", j.ID, j.Hostname, j.State, pri.Hostname, rj.ID)
}

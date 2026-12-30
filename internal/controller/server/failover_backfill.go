package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// includeName is a schema or schema.table (the agent checks the same).
var includeName = regexp.MustCompile("^[^.`'\"\\s]+(\\.[^.`'\"\\s]+)?$")

// handleFailoverBackfill: POST /v1/failover-backfills (docs/ha.md 7.8). failover_backfill on the
// new source finds the old source's transactions it lacks, checks them and, with execute,
// replays them. ?dry_run=1 returns the plan only.
func (s *Server) handleFailoverBackfill(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.FailoverBackfillRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	pl, old, cur := s.failoverBackfillPlan(ctx, o, req)
	if r.URL.Query().Get("dry_run") != "" || !pl.OK {
		status := http.StatusOK
		if !pl.OK && r.URL.Query().Get("dry_run") == "" {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, pl)
		return
	}
	if pl.Confirm && req.Confirm != cur.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("replaying on %s (%s) requires --confirm %s", cur.Hostname, cur.Env, cur.Hostname))
		return
	}
	pw, err := s.sharedReplPassword(ctx, o.User, api.EngineMySQL, old, cur)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "replication password: "+err.Error())
		return
	}
	sealed, err := jobkey.Seal(cur.Inventory.JobKey, []byte(pw))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "job key: "+err.Error())
		return
	}
	params, _ := json.Marshal(api.FailoverBackfillParams{Engine: api.EngineMySQL, Peer: addrOf(old, api.EngineMySQL, 3306),
		Password: sealed, Include: req.Include, Exclude: req.Exclude, Execute: req.Execute})
	j := api.Job{ID: newID("j-", s.now()), Type: policy.JobFailoverBackfill, AgentID: cur.ID, Hostname: cur.Hostname, Env: cur.Env, Params: params}
	if !s.createChain(ctx, w, o.User, []api.Job{j}) {
		return
	}
	s.audit(ctx, o.User, "replica.failover_backfill", cur.Hostname, cur.Env, map[string]any{"old_source": old.Hostname,
		"execute": req.Execute, "include": req.Include, "exclude": req.Exclude, "job": j.ID})
	if req.Execute {
		s.alertAbout(cur.Env, j.ID, notify.Warning, kBackfillStarted, "수동 승격 뒤 과거 원본에만 남은 트랜잭션을 다시 적용하기 시작했습니다.\n사용자: %s\n과거 원본: %s\n적용할 서버: %s\n실행: %s", o.User, old.Hostname, cur.Hostname, j.ID)
	}
	j.Params = nil
	pl.Jobs = []api.Job{j}
	writeJSON(w, http.StatusCreated, pl)
}

func (s *Server) failoverBackfillPlan(ctx context.Context, o operator, req api.FailoverBackfillRequest) (pl api.ReplicaPlan, old, cur api.Agent) {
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
	if req.Engine != "" && req.Engine != api.EngineMySQL {
		add("engine", checkError, "failover 뒤 정리는 MySQL만 됩니다")
		return
	}
	if req.OldPrimary == "" || req.NewPrimary == "" || req.OldPrimary == req.NewPrimary {
		add("hosts", checkError, "과거 원본(--old)과 새 원본(--new)을 서로 다르게 지정하세요")
		return
	}
	for _, x := range append(append([]string{}, req.Include...), req.Exclude...) {
		if !includeName.MatchString(x) {
			add("tables", checkError, "include/exclude %q: 스키마 또는 스키마.테이블로 적으세요", x)
			return
		}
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
	if old, ok = get("old", req.OldPrimary); !ok {
		return
	}
	if cur, ok = get("new", req.NewPrimary); !ok {
		return
	}
	if old.Env != cur.Env {
		add("env", checkError, "두 서버의 환경이 다릅니다 (%s, %s)", old.Env, cur.Env)
		return
	}
	oi, ci := instanceOf(old, api.EngineMySQL), instanceOf(cur, api.EngineMySQL)
	switch {
	case oi == nil || !oi.Managed:
		add("old", checkError, "%s 의 MySQL을 agent가 관리하지 않습니다", old.Hostname)
	case !oi.Active:
		add("old", checkError, "%s 의 MySQL이 멈춰 있습니다: binlog를 읽으려면 띄워야 합니다 (super_read_only=ON으로)", old.Hostname)
	default:
		add("old", checkOK, "%s: binlog를 복제 계정으로 읽습니다. super_read_only=ON이어야 합니다 (agent가 확인)", old.Hostname)
	}
	switch {
	case ci == nil || !ci.Managed || !ci.Active:
		add("new", checkError, "%s 의 MySQL을 agent가 관리하지 않거나 멈춰 있습니다", cur.Hostname)
	case ci.Replication != nil && ci.Replication.Role == api.RoleReplica:
		add("new", checkError, "%s 은(는) 아직 replica입니다 (source %s): 승격한 서버를 지정하세요", cur.Hostname, ci.Replication.Source)
	default:
		add("new", checkOK, "%s: 과거 원본에만 있는 GTID를 찾아 이 서버의 행과 비교합니다", cur.Hostname)
	}
	if tool := missingTablePITRTool(cur); tool != "" {
		add("tool", checkError, "%s 에 %s 가 없습니다 (서버 편집 → 도구 설치)", cur.Hostname, tool)
	}
	if cur.Inventory == nil || cur.Inventory.JobKey == "" {
		add("job-key", checkError, "%s agent가 job key를 보내지 않았습니다", cur.Hostname)
	}
	found := false
	for _, a := range []api.Agent{old, cur} {
		if _, err := s.store.GetSecret(ctx, a.ID, api.ReplSecretFor(api.EngineMySQL), 0); err == nil {
			found = true
		}
	}
	if !found {
		add("secret", checkError, "두 서버의 vault에 %s 이(가) 없습니다 (dbactl replica setup으로 만든 복제만 됩니다)", api.ReplSecretFor(api.EngineMySQL))
	}
	if req.Execute {
		add("execute", checkWarn, "충돌이 없으면 행 변경을 %s 에 새 GTID로 적용합니다. 충돌이 하나라도 있으면 아무것도 적용하지 않습니다. 과거 원본은 그 뒤 replica로 다시 만드세요", cur.Hostname)
	} else {
		add("execute", checkOK, "찾고 비교만 합니다 (--execute 없이): 결과를 보고 다시 실행하세요")
	}
	params, _ := json.Marshal(api.FailoverBackfillParams{Execute: req.Execute})
	need, err := policy.ForJob(policy.JobFailoverBackfill, cur.Env, params)
	if err != nil {
		add("policy", checkError, "%v", err)
		return
	}
	pl.Role, pl.Confirm = need.MinRole, need.NeedConfirm
	if !o.can(cur.Env, need.MinRole) {
		add("policy", checkError, "%s 에서 %s 권한이 필요합니다", cur.Env, need.MinRole)
	} else if okSoFar() {
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (새 원본 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
	return
}

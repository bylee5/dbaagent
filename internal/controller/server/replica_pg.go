package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// PostgreSQL streaming replication (docs/ha.md 6.4, 7.7): repl_account on the source, then
// replica_start on the standby, which copies the source with pg_basebackup. No backup is
// restored, so there is no restore job; the standby takes the source's agent passwords.

// pgAgentSecrets are the source's vault secrets a standby takes: it has the source's roles.
var pgAgentSecrets = []string{"postgresql.dba_agent", "postgresql.dba_exporter"}

// pgMajor is the major version of a PostgreSQL EVR (19 of 19.0-3.DBA).
func pgMajor(evr string) int { return leadingInt(evrVersionOf(evr)) }

// pgReplicaPlan checks a PostgreSQL standby: src the source, rep the new standby.
func (s *Server) pgReplicaPlan(ctx context.Context, o operator, req api.ReplicaRequest, src, rep api.Agent, add func(name, level, format string, args ...any), okSoFar func() bool, pl *api.ReplicaPlan) {
	si, ri := instanceOf(src, api.EnginePostgreSQL), instanceOf(rep, api.EnginePostgreSQL)
	switch {
	case si == nil || !si.Managed:
		add("source", checkError, "%s 의 PostgreSQL을 agent가 관리하지 않습니다", src.Hostname)
	case !si.Active:
		add("source", checkError, "%s 의 PostgreSQL이 멈춰 있습니다", src.Hostname)
	case si.Replication != nil && si.Replication.Role == api.RoleReplica:
		add("source", checkError, "%s 은(는) standby입니다: 원본(primary)을 지정하세요 (이어진 복제는 지원하지 않음)", src.Hostname)
	default:
		n := 0
		if si.Replication != nil {
			n = len(si.Replication.Replicas)
		}
		add("source", checkOK, "%s PostgreSQL %s, standby %d개 (%s)", src.Hostname, evrVersionOf(si.Version), n, src.Env)
	}
	switch {
	case ri == nil || !ri.Managed:
		add("replica", checkError, "%s 의 PostgreSQL을 agent가 관리하지 않습니다 (먼저 설치하세요)", rep.Hostname)
	case !ri.Active:
		add("replica", checkError, "%s 의 PostgreSQL이 멈춰 있습니다", rep.Hostname)
	case ri.Replication != nil && ri.Replication.Role != api.RoleStandalone:
		add("replica", checkError, "%s 은(는) 이미 복제에 들어 있습니다 (%s)", rep.Hostname, ri.Replication.Role)
	case si != nil && pgMajor(ri.Version) != pgMajor(si.Version):
		add("replica", checkError, "원본은 PostgreSQL %s, replica는 %s 입니다: 같은 메이저 버전이어야 합니다", evrVersionOf(si.Version), evrVersionOf(ri.Version))
	default:
		add("replica", checkOK, "%s PostgreSQL %s: 데이터 디렉터리를 옆으로 옮기고 원본을 pg_basebackup으로 복사합니다 (애플리케이션 DB가 있으면 agent가 거절)", rep.Hostname, evrVersionOf(ri.Version))
	}
	for _, a := range []api.Agent{src, rep} {
		if a.Inventory == nil || a.Inventory.JobKey == "" {
			add("job-key", checkError, "%s agent가 job key를 보내지 않았습니다 (dba-agent 업데이트 필요)", a.Hostname)
		}
	}
	for _, name := range pgAgentSecrets {
		if _, err := s.openSecret(ctx, src.ID, name, 0); err != nil {
			add("secret", checkError, "%s 의 %s 을(를) vault에서 열 수 없습니다: %v", src.Hostname, name, err)
		}
	}
	if req.Restart {
		add("listen", checkWarn, "원본의 listen_addresses가 localhost뿐이면 원본을 한 번 재시작합니다 (listen_addresses = '*')")
	} else {
		add("listen", checkOK, "원본의 listen_addresses가 localhost뿐이면 1단계가 아무것도 바꾸지 않고 실패합니다 (--restart로 다시)")
	}
	add("hba", checkOK, "두 서버의 pg_hba.conf에 상대 서버 주소(이름을 풀어 얻은 IP)의 %s replication 접속을 넣습니다", api.ReplUser)
	add("slot", checkOK, "원본에 replication slot %s 을(를) 만듭니다 (max_slot_wal_keep_size가 없으면 20GB로 정함)", pgSlotName(rep.Hostname))
	add("rotate", checkOK, "standby는 원본의 role을 그대로 씁니다: 비밀번호 교체는 원본에서만 하고, 끝나면 컨트롤 서버가 standby에 secret_restore를 만듭니다 (docs/ha.md 6.4)")
	for _, j := range []struct {
		typ string
		a   api.Agent
	}{{policy.JobReplAccount, src}, {policy.JobReplicaStart, rep}} {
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
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (replica 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
}

// pgSlotName mirrors the agent's postgresql.SlotName for the plan's message.
func pgSlotName(host string) string {
	var b strings.Builder
	b.WriteString("dba_")
	for _, r := range strings.ToLower(host) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	if s := b.String(); len(s) > 63 {
		return s[:63]
	}
	return b.String()
}

// createPGReplica makes repl_account on the source and replica_start on the standby after it.
func (s *Server) createPGReplica(w http.ResponseWriter, r *http.Request, o operator, req api.ReplicaRequest, pl api.ReplicaPlan, src, rep api.Agent) {
	ctx := r.Context()
	pw, err := s.replPassword(ctx, src, o.User, api.PGReplSecret)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "replication password: "+err.Error())
		return
	}
	// both sides keep it: either may be the source after a switchover
	if _, err := s.sharedReplPassword(ctx, o.User, api.EnginePostgreSQL, src, rep); err != nil {
		writeErr(w, http.StatusInternalServerError, "replication password: "+err.Error())
		return
	}
	sec := api.RSJoinSecrets{Passwords: map[string]string{}}
	for _, name := range pgAgentSecrets {
		sv, err := s.openSecret(ctx, src.ID, name, 0)
		if err != nil {
			s.secretErr(w, err)
			return
		}
		sec.Passwords[strings.TrimPrefix(name, "postgresql.")] = sv.Value
	}
	secJSON, _ := json.Marshal(sec)
	sealSrc, err1 := jobkey.Seal(src.Inventory.JobKey, []byte(pw))
	sealRep, err2 := jobkey.Seal(rep.Inventory.JobKey, []byte(pw))
	sealSec, err3 := jobkey.Seal(rep.Inventory.JobKey, secJSON)
	for _, err := range []error{err1, err2, err3} {
		if err != nil {
			writeErr(w, http.StatusBadRequest, "job key: "+err.Error())
			return
		}
	}
	port := 5432
	if i := instanceOf(src, api.EnginePostgreSQL); i != nil && i.Port > 0 {
		port = i.Port
	}
	acct, _ := json.Marshal(api.ReplAccountParams{Engine: api.EnginePostgreSQL, Replica: rep.Hostname, Password: sealSrc, Restart: req.Restart})
	start, _ := json.Marshal(api.ReplicaStartParams{Engine: api.EnginePostgreSQL, SourceHost: src.Hostname, SourcePort: port, Password: sealRep, Secrets: sealSec})
	now := s.now()
	jobs := []api.Job{
		{ID: newID("j-", now), Type: policy.JobReplAccount, AgentID: src.ID, Hostname: src.Hostname, Env: src.Env, Params: acct},
		{ID: newID("j-", now), Type: policy.JobReplicaStart, AgentID: rep.ID, Hostname: rep.Hostname, Env: rep.Env, Params: start},
	}
	if !s.createChain(ctx, w, o.User, jobs) {
		return
	}
	s.audit(ctx, o.User, "replica.create", rep.Hostname, rep.Env, map[string]any{"source": src.Hostname, "engine": api.EnginePostgreSQL,
		"restart": req.Restart, "jobs": []string{jobs[0].ID, jobs[1].ID}})
	pl.Jobs = jobs
	for i := range pl.Jobs {
		pl.Jobs[i].Params = nil
	}
	writeJSON(w, http.StatusCreated, pl)
}

// pgSwitchoverChecks checks a PostgreSQL switchover: pri the source, rep its only standby.
func pgSwitchoverChecks(pri, rep api.Agent, add func(name, level, format string, args ...any)) {
	pi, ri := instanceOf(pri, api.EnginePostgreSQL), instanceOf(rep, api.EnginePostgreSQL)
	switch {
	case pi == nil || !pi.Managed || !pi.Active:
		add("primary", checkError, "%s 의 PostgreSQL을 agent가 관리하지 않거나 멈춰 있습니다", pri.Hostname)
	case pi.Replication == nil || pi.Replication.Role != api.RolePrimary:
		add("primary", checkError, "%s 은(는) 원본(primary)이 아닙니다", pri.Hostname)
	case len(pi.Replication.Replicas) != 1:
		add("primary", checkError, "%s 의 standby가 %d개입니다: standby가 하나일 때만 전환합니다", pri.Hostname, len(pi.Replication.Replicas))
	case !strings.Contains(" "+pi.Replication.Replicas[0]+" ", " "+rep.Hostname+" "):
		add("primary", checkError, "%s 의 standby(%s)가 %s 가 아닙니다 (dbactl replica setup으로 만든 standby만 전환합니다)", pri.Hostname, pi.Replication.Replicas[0], rep.Hostname)
	default:
		add("primary", checkOK, "%s: 깨끗이 멈춘 뒤 standby가 마지막 WAL까지 받았는지 확인하고, 새 원본의 standby로 다시 붙습니다", pri.Hostname)
	}
	switch {
	case ri == nil || !ri.Managed || !ri.Active:
		add("replica", checkError, "%s 의 PostgreSQL을 agent가 관리하지 않거나 멈춰 있습니다", rep.Hostname)
	case ri.Replication == nil || ri.Replication.Role != api.RoleReplica:
		add("replica", checkError, "%s 은(는) standby가 아닙니다", rep.Hostname)
	case ri.Replication.Source != addrOf(pri, api.EnginePostgreSQL, 5432):
		add("replica", checkError, "%s 의 source는 %s 입니다 (%s 가 아님)", rep.Hostname, ri.Replication.Source, addrOf(pri, api.EnginePostgreSQL, 5432))
	case ri.Replication.IO != "Yes" || ri.Replication.SQL != "Yes":
		add("replica", checkError, "%s 의 복제가 돌지 않습니다 (WAL 수신 %s, 재생 %s)", rep.Hostname, ri.Replication.IO, ri.Replication.SQL)
	case ri.Replication.LagSeconds > 60:
		add("replica", checkError, "%s 의 지연이 %d초입니다: 60초 이하일 때 전환합니다", rep.Hostname, ri.Replication.LagSeconds)
	default:
		add("replica", checkOK, "%s: 받은 WAL을 다 재생하면 pg_promote()로 새 원본이 됩니다", rep.Hostname)
	}
}

// pgSwitchoverJobs are switchover_demote on pri, switchover_promote on rep and a rejoin
// replica_start on pri; not chained yet.
func (s *Server) pgSwitchoverJobs(pri, rep api.Agent, pw string) ([]api.Job, error) {
	priAddr, repAddr := addrOf(pri, api.EnginePostgreSQL, 5432), addrOf(rep, api.EnginePostgreSQL, 5432)
	sealPri, err1 := jobkey.Seal(pri.Inventory.JobKey, []byte(pw))
	sealRep, err2 := jobkey.Seal(rep.Inventory.JobKey, []byte(pw))
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("job key: %v %v", err1, err2)
	}
	port := 5432
	if i := instanceOf(rep, api.EnginePostgreSQL); i != nil && i.Port > 0 {
		port = i.Port
	}
	demote, _ := json.Marshal(api.SwitchoverParams{Engine: api.EnginePostgreSQL, Peer: repAddr, Password: sealPri})
	promote, _ := json.Marshal(api.SwitchoverParams{Engine: api.EnginePostgreSQL, Peer: priAddr, Password: sealRep})
	start, _ := json.Marshal(api.ReplicaStartParams{Engine: api.EnginePostgreSQL, SourceHost: rep.Hostname, SourcePort: port, Password: sealPri, Rejoin: true})
	now := s.now()
	return []api.Job{
		{ID: newID("j-", now), Type: policy.JobSwitchoverDemote, AgentID: pri.ID, Hostname: pri.Hostname, Env: pri.Env, Params: demote},
		{ID: newID("j-", now), Type: policy.JobSwitchoverPromote, AgentID: rep.ID, Hostname: rep.Hostname, Env: rep.Env, Params: promote},
		{ID: newID("j-", now), Type: policy.JobReplicaStart, AgentID: pri.ID, Hostname: pri.Hostname, Env: pri.Env, Params: start},
	}, nil
}

package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"sort"
	"strings"

	"github.com/bylee5/dbaagent/internal/agent/jobkey"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// handleCreateReplica: POST /v1/replicas (docs/ha.md 6). Three jobs, each waiting for the one
// before it: repl_account on the source, a new-host restore of the source's backup on the
// replica, replica_start on the replica. ?dry_run=1 returns the plan only.
func (s *Server) handleCreateReplica(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.ReplicaRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	if req.Engine == "" {
		req.Engine = api.EngineMySQL
	}
	pl, src, rep, restore := s.replicaPlan(ctx, o, req)
	if r.URL.Query().Get("dry_run") != "" || !pl.OK {
		status := http.StatusOK
		if !pl.OK && r.URL.Query().Get("dry_run") == "" {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, pl)
		return
	}
	if pl.Confirm && req.Confirm != rep.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("a replica on %s (%s) requires --confirm %s", rep.Hostname, rep.Env, rep.Hostname))
		return
	}

	if req.Engine == api.EngineMongoDB {
		s.createMember(w, r, o, pl, src, rep)
		return
	}
	if req.Engine == api.EnginePostgreSQL {
		s.createPGReplica(w, r, o, req, pl, src, rep)
		return
	}

	// the password: the source's vault secret, made once and reused by every replica
	pw, err := s.replPassword(ctx, src, o.User, api.ReplSecret)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "replication password: "+err.Error())
		return
	}
	sealSrc, err := jobkey.Seal(src.Inventory.JobKey, []byte(pw))
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s job key: %v", src.Hostname, err))
		return
	}
	sealRep, err := jobkey.Seal(rep.Inventory.JobKey, []byte(pw))
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s job key: %v", rep.Hostname, err))
		return
	}
	restoreRaw, err := json.Marshal(restore)
	if err == nil {
		restoreRaw, err = s.prepareRestore(ctx, rep.Env, restoreRaw)
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}

	now := s.now()
	acct, _ := json.Marshal(api.ReplAccountParams{Engine: api.EngineMySQL, Replica: rep.Hostname, Password: sealSrc})
	start, _ := json.Marshal(api.ReplicaStartParams{Engine: api.EngineMySQL, SourceHost: src.Hostname,
		SourcePort: instanceOf(src, api.EngineMySQL).Port, SourceUUID: pl.Backup.Manifest.Position.ServerUUID, Password: sealRep})
	jobs := []api.Job{
		{ID: newID("j-", now), Type: policy.JobReplAccount, AgentID: src.ID, Hostname: src.Hostname, Env: src.Env, Params: acct},
		{ID: newID("j-", now), Type: policy.JobRestore, AgentID: rep.ID, Hostname: rep.Hostname, Env: rep.Env, Params: restoreRaw},
		{ID: newID("j-", now), Type: policy.JobReplicaStart, AgentID: rep.ID, Hostname: rep.Hostname, Env: rep.Env, Params: start},
	}
	for i := range jobs {
		jobs[i].State, jobs[i].CreatedBy, jobs[i].CreatedAt = api.JobPending, o.User, now
		if i > 0 {
			jobs[i].After = jobs[i-1].ID
		}
		if err := s.store.CreateJob(ctx, jobs[i]); err != nil {
			// the jobs made before it still run; the ones after it were never made
			s.storeErr(w, fmt.Errorf("job %d of 3: %w", i+1, err))
			return
		}
	}
	s.notify.notify(src.ID)
	s.notify.notify(rep.ID)
	s.audit(ctx, o.User, "replica.create", rep.Hostname, rep.Env, map[string]any{"source": src.Hostname,
		"backup": pl.Backup.ID, "jobs": []string{jobs[0].ID, jobs[1].ID, jobs[2].ID}})
	pl.Jobs = jobs
	for i := range pl.Jobs {
		pl.Jobs[i].Params = nil // the sealed password and the restore's copy are in the jobs
	}
	writeJSON(w, http.StatusCreated, pl)
}

func instanceOf(a api.Agent, engine string) *api.Instance {
	if a.Inventory == nil {
		return nil
	}
	for i := range a.Inventory.Instances {
		if a.Inventory.Instances[i].Engine == engine {
			return &a.Inventory.Instances[i]
		}
	}
	return nil
}

// replicaPlan checks a replica request; with OK it also returns both agents and the restore.
func (s *Server) replicaPlan(ctx context.Context, o operator, req api.ReplicaRequest) (pl api.ReplicaPlan, src, rep api.Agent, restore api.RestoreParams) {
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
	if req.Engine != api.EngineMySQL && req.Engine != api.EngineMongoDB && req.Engine != api.EnginePostgreSQL {
		add("engine", checkError, "replica 만들기는 MySQL, MongoDB(멤버 추가), PostgreSQL(standby)만 됩니다")
		return
	}
	if req.Source == "" || req.Replica == "" || req.Source == req.Replica {
		add("hosts", checkError, "원본(source)과 replica 서버를 서로 다르게 지정하세요")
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
	var ok1, ok2 bool
	if src, ok1 = get("source", req.Source); !ok1 {
		return
	}
	if rep, ok2 = get("replica", req.Replica); !ok2 {
		return
	}
	if src.Env != rep.Env {
		add("env", checkError, "원본(%s)과 replica(%s)의 환경이 다릅니다: 같은 환경 안에서만 복제합니다", src.Env, rep.Env)
		return
	}
	if req.Engine == api.EngineMongoDB {
		s.memberPlan(ctx, o, src, rep, add, okSoFar, &pl)
		return
	}
	if req.Engine == api.EnginePostgreSQL {
		s.pgReplicaPlan(ctx, o, req, src, rep, add, okSoFar, &pl)
		return
	}
	si, ri := instanceOf(src, api.EngineMySQL), instanceOf(rep, api.EngineMySQL)
	switch {
	case si == nil || !si.Managed:
		add("source", checkError, "%s 의 MySQL을 agent가 관리하지 않습니다", src.Hostname)
	case !si.Active:
		add("source", checkError, "%s 의 MySQL이 멈춰 있습니다", src.Hostname)
	case !si.Binlog:
		add("source", checkError, "%s 의 binlog가 꺼져 있습니다 (복제에 필요)", src.Hostname)
	case si.Replication != nil && si.Replication.Role == api.RoleReplica:
		add("source", checkWarn, "%s 은(는) 이미 %s 의 replica입니다: 이어진 복제(cascade)가 됩니다", src.Hostname, si.Replication.Source)
	default:
		add("source", checkOK, "%s MySQL %s (%s)", src.Hostname, evrVersionOf(si.Version), src.Env)
	}
	switch {
	case ri == nil || !ri.Managed:
		add("replica", checkError, "%s 의 MySQL을 agent가 관리하지 않습니다 (먼저 설치하세요)", rep.Hostname)
	case !ri.Active:
		add("replica", checkError, "%s 의 MySQL이 멈춰 있습니다", rep.Hostname)
	case ri.Replication != nil && ri.Replication.Role != api.RoleStandalone:
		add("replica", checkError, "%s 은(는) 이미 복제에 들어 있습니다 (%s)", rep.Hostname, ri.Replication.Role)
	case si != nil && !sameSeriesEVR(ri.Version, evrVersionOf(si.Version)):
		add("replica", checkError, "원본은 MySQL %s, replica는 %s 입니다: 같은 메이저 버전이어야 합니다", evrVersionOf(si.Version), evrVersionOf(ri.Version))
	default:
		add("replica", checkOK, "%s MySQL %s: 데이터를 원본의 DB백업으로 채웁니다 (애플리케이션 스키마가 있으면 agent가 거절)", rep.Hostname, evrVersionOf(ri.Version))
	}
	for _, a := range []api.Agent{src, rep} {
		if a.Inventory == nil || a.Inventory.JobKey == "" {
			add("job-key", checkError, "%s agent가 job key를 보내지 않았습니다 (dba-agent 업데이트 필요)", a.Hostname)
		}
	}
	if !okSoFar() {
		return
	}

	// the backup: the one asked for, or the newest full one of the source
	id := req.BackupID
	if id == "" {
		bs, err := s.store.ListBackups(ctx, store.BackupFilter{Hostname: src.Hostname, Engine: api.EngineMySQL, Status: api.BackupOK})
		if err != nil {
			add("backup", checkError, "%v", err)
			return
		}
		sort.Slice(bs, func(i, j int) bool { return bs[i].Manifest.StartedAt.After(bs[j].Manifest.StartedAt) })
		for _, b := range bs {
			m := b.Manifest
			if m.MethodOf() == api.MethodPhysical || m.Consistent {
				id = b.ID
				break
			}
		}
		if id == "" {
			add("backup", checkError, "%s 에 쓸 수 있는 DB백업이 없습니다 (물리 DB백업 또는 일관성 있는 덤프)", src.Hostname)
			return
		}
	}
	restore = api.RestoreParams{Engine: api.EngineMySQL, Mode: api.RestoreNewHost, BackupID: id}
	rp := s.restorePlan(ctx, o, rep, api.RestorePlanRequest{Hostname: rep.Hostname, Restore: restore})
	for _, c := range rp.Checks {
		if c.Name == "mode" || c.Name == "policy" {
			continue // new-host is the point; the policy is checked below for all three jobs
		}
		pl.Checks = append(pl.Checks, c)
	}
	pl.Backup = rp.Backup
	if rp.Params != nil {
		restore = *rp.Params
		if len(restore.Mask) > 0 {
			add("mask", checkError, "같은 환경 복제에 마스킹 규칙(%s)이 걸립니다: replica는 원본과 같아야 합니다", restore.MaskSet)
		}
	}
	if pl.Backup != nil {
		m := pl.Backup.Manifest
		if m.Hostname != src.Hostname {
			add("backup", checkError, "DB백업 %s 은(는) %s 의 것입니다 (원본은 %s)", m.BackupID, m.Hostname, src.Hostname)
		}
		if m.MethodOf() != api.MethodPhysical && !m.Consistent {
			add("backup", checkError, "일관성 없는 덤프로는 replica를 만들 수 없습니다")
		}
		add("binlog", checkWarn, "원본에 DB백업 시점(%s) 이후의 binlog가 남아 있어야 합니다: 지워졌으면 복제 시작이 실패합니다",
			m.FinishedAt.In(kstZone).Format("2006-01-02 15:04"))
	}

	// who may run it: the strictest of the three jobs
	for _, j := range []struct {
		typ string
		a   api.Agent
		raw any
	}{{policy.JobReplAccount, src, nil}, {policy.JobRestore, rep, restore}, {policy.JobReplicaStart, rep, nil}} {
		raw, _ := json.Marshal(j.raw)
		if j.raw == nil {
			raw = nil
		}
		need, err := policy.ForJob(j.typ, j.a.Env, raw)
		if err != nil {
			add("policy", checkError, "%v", err)
			continue
		}
		if policy.Allows(need.MinRole, pl.Role) || pl.Role == "" {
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
	return
}

// replPassword is the source's replication password: its vault secret name, or a new one.
func (s *Server) replPassword(ctx context.Context, src api.Agent, by, name string) (string, error) {
	sv, err := s.openSecret(ctx, src.ID, name, 0)
	if err == nil {
		return sv.Value, nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"
	b := make([]byte, 32)
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(letters))))
		if err != nil {
			return "", err
		}
		b[i] = letters[n.Int64()]
	}
	pw := string(b)
	v, err := s.putSecret(ctx, src.ID, name, by, pw)
	if err != nil {
		return "", err
	}
	s.audit(ctx, by, "secret.create", src.Hostname+"/"+name, src.Env, map[string]int{"version": v})
	return pw, nil
}

// memberPlan checks a MongoDB member add: src is the primary, rep the new member.
func (s *Server) memberPlan(ctx context.Context, o operator, src, rep api.Agent, add func(name, level, format string, args ...any), okSoFar func() bool, pl *api.ReplicaPlan) {
	si, ri := instanceOf(src, api.EngineMongoDB), instanceOf(rep, api.EngineMongoDB)
	n := 1
	switch {
	case si == nil || !si.Managed:
		add("source", checkError, "%s 의 MongoDB를 agent가 관리하지 않습니다", src.Hostname)
	case !si.Active:
		add("source", checkError, "%s 의 MongoDB가 멈춰 있습니다", src.Hostname)
	case si.Replication == nil:
		add("source", checkError, "%s 의 replica set 상태를 읽지 못했습니다", src.Hostname)
	case si.Replication.Role != api.RolePrimary && si.Replication.Role != api.RoleStandalone:
		add("source", checkError, "%s 은(는) PRIMARY가 아닙니다 (%s): PRIMARY 서버를 원본으로 지정하세요", src.Hostname, si.Replication.Role)
	default:
		n = max(len(si.Replication.Members), 1)
		add("source", checkOK, "%s MongoDB %s, replica set %s 멤버 %d개 (%s)", src.Hostname, evrVersionOf(si.Version), si.Replication.SetName, n, src.Env)
	}
	switch {
	case ri == nil || !ri.Managed:
		add("replica", checkError, "%s 의 MongoDB를 agent가 관리하지 않습니다 (먼저 설치하세요)", rep.Hostname)
	case !ri.Active:
		add("replica", checkError, "%s 의 MongoDB가 멈춰 있습니다", rep.Hostname)
	case ri.Replication != nil && ri.Replication.Role != api.RoleStandalone:
		add("replica", checkError, "%s 은(는) 이미 멤버가 여럿인 replica set에 있습니다 (%s)", rep.Hostname, ri.Replication.Role)
	case si != nil && !sameSeriesEVR(ri.Version, evrVersionOf(si.Version)):
		add("replica", checkError, "원본은 MongoDB %s, 새 멤버는 %s 입니다: 같은 메이저 버전이어야 합니다", evrVersionOf(si.Version), evrVersionOf(ri.Version))
	default:
		add("replica", checkOK, "%s MongoDB %s: 데이터 디렉터리를 옆으로 옮기고 비운 뒤 initial sync로 채웁니다 (애플리케이션 DB가 있으면 agent가 거절)", rep.Hostname, evrVersionOf(ri.Version))
	}
	for _, a := range []api.Agent{src, rep} {
		if a.Inventory == nil || a.Inventory.JobKey == "" {
			add("job-key", checkError, "%s agent가 job key를 보내지 않았습니다 (dba-agent 업데이트 필요)", a.Hostname)
		}
	}
	for _, name := range memberSecrets {
		if _, err := s.openSecret(ctx, src.ID, name, 0); err != nil {
			add("secret", checkError, "%s 의 %s 을(를) vault에서 열 수 없습니다: %v", src.Hostname, name, err)
		}
	}
	if (n+1)%2 == 0 {
		add("votes", checkWarn, "멤버가 %d개가 됩니다: 투표 멤버가 짝수가 되지 않도록 새 멤버는 동기화 뒤에도 투표 없이(priority 0) 두고, 다음 멤버를 더할 때 함께 올립니다", n+1)
	} else {
		add("votes", checkOK, "동기화가 끝나면 새 멤버에 투표권과 priority 1을 줍니다 (투표 멤버 %d개)", n+1)
	}
	for _, j := range []struct {
		typ string
		a   api.Agent
	}{{policy.JobRSJoin, rep}, {policy.JobRSMemberAdd, src}} {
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
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (새 멤버 호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
}

// memberSecrets are the primary's vault secrets a new member takes (keyFile, agent accounts).
var memberSecrets = []string{"mongodb.keyfile", "mongodb.dba_admin", "mongodb.dba_backup", "mongodb.dba_exporter"}

// createMember makes rs_join on the new member and rs_member_add on the primary after it.
func (s *Server) createMember(w http.ResponseWriter, r *http.Request, o operator, pl api.ReplicaPlan, src, rep api.Agent) {
	ctx := r.Context()
	sec := api.RSJoinSecrets{Passwords: map[string]string{}}
	for _, name := range memberSecrets {
		sv, err := s.openSecret(ctx, src.ID, name, 0)
		if err != nil {
			s.secretErr(w, err)
			return
		}
		if name == "mongodb.keyfile" {
			sec.KeyFile = sv.Value
		} else {
			sec.Passwords[strings.TrimPrefix(name, "mongodb.")] = sv.Value
		}
	}
	b, _ := json.Marshal(sec)
	sealed, err := jobkey.Seal(rep.Inventory.JobKey, b)
	if err != nil {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("%s job key: %v", rep.Hostname, err))
		return
	}
	si, ri := instanceOf(src, api.EngineMongoDB), instanceOf(rep, api.EngineMongoDB)
	port := func(i *api.Instance) int {
		if i.Port > 0 {
			return i.Port
		}
		return 27017
	}
	set := si.Replication.SetName
	if set == "" {
		set = "rs0"
	}
	member := fmt.Sprintf("%s:%d", rep.Hostname, port(ri))
	join, _ := json.Marshal(api.RSJoinParams{Engine: api.EngineMongoDB, Primary: fmt.Sprintf("%s:%d", src.Hostname, port(si)), SetName: set, Secrets: sealed})
	addp, _ := json.Marshal(api.RSMemberAddParams{Engine: api.EngineMongoDB, Member: member})
	now := s.now()
	jobs := []api.Job{
		{ID: newID("j-", now), Type: policy.JobRSJoin, AgentID: rep.ID, Hostname: rep.Hostname, Env: rep.Env, Params: join},
		{ID: newID("j-", now), Type: policy.JobRSMemberAdd, AgentID: src.ID, Hostname: src.Hostname, Env: src.Env, Params: addp},
	}
	for i := range jobs {
		jobs[i].State, jobs[i].CreatedBy, jobs[i].CreatedAt = api.JobPending, o.User, now
		if i > 0 {
			jobs[i].After = jobs[i-1].ID
		}
		if err := s.store.CreateJob(ctx, jobs[i]); err != nil {
			s.storeErr(w, fmt.Errorf("job %d of 2: %w", i+1, err))
			return
		}
	}
	s.notify.notify(rep.ID)
	s.notify.notify(src.ID)
	s.audit(ctx, o.User, "replica.member_add", rep.Hostname, rep.Env, map[string]any{"primary": src.Hostname,
		"member": member, "jobs": []string{jobs[0].ID, jobs[1].ID}})
	pl.Jobs = jobs
	for i := range pl.Jobs {
		pl.Jobs[i].Params = nil
	}
	writeJSON(w, http.StatusCreated, pl)
}

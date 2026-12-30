package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/change"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// Server changes (docs/server-edit.md): the actions chosen for the programs of one server,
// run as one job per step, now or in the server's maintenance window.

// maintWindow returns the agent's maintenance window, or the controller default.
func (s *Server) maintWindow(a api.Agent) change.Window {
	if w, err := change.ParseWindow(a.MaintWindow); err == nil {
		return w
	}
	w, err := change.ParseWindow(s.cfg.Maintenance.Default)
	if err != nil {
		w, _ = change.ParseWindow(change.DefaultWindow)
	}
	return w
}

// lastBackups returns the end of the newest successful backup of each engine on the host.
func (s *Server) lastBackups(ctx context.Context, a api.Agent) (map[string]time.Time, error) {
	bs, err := s.store.ListBackups(ctx, store.BackupFilter{Hostname: a.Hostname, Env: a.Env, Status: api.BackupOK})
	if err != nil {
		return nil, err
	}
	out := map[string]time.Time{}
	for _, b := range bs {
		if b.Manifest.FinishedAt.After(out[b.Manifest.Engine]) {
			out[b.Manifest.Engine] = b.Manifest.FinishedAt
		}
	}
	return out, nil
}

// planChange plans req for agent a at now (docs/server-edit.md 4).
func (s *Server) planChange(ctx context.Context, a api.Agent, req api.ChangeRequest, now time.Time) (api.ChangePlan, error) {
	w := s.maintWindow(a)
	p := api.ChangePlan{Hostname: a.Hostname, Env: a.Env, When: req.When, Window: w.String()}
	switch req.When {
	case api.ChangeNow:
		p.NotBefore, p.NotAfter = now, now.Add(change.ImmediateWindow)
	case api.ChangeMaintenance:
		slot := w.Next(now, kstZone)
		p.NotBefore, p.NotAfter, p.InWindow = slot.Start, slot.End, slot.Now
	default:
		return p, fmt.Errorf("when must be %s or %s", api.ChangeNow, api.ChangeMaintenance)
	}
	backups, err := s.lastBackups(ctx, a)
	if err != nil {
		return p, err
	}
	p.Steps, p.Blocks = change.Plan(change.Host{Agent: a, LastBackup: backups, Now: now}, req.Items)
	if req.ConfBackup && len(p.Steps) > 0 {
		// the files as they are before the change, kept until deleted (docs/conf-backup-redesign.md 4.2)
		steps := []api.PlanStep{{Step: 1, Program: "파일백업", Action: api.ActionConfBackup, Type: policy.JobConfBackup,
			Impact: "설정 파일을 수동 파일백업으로 남김"}}
		for _, st := range p.Steps {
			st.Step++
			steps = append(steps, st)
		}
		p.Steps = steps
	}
	p.Blocks = append(p.Blocks, s.datadogBlocks(ctx, req.Items)...)
	if !req.DBBackup {
		for _, st := range p.Steps {
			if st.Type == policy.JobMajorUpgrade && st.Program == api.EnginePostgreSQL {
				// pg_upgrade --link: once the new server starts only a backup brings the old major back
				p.Blocks = append(p.Blocks, "PostgreSQL 메이저 업그레이드는 변경 전 DB백업이 필요합니다(--db-backup, 화면의 '변경 전 DB백업'). 새 서버가 뜬 뒤에는 과거 클러스터로 돌아갈 수 없습니다")
				break
			}
		}
	}
	if req.DBBackup {
		steps, block := s.dbBackupSteps(ctx, a, p.Steps)
		p.Steps = steps
		if block != "" {
			p.Blocks = append(p.Blocks, block)
		}
	}
	for _, st := range p.Steps {
		if !p.NotAfter.Add(-time.Duration(st.MinLeftMinutes) * time.Minute).After(p.NotBefore) {
			p.Blocks = append(p.Blocks, fmt.Sprintf("%d단계 %s: 시작에 %d분이 남아 있어야 하는데 시간이 모자랍니다",
				st.Step, st.Program, st.MinLeftMinutes))
		}
	}
	if len(p.Steps) > 0 {
		p.MinRole, p.NeedConfirm, err = change.Requirement(p.Steps, a.Env)
		if err != nil {
			p.Blocks = append(p.Blocks, err.Error())
		}
	}
	p.Command = change.Command(a.Hostname, req.When, req.Items)
	if !req.ConfBackup {
		p.Command += " --no-conf-backup"
	}
	if req.DBBackup {
		p.Command += " --db-backup"
	}
	return p, nil
}

func (s *Server) handleCreateChange(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.ChangeRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "no agent registered for host "+req.Hostname)
			return
		}
		s.storeErr(w, err)
		return
	}
	if !o.can(a.Env, api.RoleViewer) {
		writeErr(w, http.StatusForbidden, "no role in "+string(a.Env))
		return
	}
	now := s.now()
	p, err := s.planChange(ctx, a, req, now)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if r.URL.Query().Get("dry_run") != "" {
		writeJSON(w, http.StatusOK, p)
		return
	}
	if len(p.Blocks) > 0 {
		writeErr(w, http.StatusBadRequest, strings.Join(p.Blocks, "; "))
		return
	}
	if !o.can(a.Env, p.MinRole) {
		writeErr(w, http.StatusForbidden, fmt.Sprintf("%s role required in %s for this change", p.MinRole, a.Env))
		return
	}
	if p.NeedConfirm && req.Confirm != a.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("this change on %s (%s) requires --confirm %s", a.Hostname, a.Env, a.Hostname))
		return
	}
	c, err := s.createChange(ctx, a, req, p, o.User, now)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

// dbBackupNote is the note of a change's DB backup; createChange puts the change ID in front.
const dbBackupNote = "변경 전 DB백업"

// dbBackupSteps puts a manual DB backup in front of each engine update or major upgrade, after
// the file backup (docs/major-upgrade.md 6.2). The backup uses the engine's backup policy
// (method, storage); a failed backup cancels the steps after it.
func (s *Server) dbBackupSteps(ctx context.Context, a api.Agent, steps []api.PlanStep) ([]api.PlanStep, string) {
	var out []api.PlanStep
	seen := map[string]bool{}
	for _, st := range steps {
		eng := st.Program
		if (st.Type == policy.JobUpdate || st.Type == policy.JobMajorUpgrade) && api.BackupEngine(eng) && !seen[eng] {
			seen[eng] = true
			raw, _ := json.Marshal(api.BackupParams{Engine: eng, Kind: "manual", Note: dbBackupNote})
			params, err := s.prepareParams(ctx, policy.JobBackup, a.Env, s.withBackupPolicy(ctx, a, eng, raw))
			if err == nil {
				params, err = s.prepareStorageParams(ctx, policy.JobBackup, a, params)
			}
			if err != nil {
				return steps, "변경 전 DB백업(" + eng + "): " + err.Error()
			}
			out = append(out, api.PlanStep{Program: "DB백업", Action: api.ActionDBBackup, Type: policy.JobBackup,
				Params: params, Impact: eng + " 수동 DB백업(지울 때까지 보관). 실패하면 뒤 단계는 취소"})
		}
		out = append(out, st)
	}
	if len(seen) == 0 {
		return steps, "변경 전 DB백업은 엔진 업그레이드·메이저 업그레이드가 있는 변경에만 씁니다"
	}
	for i := range out {
		out[i].Step = i + 1
	}
	return out, ""
}

// withBackupPolicy takes the method and storage of the engine's backup policy, so the backup
// before a change is like the automatic ones.
func (s *Server) withBackupPolicy(ctx context.Context, a api.Agent, engine string, params json.RawMessage) json.RawMessage {
	pol, err := s.store.GetBackupPolicy(ctx, a.Env, a.Hostname, engine)
	if err != nil {
		return params
	}
	var p api.BackupParams
	if json.Unmarshal(params, &p) != nil {
		return params
	}
	if pol.Method != "" && p.Method == "" {
		p.Method = pol.Method
	}
	if p.Location == "" {
		p.Location, p.Storage, p.LocalPath = pol.Location, pol.Storage, pol.LocalPath
	}
	b, err := json.Marshal(p)
	if err != nil {
		return params
	}
	return b
}

// createChange stores the planned change p of a with one job per step, for user.
func (s *Server) createChange(ctx context.Context, a api.Agent, req api.ChangeRequest, p api.ChangePlan, user string, now time.Time) (api.Change, error) {
	c := api.Change{ID: newID("c-", now), AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, CreatedBy: user,
		CreatedAt: now, When: req.When, NotBefore: p.NotBefore, NotAfter: p.NotAfter, State: api.ChangePending,
		Items: req.Items, Steps: p.Steps}
	var jobs []api.Job
	var set *api.ConfSet
	for i, st := range p.Steps {
		nb := p.NotBefore
		na := p.NotAfter.Add(-time.Duration(st.MinLeftMinutes) * time.Minute)
		j := api.Job{ID: newID("j-", now), Type: st.Type, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env,
			Params: st.Params, State: api.JobPending, CreatedBy: user, CreatedAt: now, NotBefore: &nb, NotAfter: &na,
			ChangeID: c.ID, Step: st.Step}
		if st.Type == policy.JobBackup {
			var bp api.BackupParams
			if json.Unmarshal(st.Params, &bp) == nil && bp.Note == dbBackupNote {
				bp.Note = c.ID + ": " + dbBackupNote
				j.Params, _ = json.Marshal(bp)
				c.Steps[i].Params = j.Params
			}
		}
		if st.Type == policy.JobConfBackup && set == nil {
			// the step's manual file backup: "<change id>: what the change does"
			set = &api.ConfSet{ID: newID("cb-", now), Env: a.Env, Hostname: a.Hostname, Note: c.ID + ": " + confNoteOf(p.Steps),
				JobID: j.ID, CreatedBy: user, CreatedAt: now}
			j.Params, _ = json.Marshal(api.ConfBackupParams{SetID: set.ID, Note: set.Note, Change: c.ID})
			c.Steps[i].Params = j.Params
		}
		jobs = append(jobs, j)
	}
	if set != nil {
		if err := s.store.CreateConfSet(ctx, *set); err != nil {
			return c, err
		}
	}
	if err := s.store.CreateChange(ctx, c, jobs); err != nil {
		if set != nil {
			_ = s.store.MarkConfSetDeleted(ctx, set.ID, user, now) // no job: no copies will come
		}
		return c, err
	}
	s.notify.notify(a.ID)
	s.audit(ctx, user, "change.create", c.ID, a.Env, map[string]any{
		"host": a.Hostname, "when": c.When, "not_before": c.NotBefore, "items": c.Items, "steps": len(c.Steps)})
	return s.store.GetChange(ctx, c.ID)
}

func (s *Server) handleListChanges(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	q := r.URL.Query()
	f := store.ChangeFilter{Active: q.Get("active") != ""}
	if n, err := strconv.Atoi(q.Get("limit")); err == nil {
		f.Limit = n
	}
	if h := q.Get("host"); h != "" {
		a, err := s.store.GetAgentByHostname(r.Context(), h)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		f.AgentID = a.ID
	}
	cs, err := s.store.ListChanges(r.Context(), f)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.Change{}
	for _, c := range cs {
		if o.can(c.Env, api.RoleViewer) {
			out = append(out, c)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetChange(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	c, err := s.store.GetChange(r.Context(), r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if !o.can(c.Env, api.RoleViewer) {
		writeErr(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleCancelChange(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	c, err := s.store.GetChange(ctx, r.PathValue("id"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if !o.can(c.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, "operator role required in "+string(c.Env))
		return
	}
	if api.ChangeDone(c.State) {
		writeErr(w, http.StatusConflict, "change is "+c.State)
		return
	}
	c, n, err := s.store.StopChange(ctx, c.ID, api.ChangeCanceled, "canceled by "+o.User, s.now())
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "change.cancel", c.ID, c.Env, map[string]any{"host": c.Hostname, "canceled_jobs": n})
	if c.RolloutID != "" {
		s.settleRollout(ctx, c.RolloutID)
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleSetMaintenance(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.MaintenanceRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	a, err := s.store.GetAgentByHostname(ctx, r.PathValue("host"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if !o.can(a.Env, api.RoleOperator) {
		writeErr(w, http.StatusForbidden, "operator role required in "+string(a.Env))
		return
	}
	win := strings.TrimSpace(req.Window)
	if win != "" {
		pw, err := change.ParseWindow(win)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		win = pw.String()
	}
	if err := s.store.SetMaintWindow(ctx, a.ID, win); err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(ctx, o.User, "agent.maintenance", a.ID, a.Env, map[string]string{"host": a.Hostname, "from": a.MaintWindow, "to": win})
	a.MaintWindow = win
	writeJSON(w, http.StatusOK, map[string]string{"hostname": a.Hostname, "window": s.maintWindow(a).String(), "set": win})
}

// settleChange brings a change in line with its jobs after one of them changed, and reports
// the end of a change once. Errors are logged: the caller's own work was stored.
func (s *Server) settleChange(ctx context.Context, id string) {
	before, err := s.store.GetChange(ctx, id)
	if err != nil || api.ChangeDone(before.State) {
		return
	}
	c, n, err := s.store.SettleChange(ctx, id, s.now())
	if err != nil {
		s.log.Error("settling change", "change", id, "err", err)
		return
	}
	if !api.ChangeDone(c.State) {
		return
	}
	s.log.Info("change done", "change", id, "host", c.Hostname, "state", c.State, "canceled", n, "msg", c.Message)
	s.audit(ctx, "controller", "change."+c.State, c.ID, c.Env, map[string]any{"host": c.Hostname, "message": c.Message, "canceled_jobs": n})
	if c.State != api.ChangeSucceeded {
		s.alertHostAbout(c.Env, c.Hostname, c.ID, notify.Warning, kChangeFailed, "배포가 끝나지 못했습니다.\n서버: %s\n배포: %s (결과 %s)\n내용: %s", c.Hostname, c.ID, c.State, c.Message)
	}
	if c.State == api.ChangeFailed && c.CreatedBy == autoUser {
		s.haltAutoUpgrade(ctx, c)
	}
	if c.RolloutID != "" {
		s.settleRollout(ctx, c.RolloutID)
	}
}

// settleActiveChanges settles every unfinished change; the monitor calls it, so steps that
// expired when an agent polled end their change too.
func (s *Server) settleActiveChanges(ctx context.Context) {
	cs, err := s.store.ListChanges(ctx, store.ChangeFilter{Active: true})
	if err != nil {
		if ctx.Err() == nil {
			s.log.Error("monitor: listing changes", "err", err)
		}
		return
	}
	for _, c := range cs {
		s.settleChange(ctx, c.ID)
	}
}

// changeDenied checks, before a step is handed out, that the change's creator still has the
// role the step needs (like schedules, DESIGN 5.3). It returns the reason when not.
func (s *Server) changeDenied(ctx context.Context, j api.Job) string {
	c, err := s.store.GetChange(ctx, j.ChangeID)
	if err != nil {
		return "reading change " + j.ChangeID + ": " + err.Error()
	}
	if c.CreatedBy == autoUser {
		return "" // the automatic upgrade: whoever turned it on had the role (docs/server-maintenance.md 7)
	}
	need, err := policy.ForJob(j.Type, j.Env, j.Params)
	if err != nil {
		return err.Error()
	}
	roles, err := s.store.ListUserRoles(ctx, c.CreatedBy)
	if err != nil {
		return "reading roles of " + c.CreatedBy + ": " + err.Error()
	}
	if !policy.Allows(policy.RoleIn(roles, j.Env), need.MinRole) {
		return fmt.Sprintf("%s no longer has %s in %s", c.CreatedBy, need.MinRole, j.Env)
	}
	return ""
}

// denyChangeStep cancels a claimed step whose creator lost the role and ends the change.
func (s *Server) denyChangeStep(ctx context.Context, j api.Job, reason string) {
	now := s.now()
	if _, err := s.store.UpdateJob(ctx, j.ID, store.JobUpdate{From: j.State, To: api.JobCanceled, Message: "denied: " + reason, Time: now}); err != nil {
		s.log.Error("denying change step", "job", j.ID, "err", err)
	}
	c, _, err := s.store.StopChange(ctx, j.ChangeID, api.ChangeDenied, "denied: "+reason, now)
	if err != nil {
		s.log.Error("denying change", "change", j.ChangeID, "err", err)
		return
	}
	s.audit(ctx, "controller", "change.denied", c.ID, c.Env, map[string]any{"host": c.Hostname, "reason": reason})
	s.alertAbout(c.Env, c.Hostname, notify.Warning, kChangeDenied, "배포를 거부했습니다.\n서버: %s\n배포: %s\n이유: %s", c.Hostname, c.ID, reason)
	if c.RolloutID != "" {
		s.settleRollout(ctx, c.RolloutID)
	}
}

// confNoteOf says what a change does, for the note of its file backup: "mysql 업그레이드 8.4.4, node_exporter 설치".
func confNoteOf(steps []api.PlanStep) string {
	var parts []string
	for _, st := range steps {
		if st.Type == policy.JobConfBackup {
			continue
		}
		p := st.Program + " " + change.ActionKo(st.Action)
		if st.To != "" {
			p += " " + st.To
		}
		parts = append(parts, p)
	}
	out := strings.Join(parts, ", ")
	if r := []rune(out); len(r) > 400 {
		out = string(r[:400]) + "…"
	}
	return out
}

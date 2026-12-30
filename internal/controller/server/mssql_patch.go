package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// SQL Server patches (docs/mssql-patch.md 5): POST /v1/mssql/patches plans and creates
// mssql_patch, after a backup job when backup_before asks for one.

const mssqlPatchNote = "mssql_patch 적용 전"

// mssqlPatchPlan checks the request against the server's inventory and builds the jobs.
func (s *Server) mssqlPatchPlan(ctx context.Context, o operator, req *api.MSSQLPatchRequest) (api.MSSQLPatchPlan, api.Agent, []api.Job) {
	pl := api.MSSQLPatchPlan{OK: true}
	add := func(name, level, format string, args ...any) {
		pl.Checks = append(pl.Checks, api.RestoreCheck{Name: name, Level: level, Message: fmt.Sprintf(format, args...)})
		if level == checkError {
			pl.OK = false
		}
	}
	if req.BackupBefore == "" {
		req.BackupBefore = api.PatchBackupNone
	}
	if req.Reboot == "" {
		req.Reboot = api.PatchRebootNotify
	}
	if req.At == "" {
		req.At = "now"
	}
	req.KB = strings.ToUpper(strings.TrimSpace(req.KB))
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil {
		add("host", checkError, "%s: %v", req.Hostname, err)
		return pl, a, nil
	}
	switch {
	case !api.ValidKB(req.KB):
		add("kb", checkError, "KB 번호가 아닙니다: %q", req.KB)
	case req.BackupBefore != api.PatchBackupNone && req.BackupBefore != api.PatchBackupSystem && req.BackupBefore != api.PatchBackupAll:
		add("backup", checkError, "backup_before는 none, system, all 중 하나입니다")
	case req.Reboot != api.PatchRebootNotify && req.Reboot != api.PatchRebootAuto:
		add("reboot", checkError, "reboot는 notify 또는 auto입니다")
	case req.At != "now" && req.At != "maintenance":
		add("at", checkError, "at은 now 또는 maintenance입니다")
	}
	in := instanceOf(a, api.EngineMSSQL)
	switch {
	case in == nil:
		add("instance", checkError, "%s 에 SQL Server가 없습니다", a.Hostname)
		return pl, a, nil
	case !in.Managed:
		add("instance", checkError, "%s 의 SQL Server를 agent가 관리하지 않습니다 (mssql_adopt 먼저)", a.Hostname)
	case !in.Active:
		add("instance", checkError, "%s 의 SQL Server가 멈춰 있습니다", a.Hostname)
	case in.Build == "":
		add("instance", checkError, "%s 의 SQL Server 빌드를 모릅니다 (agent 업데이트 필요)", a.Hostname)
	default:
		add("instance", checkOK, "%s %s, %s 경로 (%s)", in.Name, in.Build, in.Branch, orStr(in.UpdateLevel, "RTM"))
	}
	pl.From = in.Build
	if in.Build != "" && api.ValidKB(req.KB) {
		pt := api.FindMSSQLPatch(in.Patches, req.KB)
		switch {
		case pt == nil:
			fits := make([]string, 0, len(in.Patches))
			for _, p := range in.Patches {
				fits = append(fits, p.KB+" "+p.Level)
			}
			add("patch", checkError, "%s 는 %s 에 맞는 패치 목록(저장소 %s, %s 기준)에 없습니다. 맞는 것: %s", req.KB, in.Build,
				api.MSSQLPatchRepo(api.BuildMajor(in.Build)), in.PatchesAt.In(kstZone).Format("2006-01-02 15:04"), orStr(strings.Join(fits, ", "), "없음"))
		default:
			pl.Patch = pt
			sec := map[bool]string{true: ", 보안 패치", false: ""}[pt.Security()]
			add("patch", checkOK, "%s %s → %s (%s%s, 공개 %s)", pt.KB, in.Build, pt.Build, pt.Level, sec, pt.Released)
			if pt.ChangesBranch(in.Build) {
				if req.AllowBranchChange {
					add("branch", checkWarn, "%s 경로에서 %s 경로로 바뀝니다: 되돌릴 수 없습니다 (GDR 보안 패치를 더 받을 수 없음)", in.Branch, pt.Branch())
				} else {
					add("branch", checkError, "%s 경로에서 %s 경로로 바뀝니다: --allow-branch-change(관리자)가 필요합니다", in.Branch, pt.Branch())
				}
			}
		}
	}
	if a.Inventory != nil && a.Inventory.RebootPending {
		add("reboot", checkError, "Windows가 재부팅을 기다립니다 (%s): 먼저 재부팅하세요", strings.Join(a.Inventory.RebootReasons, ", "))
	}
	switch req.BackupBefore {
	case api.PatchBackupNone:
		if last := s.lastFullMSSQLBackup(ctx, a); last == nil {
			add("backup", checkWarn, "적용 전 DB백업 없음, 지금까지 성공한 DB백업도 없습니다 (prod는 --backup system 이상 권장)")
		} else if age := s.now().Sub(last.Manifest.FinishedAt); age > 24*time.Hour {
			add("backup", checkWarn, "적용 전 DB백업 없음, 마지막 DB백업이 %d시간 전입니다 (prod는 --backup system 이상 권장)", int(age.Hours()))
		} else {
			add("backup", checkOK, "적용 전 DB백업 없음 (마지막 DB백업 %s)", last.Manifest.FinishedAt.In(kstZone).Format("01-02 15:04"))
		}
	case api.PatchBackupSystem:
		add("backup", checkOK, "적용 전 master·model·msdb를 COPY_ONLY로 DB백업 (백업정책의 저장 위치)")
	case api.PatchBackupAll:
		add("backup", checkOK, "적용 전 모든 DB를 COPY_ONLY로 DB백업 (백업정책의 저장 위치)")
	}
	if req.Reboot == api.PatchRebootAuto {
		add("restart", checkWarn, "재부팅이 필요하면 agent가 60초 뒤 Windows를 다시 시작합니다")
	} else {
		add("restart", checkOK, "재부팅이 필요하면 Job은 성공 + 재부팅 필요로 끝나고 알림이 갑니다")
	}
	add("app", checkWarn, "설치 프로그램이 SQL Server를 멈췄다 다시 띄웁니다 (보통 몇 분). 실패해도 자동으로 되돌리지 않습니다")

	// the jobs, and the role the highest of them needs
	params, _ := json.Marshal(req.MSSQLPatchParams)
	patchJob := api.Job{ID: newID("j-", s.now()), Type: policy.JobMSSQLPatch, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, Params: params}
	jobs := []api.Job{patchJob}
	if req.BackupBefore != api.PatchBackupNone {
		bp := api.BackupParams{Engine: api.EngineMSSQL, Kind: "manual", Note: mssqlPatchNote + " " + req.KB}
		if req.BackupBefore == api.PatchBackupSystem {
			bp.Databases = api.MSSQLSystemDBs
		}
		raw, _ := json.Marshal(bp)
		raw, err := s.prepareParams(ctx, policy.JobBackup, a.Env, s.withBackupPolicy(ctx, a, api.EngineMSSQL, raw))
		if err == nil {
			raw, err = s.prepareStorageParams(ctx, policy.JobBackup, a, raw)
		}
		if err != nil {
			add("backup", checkError, "적용 전 DB백업: %v", err)
		}
		bj := api.Job{ID: newID("j-", s.now().Add(-time.Microsecond)), Type: policy.JobBackup, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, Params: raw}
		jobs = []api.Job{bj, patchJob}
	}
	if req.At == "maintenance" {
		slot := s.maintWindow(a).Next(s.now(), kstZone)
		start, end := slot.Start, slot.End
		if slot.Now {
			start = s.now()
		}
		for i := range jobs {
			jobs[i].NotBefore, jobs[i].NotAfter = &start, &end
		}
		pl.Start = &start
		add("at", checkOK, "유지관리 시간 %s ~ %s 에 시작", start.In(kstZone).Format("01-02 15:04"), end.In(kstZone).Format("15:04"))
	}
	for _, j := range jobs {
		need, err := policy.ForJob(j.Type, a.Env, j.Params)
		if err != nil {
			add("policy", checkError, "%v", err)
			continue
		}
		if need.MinRole.Rank() > pl.Role.Rank() {
			pl.Role = need.MinRole
		}
		pl.Confirm = pl.Confirm || need.NeedConfirm
	}
	if pl.Role != "" {
		if !o.can(a.Env, pl.Role) {
			add("policy", checkError, "%s 에서 %s 권한이 필요합니다", a.Env, pl.Role)
		} else {
			add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (호스트 이름 확인 필요)", false: ""}[pl.Confirm])
		}
	}
	return pl, a, jobs
}

func orStr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// lastFullMSSQLBackup is the newest successful SQL Server backup of the host.
func (s *Server) lastFullMSSQLBackup(ctx context.Context, a api.Agent) *api.Backup {
	bs, err := s.store.ListBackups(ctx, store.BackupFilter{Hostname: a.Hostname, Engine: api.EngineMSSQL, Status: string(api.BackupOK), Limit: 1})
	if err != nil || len(bs) == 0 {
		return nil
	}
	return &bs[0]
}

// handleMSSQLPatch: POST /v1/mssql/patches (?dry_run=1: the plan only).
func (s *Server) handleMSSQLPatch(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.MSSQLPatchRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	pl, a, jobs := s.mssqlPatchPlan(ctx, o, &req)
	if r.URL.Query().Get("dry_run") != "" {
		writeJSON(w, http.StatusOK, pl)
		return
	}
	if !pl.OK {
		writeJSON(w, http.StatusBadRequest, pl)
		return
	}
	if pl.Confirm && req.Confirm != a.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("mssql_patch on %s (%s) requires --confirm %s", a.Hostname, a.Env, a.Hostname))
		return
	}
	if !s.createChain(ctx, w, o.User, jobs) {
		return
	}
	ids := make([]string, len(jobs))
	for i, j := range jobs {
		ids[i] = j.ID
	}
	s.audit(ctx, o.User, "mssql.patch", a.Hostname, a.Env, map[string]any{"kb": req.KB, "from": pl.From, "to": pl.Patch.Build,
		"backup_before": req.BackupBefore, "reboot": req.Reboot, "allow_branch_change": req.AllowBranchChange, "at": req.At, "jobs": ids})
	pl.Jobs = jobs
	writeJSON(w, http.StatusCreated, pl)
}

// mssqlPatchEnded tells about a finished patch: a restart that is still needed, or the
// restart the job made (docs/mssql-patch.md 4.3 REBOOT). Failures go out as any job's.
func (s *Server) mssqlPatchEnded(ctx context.Context, j api.Job) {
	if j.Type != policy.JobMSSQLPatch || j.State != api.JobSucceeded {
		return
	}
	var r api.MSSQLPatchResult
	if json.Unmarshal(j.Result, &r) != nil {
		return
	}
	switch {
	case r.RebootRequired:
		s.alertHostAbout(j.Env, j.Hostname, j.ID, notify.Warning, kMSSQLPatchRestart, "SQL Server 패치를 적용했습니다. 마치려면 Windows 재시작이 필요합니다.\n서버: %s\n패치: %s (%s -> %s)\n재시작 이유: %s",
			j.Hostname, r.KB, r.From, r.To, strings.Join(r.RebootReasons, ", "))
	case r.Rebooted:
		s.alertHostAbout(j.Env, j.Hostname, j.ID, notify.Info, kMSSQLPatched, "SQL Server 패치를 적용하고 Windows를 재시작했습니다.\n서버: %s\n패치: %s (%s -> %s)\n실행: %s", j.Hostname, r.KB, r.From, r.To, j.ID)
	}
	s.audit(ctx, "controller", "mssql.patch.done", j.Hostname, j.Env, map[string]any{"job": j.ID, "kb": r.KB, "from": r.From, "to": r.To,
		"reboot_required": r.RebootRequired, "rebooted": r.Rebooted})
}

// mssqlPatchTick fails an mssql_patch whose server restarted and did not come back within
// 30 minutes (docs/mssql-patch.md 4.3 REBOOT). It runs from the monitor loop.
func (s *Server) mssqlPatchTick(ctx context.Context, now time.Time) {
	jobs, err := s.store.ListJobs(ctx, store.JobFilter{State: api.JobRunning, Limit: 500})
	if err != nil {
		return
	}
	for _, j := range jobs {
		if j.Type != policy.JobMSSQLPatch {
			continue
		}
		a, err := s.store.GetAgent(ctx, j.AgentID)
		if err != nil || a.OfflineSince == nil || now.Sub(*a.OfflineSince) < 30*time.Minute {
			continue
		}
		msg := fmt.Sprintf("no heartbeat from %s for %d minutes during the patch (restart?): check the server", a.Hostname, int(now.Sub(*a.OfflineSince).Minutes()))
		if _, err := s.store.UpdateJob(ctx, j.ID, store.JobUpdate{From: j.State, To: api.JobFailed, Message: msg, Time: now}); err != nil {
			if !errors.Is(err, store.ErrConflict) {
				s.log.Error("mssql_patch watchdog", "job", j.ID, "err", err)
			}
			continue
		}
		s.alertHostAbout(j.Env, j.Hostname, j.ID, notify.Critical, kMSSQLPatchFailed, "SQL Server 패치가 실패했습니다.\n서버: %s\n실행: %s\n원인: %s", j.Hostname, j.ID, msg)
	}
}

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// SQL Server installation (docs/mssql-install.md 5): POST /v1/mssql/installs plans and
// creates mssql_install.

// mssqlInstallPlan checks the request against the server and builds the job.
func (s *Server) mssqlInstallPlan(ctx context.Context, o operator, req *api.MSSQLInstallRequest) (api.MSSQLInstallPlan, api.Agent, *api.Job) {
	pl := api.MSSQLInstallPlan{OK: true}
	add := func(name, level, format string, args ...any) {
		pl.Checks = append(pl.Checks, api.RestoreCheck{Name: name, Level: level, Message: fmt.Sprintf(format, args...)})
		if level == checkError {
			pl.OK = false
		}
	}
	a, err := s.store.GetAgentByHostname(ctx, req.Hostname)
	if err != nil {
		add("host", checkError, "%s: %v", req.Hostname, err)
		return pl, a, nil
	}
	if err := req.MSSQLInstallParams.Normalize(); err != nil {
		add("params", checkError, "%v", err)
	}
	pl.Params = req.MSSQLInstallParams
	switch {
	case a.OS != "" && a.OS != "windows":
		add("os", checkError, "%s 는 %s 서버입니다: SQL Server는 Windows 서버에만 설치합니다", a.Hostname, a.OS)
	case a.OS == "":
		add("os", checkWarn, "%s 의 OS를 아직 모릅니다 (heartbeat 전): agent가 Windows가 아니면 Job이 실패합니다", a.Hostname)
	default:
		add("os", checkOK, "Windows 서버")
	}
	if in := instanceOf(a, api.EngineMSSQL); in != nil {
		add("instance", checkError, "%s 에 SQL Server가 이미 있습니다 (%s %s): 서버마다 인스턴스 하나", a.Hostname, orStr(in.Name, "MSSQLSERVER"), in.Version)
	} else {
		add("instance", checkOK, "설치된 SQL Server 없음 (인벤토리 기준)")
	}
	if a.Inventory != nil && a.Inventory.RebootPending {
		add("reboot", checkError, "Windows가 재부팅을 기다립니다 (%s): 먼저 재부팅하세요", strings.Join(a.Inventory.RebootReasons, ", "))
	}
	if pl.OK {
		p := pl.Params
		media := fmt.Sprintf("SQL Server %d %s %s", p.Major, p.Edition, orStr(p.Build, "(저장소 LATEST)"))
		add("media", checkOK, "%s, 저장소 windows/%s/", media, api.MSSQLMediaRepo(p.Major))
		switch p.Patch {
		case api.InstallPatchNone:
			add("patch", checkOK, "패치 없이 미디어 빌드로")
		default:
			add("patch", checkOK, "%s 경로 패치 %s 를 함께 적용 (windows/%s/)", strings.ToUpper(p.Patch), orStr(p.PatchKB, "중 최신"), api.MSSQLPatchRepo(api.MSSQLMajorOf(p.Major)))
		}
		add("layout", checkOK, "인스턴스 %s, 데이터 %s, TCP %d, 정렬 %s%s", p.Instance, p.Root, p.Port, p.Collation,
			map[bool]string{true: ", 방화벽 규칙", false: ""}[p.Firewall])
		add("login", checkOK, "dba_agent를 만들어 escrow하고 sa는 끕니다 (sa 비밀번호는 남기지 않음)")
		if p.Edition == api.EditionDeveloper {
			add("edition", checkWarn, "Developer 에디션은 개발·시험 전용 라이선스입니다")
		}
		add("app", checkWarn, "설치는 30분 이상 걸릴 수 있고, 실패해도 자동으로 되돌리지 않습니다")
	}

	params, _ := json.Marshal(pl.Params)
	j := api.Job{ID: newID("j-", s.now()), Type: policy.JobMSSQLInstall, AgentID: a.ID, Hostname: a.Hostname, Env: a.Env, Params: params}
	need, err := policy.ForJob(j.Type, a.Env, j.Params)
	if err != nil {
		add("policy", checkError, "%v", err)
		return pl, a, &j
	}
	pl.Role, pl.Confirm = need.MinRole, need.NeedConfirm
	if !o.can(a.Env, pl.Role) {
		add("policy", checkError, "%s 에서 %s 권한이 필요합니다", a.Env, pl.Role)
	} else {
		add("policy", checkOK, "%s 권한으로 실행 가능%s", pl.Role, map[bool]string{true: " (호스트 이름 확인 필요)", false: ""}[pl.Confirm])
	}
	return pl, a, &j
}

// handleMSSQLInstall: POST /v1/mssql/installs (?dry_run=1: the plan only).
func (s *Server) handleMSSQLInstall(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	var req api.MSSQLInstallRequest
	if !readJSON(w, r, &req) {
		return
	}
	ctx := r.Context()
	pl, a, j := s.mssqlInstallPlan(ctx, o, &req)
	if r.URL.Query().Get("dry_run") != "" {
		writeJSON(w, http.StatusOK, pl)
		return
	}
	if !pl.OK {
		writeJSON(w, http.StatusBadRequest, pl)
		return
	}
	if pl.Confirm && req.Confirm != a.Hostname {
		writeErr(w, http.StatusPreconditionRequired, fmt.Sprintf("mssql_install on %s (%s) requires --confirm %s", a.Hostname, a.Env, a.Hostname))
		return
	}
	if !s.createChain(ctx, w, o.User, []api.Job{*j}) {
		return
	}
	p := pl.Params
	s.audit(ctx, o.User, "mssql.install", a.Hostname, a.Env, map[string]any{"job": j.ID, "major": p.Major, "build": p.Build,
		"edition": p.Edition, "instance": p.Instance, "root": p.Root, "port": p.Port, "patch": p.Patch, "patch_kb": p.PatchKB})
	pl.Job = j
	writeJSON(w, http.StatusCreated, pl)
}

// mssqlInstallEnded tells about a finished install. Failures go out as any job's.
func (s *Server) mssqlInstallEnded(ctx context.Context, j api.Job) {
	if j.Type != policy.JobMSSQLInstall || j.State != api.JobSucceeded {
		return
	}
	var r api.MSSQLInstallResult
	if json.Unmarshal(j.Result, &r) != nil {
		return
	}
	if r.RebootRequired {
		s.alertHostAbout(j.Env, j.Hostname, j.ID, notify.Warning, kMSSQLInstallRestart, "SQL Server를 설치했습니다. Windows 재시작이 필요합니다.\n서버: %s\n설치: SQL Server %s %s (%s, TCP %d)\n재시작 이유: %s",
			j.Hostname, r.Edition, r.Version, r.Instance, r.Port, strings.Join(r.RebootReasons, ", "))
	} else {
		s.alertHostAbout(j.Env, j.Hostname, j.ID, notify.Info, kMSSQLInstalled, "SQL Server를 설치했습니다.\n서버: %s\n설치: SQL Server %s %s (%s, TCP %d)\n실행: %s",
			j.Hostname, r.Edition, r.Version, r.Instance, r.Port, j.ID)
	}
	s.audit(ctx, "controller", "mssql.install.done", j.Hostname, j.Env, map[string]any{"job": j.ID, "instance": r.Instance,
		"version": r.Version, "edition": r.Edition, "port": r.Port, "patch_kb": r.PatchKB, "sa_disabled": r.SADisabled,
		"reboot_required": r.RebootRequired})
}

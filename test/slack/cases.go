package main

import (
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
)

// alertCase is one kind of controller alert with example values. Title, format and the order
// of the values are copied from the controller's call (the file named), so the message looks
// like the real one; a prod warning is sent as critical there, as here.
type alertCase struct {
	Name   string // for -case
	Source string // where the controller sends it
	Env    api.Env
	Sev    notify.Severity
	Title  string
	Format string
	Args   []any
}

// Event is the alert as the controller hands it to Slack.
func (c alertCase) Event() notify.Event {
	sev := c.Sev
	if c.Env == api.EnvProd && sev == notify.Warning {
		sev = notify.Critical
	}
	text, body := notify.Sprintf(c.Format, c.Args...)
	return notify.Event{Env: c.Env, Host: "", Severity: sev, Title: c.Title, Text: text, Body: body}
}

var cases = []alertCase{
	{"agent-offline", "monitor.go", api.EnvProd, notify.Warning, "agent 연결 끊김",
		"%s의 agent 연결이 끊겼습니다. %s 동안 heartbeat 없음(마지막 %s)",
		[]any{"db-prod-01", "5m0s", "2026-12-30 14:02 KST"}},
	{"agent-online", "agent_handlers.go", api.EnvProd, notify.Info, "agent 다시 연결됨",
		"%s의 agent가 다시 연결됐습니다. 끊긴 시각 %s",
		[]any{"db-prod-01", "2026-12-30 14:02 KST"}},
	{"agent-cert", "monitor.go", api.EnvStg, notify.Warning, "agent 인증서 만료 임박",
		"%s의 agent 인증서가 %s에 만료되는데 아직 갱신되지 않았습니다. 만료되면 새 bootstrap token이 필요합니다",
		[]any{"db-stg-01", "2027-01-06 09:00 KST"}},
	{"job-failed", "agent_handlers.go", api.EnvProd, notify.Critical, "실행 실패",
		"%s에서 실행이 실패했습니다. 실행 %s(%s): %s",
		[]any{"db-prod-02", "j-20261230T051500-4f2a", "major_upgrade", "upgrade_check: 2 errors (removed sql_mode NO_AUTO_CREATE_USER)"}},
	{"backup-failed", "backup_handlers.go", api.EnvStg, notify.Warning, "자동 DB백업 실패",
		"%s의 자동 %s DB백업이 실패했습니다. DB백업 %s: %s",
		[]any{"db-stg-01", "mysql", "b-20261230T030000-91c3", "mysqlsh dumpInstance: disk full (/backup 100%)"}},
	{"restore-test-rto", "restoretest.go", api.EnvStg, notify.Warning, "DB복구 검증 RTO 초과",
		"%s에서 DB복구 검증이 RTO 목표를 넘었습니다. 원본 %s(%s, DB백업 %s), 걸린 시간 %s, 목표 %s(실행 %s)",
		[]any{"db-test-01", "db-prod-01", "mysql", "b-20261229T030000-5e7f", "9h12m0s", "8h0m0s", "j-20261229T100000-c0de"}},
	{"repl-lag", "agent_handlers.go", api.EnvProd, notify.Warning, "복제 지연",
		"%s %s 복제 지연 %ds(경고 기준 %ds)",
		[]any{"db-prod-03", "mysql", 412, 300}},
	{"change-failed", "change_handlers.go", api.EnvDev, notify.Warning, "배포 실패·취소",
		"%s의 배포 %s 결과 %s: %s",
		[]any{"db-dev-01", "c-20261230T020000-77ab", "failed", "step 2 exporter_update mysqld_exporter 0.17.2: /metrics did not answer in 30s"}},
	{"rollout-halted", "rollout_handlers.go", api.EnvStg, notify.Warning, "롤아웃 실패·멈춤",
		"롤아웃 %s(%s %s) 결과 %s: %s",
		[]any{"r-20261230T010000-12cd", "mysql", "update", "halted", "db-stg-02 failed; 3 servers left"}},
	{"auto-upgrade-stopped", "maintenance.go", api.EnvDev, notify.Warning, "자동 업그레이드 멈춤",
		"자동 업그레이드를 모든 서버에서 멈췄습니다. 대상 %s %s, 이유: %s. 다시 하려면 권장 버전을 다시 정하세요(%s)",
		[]any{"mysql", "8.4.8-1", "change c-20261230T030500-0a1b failed on db-dev-01", "dbactl recommend set mysql 8.4.8-1.amzn2023"}},
	{"log-source", "log_watch.go", api.EnvProd, notify.Warning, "로그 출처 이상",
		"로그 출처 %s: %s 상태가 %s 계속됨(%s부터): %s",
		[]any{"ctl-01 cloudwatch:dms-prod-01", "failing", "15m", "2026-12-30 13:40 KST", "AccessDeniedException: logs:FilterLogEvents"}},
	{"login-failures", "log_authfail.go", api.EnvProd, notify.Warning, "로그인 실패 급증",
		"%s(%s) 최근 %s 로그인 실패 %s. 많은 접속 주소: %s. 많은 사용자: %s",
		[]any{"db-prod-01", "mysql", "5m", "182건", "10.0.3.21 150, 10.0.3.22 32", "app 170, root 12"}},
	{"local-backup-cap", "retention.go", api.EnvStg, notify.Warning, "로컬 DB백업 용량 상한 초과",
		"%s의 로컬 %s DB백업이 %s 사용(%s), 상한 %s %d 초과: 최신 전체 DB백업과 그 증분, 수동 DB백업만 남깁니다",
		[]any{"db-stg-01", "mysql", "212.4 GiB", "/backup", "local_max_gb", 200}},
	{"mssql-patch-reboot", "mssql_patch.go", api.EnvStg, notify.Warning, "SQL Server 패치, 재시작 필요",
		"%s: SQL Server %s 적용(%s -> %s). 마치려면 Windows 재시작이 필요합니다(%s)",
		[]any{"mssql-stg-01", "KB5054833", "15.0.4415.2", "15.0.4430.1", "installer exit code 3010"}},
	{"switchover", "switchover_handlers.go", api.EnvProd, notify.Warning, "전환 시작",
		"%s 사용자가 전환을 시작했습니다. 새 원본 %s, 새 replica %s(실행 %s)",
		[]any{"alice", "db-prod-02", "db-prod-01", "j-20261230T060000-aa01"}},
	{"switchover-revert-failed", "switchover_handlers.go", api.EnvProd, notify.Critical, "전환 되돌리기 실패",
		"전환: 실행 %s 결과 %s, 쓰기를 멈춘 원본 %s 되돌리기 실패(%s). %s에 쓰기가 들어가지 않는 것을 확인한 뒤 수동으로: %s",
		[]any{"j-20261230T060000-aa02", "failed", "db-prod-01", "agent db-prod-01 offline", "db-prod-02", "SET GLOBAL read_only=OFF"}},
	{"secret-read", "secret_handlers.go", api.EnvProd, notify.Warning, "비밀 조회",
		"%s 사용자가 비밀을 조회했습니다: %s/%s(버전 %d)",
		[]any{"alice", "db-prod-01", "mysql.root", 3}},
	{"vault-sealed", "vault_handlers.go", "", notify.Warning, "vault 봉인 모드 켬",
		"%s 사용자가 vault 봉인 모드를 켰습니다. 재시작하면 controller가 %s 명령을 기다립니다",
		[]any{"alice", "dbactl vault unseal"}},
	{"conf-by-hand", "config_handlers.go", api.EnvProd, notify.Warning, "설정 파일 직접 수정",
		"%s: %s %s(%s, %s): %s",
		[]any{"db-prod-01", "/etc/my.cnf", "수정", "직접", "2026-12-30 14:10 KST", "1 option: ~ [mysqld] max_connections=500→800"}},
	{"package-by-hand", "package_changes.go", api.EnvDev, notify.Info, "수동 패키지 변경",
		"%s: dba-agent 실행 없이 패키지가 바뀌었습니다: %s %s -> %s",
		[]any{"db-dev-01", "node_exporter", "1.9.1", "1.10.0"}},
	{"diag-capture", "diag_store.go", api.EnvProd, notify.Warning, "서버진단 수집",
		"%s 진단 수집 %d건: %s %s %s (%s)",
		[]any{"db-prod-01", 1, "mysql", "threads_running", "120", "dg-20261230T051205-3c"}},
}

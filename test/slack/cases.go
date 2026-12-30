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
	Kind   string // the alert rules' key (DESIGN 9.7)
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
	return notify.Event{Env: c.Env, Host: "", Severity: sev, Kind: c.Kind, Title: c.Title, Text: text, Body: body}
}

var cases = []alertCase{
	{"agent-offline", "monitor.go", api.EnvProd, notify.Warning, "agent.offline", "agent 연결 끊김",
		"agent 연결이 끊겼습니다.\n서버: %s\n끊긴 시간: %s\n마지막 연결: %s",
		[]any{"db-prod-01", "5m0s", "2026-12-30 14:02 KST"}},
	{"agent-online", "agent_handlers.go", api.EnvProd, notify.Info, "agent.online", "agent 다시 연결됨",
		"agent가 다시 연결됐습니다.\n서버: %s\n끊긴 시각: %s",
		[]any{"db-prod-01", "2026-12-30 14:02 KST"}},
	{"agent-cert", "monitor.go", api.EnvStg, notify.Warning, "agent.cert_expiring", "agent 인증서 만료 임박",
		"agent 인증서가 곧 만료되는데 아직 갱신되지 않았습니다.\n서버: %s\n만료: %s\n조치: 만료되면 새 bootstrap token이 필요합니다",
		[]any{"db-stg-01", "2027-01-06 09:00 KST"}},
	{"job-failed", "agent_handlers.go", api.EnvProd, notify.Critical, "job.failed", "실행 실패",
		"실행이 실패했습니다.\n서버: %s\n실행: %s (%s)\n원인: %s",
		[]any{"db-prod-02", "j-20261230T051500-4f2a", "major_upgrade", "upgrade_check: 2 errors (removed sql_mode NO_AUTO_CREATE_USER)"}},
	{"backup-failed", "backup_handlers.go", api.EnvStg, notify.Warning, "backup.auto_failed", "자동 DB백업 실패",
		"자동 DB백업이 실패했습니다.\n서버: %s (%s)\nDB백업: %s\n원인: %s",
		[]any{"db-stg-01", "mysql", "b-20261230T030000-91c3", "mysqlsh dumpInstance: disk full (/backup 100%)"}},
	{"restore-test-rto", "restoretest.go", api.EnvStg, notify.Warning, "restore_test.rto", "DB복구 검증 RTO 초과",
		"DB복구 검증이 RTO 목표를 넘었습니다.\n시험 서버: %s\n원본: %s (%s, DB백업 %s)\n걸린 시간: %s (목표 %s)\n실행: %s",
		[]any{"db-test-01", "db-prod-01", "mysql", "b-20261229T030000-5e7f", "9h12m0s", "8h0m0s", "j-20261229T100000-c0de"}},
	{"repl-lag", "agent_handlers.go", api.EnvProd, notify.Warning, "replica.lag", "복제 지연",
		"복제가 늦습니다.\n서버: %s (%s)\n지연: %ds (경고 기준 %ds)",
		[]any{"db-prod-03", "mysql", 412, 300}},
	{"change-failed", "change_handlers.go", api.EnvDev, notify.Warning, "change.failed", "배포 실패·취소",
		"배포가 끝나지 못했습니다.\n서버: %s\n배포: %s (결과 %s)\n내용: %s",
		[]any{"db-dev-01", "c-20261230T020000-77ab", "failed", "step 2 exporter_update mysqld_exporter 0.17.2: /metrics did not answer in 30s"}},
	{"rollout-halted", "rollout_handlers.go", api.EnvStg, notify.Warning, "rollout.failed", "롤아웃 실패·멈춤",
		"롤아웃이 끝나지 못했습니다.\n롤아웃: %s (%s %s)\n결과: %s\n내용: %s",
		[]any{"r-20261230T010000-12cd", "mysql", "update", "halted", "db-stg-02 failed; 3 servers left"}},
	{"auto-upgrade-stopped", "maintenance.go", api.EnvDev, notify.Warning, "upgrade.auto_halted", "자동 업그레이드 멈춤",
		"자동 업그레이드를 모든 서버에서 멈췄습니다.\n대상: %s %s\n이유: %s\n조치: 권장 버전을 다시 정하면 다시 시작합니다(%s)",
		[]any{"mysql", "8.4.8-1", "change c-20261230T030500-0a1b failed on db-dev-01", "dbactl recommend set mysql 8.4.8-1.amzn2023"}},
	{"log-source", "log_watch.go", api.EnvProd, notify.Warning, "log.source_problem", "로그 출처 이상",
		"로그 출처에 이상이 있습니다.\n출처: %s\n상태: %s (%s 동안, %s부터)\n내용: %s",
		[]any{"ctl-01 cloudwatch:dms-prod-01", "failing", "15m", "2026-12-30 13:40 KST", "AccessDeniedException: logs:FilterLogEvents"}},
	{"login-failures", "log_authfail.go", api.EnvProd, notify.Warning, "log.auth_fail", "로그인 실패 급증",
		"최근 %s 동안 로그인 실패가 많습니다.\n서버: %s (%s)\n실패: %s\n많은 접속 주소: %s\n많은 사용자: %s",
		[]any{"5m", "db-prod-01", "mysql", "182건", "10.0.3.21 150, 10.0.3.22 32", "app 170, root 12"}},
	{"local-backup-cap", "retention.go", api.EnvStg, notify.Warning, "backup.local_cap", "로컬 DB백업 용량 상한 초과",
		"로컬 DB백업이 용량 상한을 넘었습니다.\n서버: %s (%s)\n사용: %s (%s)\n상한: %s %d\n처리: 최신 전체 DB백업과 그 증분, 수동 DB백업만 남깁니다",
		[]any{"db-stg-01", "mysql", "212.4 GiB", "/backup", "local_max_gb", 200}},
	{"mssql-patch-reboot", "mssql_patch.go", api.EnvStg, notify.Warning, "mssql.patch_restart", "SQL Server 패치, 재시작 필요",
		"SQL Server 패치를 적용했습니다. 마치려면 Windows 재시작이 필요합니다.\n서버: %s\n패치: %s (%s -> %s)\n재시작 이유: %s",
		[]any{"mssql-stg-01", "KB5054833", "15.0.4415.2", "15.0.4430.1", "installer exit code 3010"}},
	{"switchover", "switchover_handlers.go", api.EnvProd, notify.Warning, "replica.switchover_started", "전환 시작",
		"전환을 시작했습니다.\n사용자: %s\n새 원본: %s\n새 replica: %s\n실행: %s",
		[]any{"alice", "db-prod-02", "db-prod-01", "j-20261230T060000-aa01"}},
	{"switchover-revert-failed", "switchover_handlers.go", api.EnvProd, notify.Critical, "replica.switchover_revert_failed", "전환 되돌리기 실패",
		"전환이 실패했고, 쓰기를 멈춘 원본을 되돌리지 못했습니다.\n원본: %s\n실행: %s (결과 %s)\n원인: %s\n조치: %s에 쓰기가 들어가지 않는 것을 확인한 뒤 수동으로 %s",
		[]any{"db-prod-01", "j-20261230T060000-aa02", "failed", "agent db-prod-01 offline", "db-prod-02", "SET GLOBAL read_only=OFF"}},
	{"secret-read", "secret_handlers.go", api.EnvProd, notify.Warning, "secret.read", "비밀 조회",
		"비밀을 조회했습니다.\n사용자: %s\n비밀: %s/%s (버전 %d)",
		[]any{"alice", "db-prod-01", "mysql.root", 3}},
	{"vault-sealed", "vault_handlers.go", "", notify.Warning, "vault.seal_on", "vault 봉인 모드 켬",
		"vault 봉인 모드를 켰습니다.\n사용자: %s\n재시작 뒤: controller가 %s 명령을 기다립니다",
		[]any{"alice", "dbactl vault unseal"}},
	{"conf-by-hand", "config_handlers.go", api.EnvProd, notify.Warning, "config.hand_edit", "설정 파일 직접 수정",
		"설정 파일을 직접 수정했습니다.\n서버: %s\n파일: %s (%s, %s, %s): %s",
		[]any{"db-prod-01", "/etc/my.cnf", "수정", "직접", "2026-12-30 14:10 KST", "1 option: ~ [mysqld] max_connections=500→800"}},
	{"package-by-hand", "package_changes.go", api.EnvDev, notify.Info, "package.manual", "수동 패키지 변경",
		"dba-agent 실행 없이 패키지가 바뀌었습니다.\n서버: %s\n패키지: %s %s -> %s",
		[]any{"db-dev-01", "node_exporter", "1.9.1", "1.10.0"}},
	{"diag-capture", "diag_store.go", api.EnvProd, notify.Warning, "diag.capture", "서버진단 수집",
		"서버진단을 수집했습니다.\n서버: %s\n수집: %d건\n- %s %s %s (%s)",
		[]any{"db-prod-01", 1, "mysql", "threads_running", "120", "dg-20261230T051205-3c"}},
}

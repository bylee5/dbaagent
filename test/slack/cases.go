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
		"agent %s is offline: no heartbeat for %s (last seen %s)",
		[]any{"db-prod-01", "5m0s", "2026-12-30 14:02:11 KST"}},
	{"agent-online", "agent_handlers.go", api.EnvProd, notify.Info, "agent 다시 연결됨",
		"agent %s is back online (offline since %s)",
		[]any{"db-prod-01", "2026-12-30 14:02:11 KST"}},
	{"agent-cert", "monitor.go", api.EnvStg, notify.Warning, "agent 인증서 만료 임박",
		"agent %s certificate expires %s and has not been renewed; after that it needs a new bootstrap token",
		[]any{"db-stg-01", "2027-01-06 09:00:00 KST"}},
	{"job-failed", "agent_handlers.go", api.EnvProd, notify.Critical, "실행 실패",
		"job %s (%s) failed on %s: %s",
		[]any{"j-20261230T051500-4f2a", "major_upgrade", "db-prod-02", "upgrade_check: 2 errors (removed sql_mode NO_AUTO_CREATE_USER)"}},
	{"backup-failed", "backup_handlers.go", api.EnvStg, notify.Warning, "자동 DB백업 실패",
		"scheduled %s backup %s failed on %s: %s",
		[]any{"mysql", "b-20261230T030000-91c3", "db-stg-01", "mysqlsh dumpInstance: disk full (/backup 100%)"}},
	{"repl-lag", "agent_handlers.go", api.EnvProd, notify.Warning, "복제 지연",
		"%s %s: replication lag %ds (warn at %ds)",
		[]any{"db-prod-03", "mysql", 412, 300}},
	{"change-failed", "change_handlers.go", api.EnvDev, notify.Warning, "배포 실패·취소",
		"change %s on %s %s: %s",
		[]any{"c-20261230T020000-77ab", "db-dev-01", "failed", "step 2 exporter_update mysqld_exporter 0.17.2: /metrics did not answer in 30s"}},
	{"rollout-halted", "rollout_handlers.go", api.EnvStg, notify.Warning, "롤아웃 실패·멈춤",
		"rollout %s (%s %s) %s: %s",
		[]any{"r-20261230T010000-12cd", "mysql", "update", "halted", "db-stg-02 failed; 3 servers left"}},
	{"auto-upgrade-stopped", "maintenance.go", api.EnvDev, notify.Warning, "자동 업그레이드 멈춤",
		"automatic upgrade of %s to %s stopped on every server: %s. Set the recommendation again to resume (%s)",
		[]any{"mysql", "8.4.8-1", "change c-20261230T030500-0a1b failed on db-dev-01", "dbactl recommend set mysql 8.4.8-1.amzn2023"}},
	{"log-source", "log_watch.go", api.EnvProd, notify.Warning, "로그 출처 이상",
		"log source %s: %s for %s since %s: %s",
		[]any{"cloudwatch:dms-prod-01", "error", "15m", "2026-12-30 13:40:00 KST", "AccessDeniedException: logs:FilterLogEvents"}},
	{"login-failures", "log_authfail.go", api.EnvProd, notify.Warning, "로그인 실패 급증",
		"login failures on %s (%s): %s in the last %s. top clients: %s. top users: %s",
		[]any{"db-prod-01", "mysql", "182 (warn at 50)", "5m", "10.0.3.21 150, 10.0.3.22 32", "app 170, root 12"}},
	{"local-backup-cap", "retention.go", api.EnvStg, notify.Warning, "로컬 DB백업 용량 상한 초과",
		"local %s backups on %s take %s in %s, over local_max_gb %d: only the newest full backup with its incrementals and manual backups are left",
		[]any{"mysql", "db-stg-01", "212.4 GiB", "/backup", 200}},
	{"mssql-patch-reboot", "mssql_patch.go", api.EnvStg, notify.Warning, "SQL Server 패치, 재시작 필요",
		"%s: SQL Server %s applied (%s -> %s); Windows needs a restart to finish it (%s)",
		[]any{"mssql-stg-01", "KB5054833", "15.0.4415.2", "15.0.4430.1", "pending file rename"}},
	{"switchover", "switchover_handlers.go", api.EnvProd, notify.Warning, "전환 시작",
		"%s started a switchover: %s becomes the source, %s its replica (jobs %s)",
		[]any{"alice", "db-prod-02", "db-prod-01", "j-20261230T060000-aa01"}},
	{"secret-read", "secret_handlers.go", api.EnvProd, notify.Warning, "비밀 조회",
		"%s read secret %s/%s (version %d)",
		[]any{"alice", "db-prod-01", "mysql.root", 3}},
	{"vault-sealed", "vault_handlers.go", "", notify.Warning, "vault 봉인 모드 켬",
		"%s turned vault sealed mode on: after a restart the controller waits for %s",
		[]any{"alice", "dbactl vault unseal"}},
	{"conf-by-hand", "config_handlers.go", api.EnvProd, notify.Warning, "설정 파일 직접 수정",
		"%s: %s %s %s (%s): %s",
		[]any{"db-prod-01", "/etc/my.cnf", "modified", "by hand", "2026-12-30T05:10:00Z", "max_connections 500 -> 800"}},
	{"package-by-hand", "package_changes.go", api.EnvDev, notify.Info, "수동 패키지 변경",
		"%s: packages changed manually (no dba-agent job): %s %s -> %s",
		[]any{"db-dev-01", "node_exporter", "1.9.1-1", "1.10.0-1"}},
	{"diag-capture", "diag_store.go", api.EnvProd, notify.Warning, "서버진단 수집",
		"%s 진단 수집 %d건: %s %s %s (%s)",
		[]any{"db-prod-01", 1, "mysql", "threads_running", "120", "dg-20261230T051205-3c"}},
}

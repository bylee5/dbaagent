// Code in this file names every controller alert (DESIGN 9.7): its fixed key, used by the
// alert rules, and its Slack title.

package server

// alertKind is one kind of controller alert. Key never changes (rules and the alert log keep it);
// Title is the Slack title; Sev is its usual severity (prod warnings become critical), for lists.
type alertKind struct {
	Key   string
	Title string
	Sev   string
}

var (
	kAgentOnline            = alertKind{"agent.online", "agent 다시 연결됨", "info"}
	kAgentOffline           = alertKind{"agent.offline", "agent 연결 끊김", "warning"}
	kAgentCert              = alertKind{"agent.cert_expiring", "agent 인증서 만료 임박", "warning"}
	kJobFailed              = alertKind{"job.failed", "실행 실패", "warning"}
	kJobExpired             = alertKind{"job.expired", "실행 만료", "warning"}
	kJobProdData            = alertKind{"job.prod_data", "prod 데이터 작업 생성", "warning"}
	kScheduleHalted         = alertKind{"schedule.halted", "예약 멈춤", "warning"}
	kScheduleSkipped        = alertKind{"schedule.skipped", "예약 실행 거부·건너뜀", "warning"}
	kChangeFailed           = alertKind{"change.failed", "배포 실패·취소", "warning"}
	kChangeDenied           = alertKind{"change.denied", "배포 거부", "warning"}
	kRolloutFailed          = alertKind{"rollout.failed", "롤아웃 실패·멈춤", "warning"}
	kUpgradeHalted          = alertKind{"upgrade.auto_halted", "자동 업그레이드 멈춤", "warning"}
	kBackupFailed           = alertKind{"backup.auto_failed", "자동 DB백업 실패", "warning"}
	kRetentionFailed        = alertKind{"backup.retention_failed", "DB백업 보존 계산 실패", "warning"}
	kBackupLocalCap         = alertKind{"backup.local_cap", "로컬 DB백업 용량 상한 초과", "warning"}
	kConfLocalCap           = alertKind{"conf.local_cap", "로컬 파일백업 용량 상한 초과", "warning"}
	kConfHandEdit           = alertKind{"config.hand_edit", "설정 파일 직접 수정", "info"}
	kPackageManual          = alertKind{"package.manual", "수동 패키지 변경", "info"}
	kRestoreTestRTO         = alertKind{"restore_test.rto", "DB복구 검증 RTO 초과", "warning"}
	kReplicaProblem         = alertKind{"replica.problem", "복제 이상", "warning"}
	kReplicaRecovered       = alertKind{"replica.recovered", "복제 회복", "info"}
	kReplicaLag             = alertKind{"replica.lag", "복제 지연", "warning"}
	kReplicaLagRecovered    = alertKind{"replica.lag_recovered", "복제 지연 회복", "info"}
	kSwitchoverStarted      = alertKind{"replica.switchover_started", "전환 시작", "warning"}
	kSwitchoverCheck        = alertKind{"replica.switchover_check", "전환 뒤 확인 필요", "critical"}
	kSwitchoverRevertFailed = alertKind{"replica.switchover_revert_failed", "전환 되돌리기 실패", "critical"}
	kSwitchoverAborted      = alertKind{"replica.switchover_aborted", "전환 취소, 원본 쓰기 재개", "critical"}
	kRollingStarted         = alertKind{"replica.upgrade_started", "순차 메이저 업그레이드 시작", "warning"}
	kMongoRollingStarted    = alertKind{"replica.mongo_upgrade_started", "MongoDB 순차 메이저 업그레이드 시작", "warning"}
	kMongoSwitchoverStarted = alertKind{"replica.mongo_switchover_started", "MongoDB 전환 시작", "warning"}
	kMongoRemoveStarted     = alertKind{"replica.mongo_remove_started", "MongoDB 멤버 제거 시작", "warning"}
	kBackfillStarted        = alertKind{"replica.backfill_started", "수동 승격 뒤 정리 적용 시작", "warning"}
	kStandbySecretFailed    = alertKind{"credential.standby_failed", "standby에 비밀번호 전달 실패", "warning"}
	kSecretRead             = alertKind{"secret.read", "비밀 조회", "warning"}
	kVaultRekey             = alertKind{"vault.rekey", "vault 마스터 키 교체", "warning"}
	kVaultExport            = alertKind{"vault.export", "controller 키 백업 내보냄", "info"}
	kVaultSealOff           = alertKind{"vault.seal_off", "vault 봉인 모드 끔", "warning"}
	kVaultSealOn            = alertKind{"vault.seal_on", "vault 봉인 모드 켬", "warning"}
	kVaultUnseal            = alertKind{"vault.unseal", "vault 봉인 해제", "info"}
	kMSSQLInstallRestart    = alertKind{"mssql.install_restart", "SQL Server 설치, 재시작 필요", "warning"}
	kMSSQLInstalled         = alertKind{"mssql.installed", "SQL Server 설치 완료", "info"}
	kMSSQLPatchRestart      = alertKind{"mssql.patch_restart", "SQL Server 패치, 재시작 필요", "warning"}
	kMSSQLPatched           = alertKind{"mssql.patched", "SQL Server 패치 완료", "info"}
	kMSSQLPatchFailed       = alertKind{"mssql.patch_failed", "SQL Server 패치 실패", "critical"}
	kLogAuthFail            = alertKind{"log.auth_fail", "로그인 실패 급증", "warning"}
	kLogSourceProblem       = alertKind{"log.source_problem", "로그 출처 이상", "warning"}
	kLogSourceRecovered     = alertKind{"log.source_recovered", "로그 출처 회복", "info"}
	kLogTruncated           = alertKind{"log.truncated", "로그 파일 끝까지 못 읽음", "info"}
	kLogUnreadable          = alertKind{"log.unreadable", "로그를 읽지 못하는 서버", "info"}
	kDiagCapture            = alertKind{"diag.capture", "서버진단 수집", "info"}
	kDiagCap                = alertKind{"diag.cap", "서버진단 전체 상한 초과", "warning"}
)

// alertKinds lists every kind, in the order lists show them.
var alertKinds = []alertKind{
	kAgentOnline,
	kAgentOffline,
	kAgentCert,
	kJobFailed,
	kJobExpired,
	kJobProdData,
	kScheduleHalted,
	kScheduleSkipped,
	kChangeFailed,
	kChangeDenied,
	kRolloutFailed,
	kUpgradeHalted,
	kBackupFailed,
	kRetentionFailed,
	kBackupLocalCap,
	kConfLocalCap,
	kConfHandEdit,
	kPackageManual,
	kRestoreTestRTO,
	kReplicaProblem,
	kReplicaRecovered,
	kReplicaLag,
	kReplicaLagRecovered,
	kSwitchoverStarted,
	kSwitchoverCheck,
	kSwitchoverRevertFailed,
	kSwitchoverAborted,
	kRollingStarted,
	kMongoRollingStarted,
	kMongoSwitchoverStarted,
	kMongoRemoveStarted,
	kBackfillStarted,
	kStandbySecretFailed,
	kSecretRead,
	kVaultRekey,
	kVaultExport,
	kVaultSealOff,
	kVaultSealOn,
	kVaultUnseal,
	kMSSQLInstallRestart,
	kMSSQLInstalled,
	kMSSQLPatchRestart,
	kMSSQLPatched,
	kMSSQLPatchFailed,
	kLogAuthFail,
	kLogSourceProblem,
	kLogSourceRecovered,
	kLogTruncated,
	kLogUnreadable,
	kDiagCapture,
	kDiagCap,
}

// kindByKey finds a kind by its key.
func kindByKey(key string) (alertKind, bool) {
	for _, k := range alertKinds {
		if k.Key == key {
			return k, true
		}
	}
	return alertKind{}, false
}

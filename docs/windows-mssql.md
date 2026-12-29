# Windows dba-agent와 MSSQL 설계

- 판: v1.3 (2026-12-26, 전체 시험에서 찾아 고친 것 15.2장. v1.2: 이 PC 관리자 시험 결과 15.1장. v1.1: W0~W6 구현, 구현하며 바뀐 것은 15장)
- 범위: DESIGN 11.2-8(Windows·MSSQL)과 [log-collection.md](log-collection.md) L6(Windows 로컬 로그)
- 관련: DESIGN D12(MSSQL은 Windows 전용)·D21(MSSQL만 `BACKUP DATABASE`)·3.5(비밀)·6.2(WindowsProvider)·6.6(agent 업데이트)·7.9(MSSQL 메모)·8(백업 배치), [log-collection.md](log-collection.md) 3.3·LA14·LA27·LQ17, [backup-redesign.md](backup-redesign.md), [conf-backup-redesign.md](conf-backup-redesign.md)

## 1. 목표와 범위

Windows Server(10대 미만)의 MSSQL 2019·2022를 Linux 서버와 **같은 controller·dbactl·웹 화면**으로 관리한다.

| 들어가는 것 | 빠지는 것(이 판) |
| --- | --- |
| dba-agent를 Windows 서비스로 실행, 등록(mTLS), heartbeat, 인벤토리 | (없음) 엔진 설치는 [mssql-install.md](mssql-install.md)(v0.5.85), CU·GDR 적용은 [mssql-patch.md](mssql-patch.md)(v0.5.84). 둘 다 실제 Windows Server 확인 전 |
| MSSQL 연결 계정 `dba_agent` 만들기와 비밀 보관(escrow) | Always On·로그 전달 같은 이중화(11.2 이중화 연동) |
| DB백업: `BACKUP DATABASE`·`BACKUP LOG`를 로컬에 받아 S3에 올림, PITR | MySQL·MongoDB on Windows |
| DB복구: new-host·in-place·DB 하나·restore_test, 시점 복구 | 테이블 하나 복구(MSSQL은 DB 단위만) |
| Windows 패키지(WindowsProvider): exporter, *top, datadog-agent | Windows 서버진단(WQ9) |
| 로컬 로그 수집 L6: ERRORLOG, SQL Agent 로그, XE slow, 이벤트 로그 | |
| 웹·dbactl에서 엔진 `mssql` 표시와 같은 메뉴 사용 | |

## 2. 지금 상태 (2026-12-24 확인)

- agent 코드는 `GOOS=windows`로 그대로 빌드된다. Linux 전용은 이미 파일로 나뉘어 있다(`*_unix.go`·`*_linux.go`와 `*_other.go`).
- Linux에 묶인 곳: systemd(`pkgjobs/systemd.go`·`service.go`), dnf(`pkgmgr/dnf.go`), journal(`logship/journal.go`), 경로(`/etc/dba-agent`, `/var/lib/dba-agent`), 진단 pt-stalk(`diag`).
- MSSQL 드라이버 `github.com/microsoft/go-mssqldb`는 이미 쓰고 있다(RDS MSSQL audit 읽기, L2).
- rpmbuilder `windows/<저장소 ID>/`에 `LATEST`·`SHA256SUMS`와 함께 있는 것: `windows-exporter0`(MSI), `sql-exporter0`(zip), `mssqltop0` 등 *top 5종(MSI, 서명 없음), `datadog-agent7`·`mongosh2`·`mongodb-tools100`(벤더 서명 MSI).
- 없는 것: **MSSQL 엔진 설치 미디어**, **Windows용 dba-agent 배포물**.

## 3. Windows dba-agent

### 3.1 실행과 경로

| 항목 | Linux | Windows |
| --- | --- | --- |
| 실행 | systemd `dba-agent.service` | Windows 서비스 `dba-agent`(LocalSystem, 자동 시작, 실패 시 10초·10초·60초 뒤 다시 시작) |
| 실행 파일 | `/opt/dba-agent/bin/dba-agent` | `C:\Program Files\dba-agent\dba-agent.exe` |
| 설정 | `/etc/dba-agent/agent.yaml` | `C:\ProgramData\dba-agent\agent.yaml` |
| 상태(키·인증서·bbolt) | `/var/lib/dba-agent` | `C:\ProgramData\dba-agent\state` |
| 비밀 | `/etc/dba-agent/secrets/*` (root 0600) | `C:\ProgramData\dba-agent\secrets\*` (ACL: SYSTEM·Administrators만, 상속 끊음) |
| 백업 임시·로컬 백업 | `/data/backup` | `D:\dba-backup`(설정 `backup.local_dir`, 서버마다 정함) |

- 서비스 처리는 `golang.org/x/sys/windows/svc`로 한다. `dba-agent.exe run`이 서비스 관리자에서 시작되면 서비스로, 콘솔에서 시작되면 그대로 돈다(시험용).
- 비밀 파일을 만들 때 먼저 ACL을 건 빈 파일을 만들고 내용을 쓴다(쓰는 사이에 다른 사용자가 읽을 틈이 없게).

### 3.2 배포와 설치 (WQ2)

- 이 저장소의 `packaging/dist.sh`가 `dba-agent-<버전>-x86_64.zip`(exe, `install-dba-agent.ps1`, 기본 `agent.yaml`)을 만들고, rpmbuilder 배치 그대로 `windows/dba-agent1/`에 `LATEST`·`SHA256SUMS`와 함께 올린다.
- 처음 설치: 운영자가 서버에서 `install-dba-agent.ps1 -RepoUrl <주소> -Controller <주소> -AgentEnv prod -Token <등록 토큰> -CaFingerprint <지문>`(`-Env`도 됨. 저장소 없이 `-ZipPath`, 지우기 `-Uninstall`). 스크립트가 SHA256을 확인하고, 파일을 놓고, ACL을 걸고, 서비스를 등록·시작한다. 그다음 등록은 Linux와 같다(DESIGN 3.1).
- 실행 파일 서명(Authenticode)은 하지 않는다. SHA256SUMS로 확인한다(*top MSI와 같은 수준).

### 3.3 자체 업데이트 (`agent_update`)

- 실행 중인 exe는 지울 수 없지만 이름은 바꿀 수 있다. agent가 새 zip을 받아 SHA256을 확인하고 → 지금 exe를 `dba-agent.exe.old`로 바꾸고 → 새 exe를 놓고 → 종료 코드 1로 끝낸다. 서비스 복구 설정이 새 exe로 다시 시작한다.
- 다시 뜬 agent가 heartbeat에 새 버전을 보고하면 Job이 성공하고 `.old`를 지운다. 5분 안에 보고가 없으면 다음 시작 때 `.old`로 되돌린다(Linux 6.6의 되돌리기와 같은 뜻).

### 3.4 인벤토리

- OS: Windows 버전·빌드, CPU, 메모리, 디스크(드라이브별 사용·남은 공간).
- MSSQL 인스턴스: 서비스 `MSSQLSERVER`·`MSSQL$<이름>`을 찾고 레지스트리(`HKLM\SOFTWARE\Microsoft\Microsoft SQL Server\Instance Names\SQL`)에서 버전·에디션·데이터 경로를 읽는다. 접속되면 `SERVERPROPERTY('ProductVersion'|'ProductUpdateLevel'|'Edition')`, DB 목록(이름·복구 모델·크기·상태)도.
- 설치 프로그램: 레지스트리 Uninstall 키에서 관리 대상 패키지(4.1)의 버전.
- 화면의 엔진 이름은 `mssql`, 버전은 `16.0.4175.1 (2022 CU19)`처럼 보인다.

### 3.5 Linux 전용 기능의 처리

| 기능 | Windows에서 |
| --- | --- |
| systemd 서비스 제어(exporter 중지·시작) | Windows 서비스 제어(`svc/mgr`) |
| dnf 패키지 | WindowsProvider(4장) |
| journal(OS 로그) | 이벤트 로그(7.4) |
| 파일백업 | 같은 틀. 대상 파일은 5.4 |
| 서버진단(pt-stalk) | 없음(WQ9). 정책 화면에서 Windows 서버는 "지원 안 함" |
| binlog·oplog | 없음. MSSQL은 로그 백업(5.2)이 같은 일 |

## 4. 패키지 (WindowsProvider, DESIGN 6.2)

### 4.1 관리 대상

| 저장소 ID | 형식 | 설치 | 서비스 |
| --- | --- | --- | --- |
| `windows-exporter0` | 벤더 MSI | `msiexec /i … /qn ENABLED_COLLECTORS=…` | `windows_exporter` :9182 |
| `sql-exporter0` | zip | `C:\Program Files\sql_exporter`에 풀고 서비스 등록, 설정 `C:\ProgramData\DBA\sql_exporter` | `sql_exporter` :9399 |
| `mssqltop0` | MSI(서명 없음) | `msiexec /i … /qn` | 없음 |
| `datadog-agent7` | 벤더 MSI | 업데이트만(처음 설치는 API 키가 필요해 사람이 함. Linux처럼 `conf.d`는 관리 안 함) | `datadogagent` |

- 받는 곳·확인은 rpmbuilder 스크립트(`msi-lib.ps1`·`install-*.ps1`)의 규칙을 Go로 옮긴다: `LATEST`로 최신을, `SHA256SUMS`로 해시를 확인하고, windows_exporter MSI는 서명이 없어 SHA256만 확인한다(rpmbuilder 스크립트와 같음). datadog-agent는 이 판에서 Windows 관리 대상에서 뺐다(15장).
- 버전 조회(`pkg_versions`)는 `windows/<ID>/SHA256SUMS`의 파일 이름에서 버전 목록을 만든다.
- 업데이트·삭제·중지·시작은 Linux 서버 수정 화면과 같은 Job을 쓴다.

### 4.2 sql_exporter 계정

- `dba_exporter` SQL 로그인(`VIEW SERVER STATE`, `VIEW ANY DEFINITION`, `CONNECT ANY DATABASE`)을 agent가 만들고 비밀번호를 escrow한 뒤 sql_exporter 설정의 접속 문자열에 넣는다(파일 ACL: SYSTEM·Administrators·서비스 계정). Linux의 mysqld_exporter와 같은 방식.

## 5. MSSQL 엔진

### 5.1 연결과 계정 (WQ3, WQ4)

- 원칙은 DESIGN 3.5.1 그대로: SQL 로그인과 비밀번호로 접속하고(Windows 인증 안 씀), 비밀번호는 agent가 만들고, escrow 먼저 하고 DB에 반영한다. 그래서 **혼합 인증 모드**가 필요하다(사전 확인에서 `SERVERPROPERTY('IsIntegratedSecurityOnly')=0`).
- **처음 연결(`mssql_adopt` Job)**: 이미 설치된 인스턴스에 agent 계정이 없으므로, 운영자가 한 번만 관리자 로그인(`sa` 등)을 넣는다. 이 값은 Job 인자에 남기지 않고 controller가 agent 공개키로 암호화해 넘긴다(DB복구의 비밀 전달과 같은 길). agent가 `dba_agent`를 만들고(무작위 32자) → escrow → `CREATE LOGIN … CHECK_POLICY=OFF`·역할 부여 → `secrets\mssql.cnf`에 쓴다. 관리자 비밀번호는 저장하지 않는다.
- `dba_agent` 권한은 **sysadmin**(추천). 백업·복구(`dbcreator`와 DB마다 `db_owner`), XE 세션 만들기(`ALTER ANY EVENT SESSION`), ERRORLOG 읽기(`securityadmin`), audit 파일 읽기(`CONTROL SERVER`)를 모두 쓰므로 나눠 줘도 sysadmin과 거의 같다.
- `secrets\mssql.cnf` 형식:

```ini
[dba_agent]
user=dba_agent
password=<무작위>
server=localhost          ; 이름 붙은 인스턴스는 localhost\INST01
```

- sqlcmd를 쓸 때는 비밀번호를 환경 변수 `SQLCMDPASSWORD`로 넘긴다(명령줄에 나오지 않음). agent 자신은 go-mssqldb로 직접 접속하므로 보통은 sqlcmd가 필요 없다.
- 서버마다 인스턴스는 하나다(WQ11). 기본 인스턴스든 이름 붙은 인스턴스(`SQLEXPRESS` 등)든 처음 찾은 하나를 관리하고, 둘 이상이면 `agent.yaml`의 `mssql.instance`로 고르게 하며 고르지 않으면 adopt를 막는다.

### 5.2 DB백업 (WQ5, WQ6)

| 종류 | 명령 | 주기(기본) | 대상 |
| --- | --- | --- | --- |
| 전체 | `BACKUP DATABASE [db] TO DISK='…\full\<id>\<db>.bak' WITH COMPRESSION, CHECKSUM, STATS=5` | 매일(정책 cron) | 모든 사용자 DB(+ `master`·`msdb`) |
| 로그 | `BACKUP LOG [db] TO DISK='…\log\<db>\<시각>.trn' WITH COMPRESSION, CHECKSUM` | 5분(RPO) | 복구 모델 FULL인 DB |
| 수동 | 전체와 같고 `COPY_ONLY` | 운영자 | 고른 DB 또는 전체 |

- 받은 파일은 agent가 S3에 올린다(Instance Role, `BACKUP TO URL`은 정적 키가 필요해 쓰지 않음, DESIGN 7.9). 배치는 다른 엔진과 같다:

```
backups/<env>/<hostname>/mssql/full/<backup_id>/manifest.json, <db>.bak …
backups/<env>/<hostname>/mssql/log/<db>/<YYYYMMDD>/<first_lsn>-<last_lsn>.trn
```

- manifest에 DB마다 `first_lsn`·`last_lsn`·`database_backup_lsn`·복구 모델·크기·`checkpoint_lsn`을 적는다(`msdb.dbo.backupset`에서 읽음). PITR 막대는 전체의 LSN과 로그 사슬이 끊기지 않은 구간이다.
- 저장 위치(로컬·S3·둘 다), 보존, 로컬 용량 상한은 다른 엔진과 같은 백업정책을 쓴다. 로컬만 고른 경우도 같은 디렉터리 배치.
- 복구 모델이 SIMPLE인 DB는 전체만 받고 PITR 막대에 "SIMPLE: 시점 복구 안 됨"을 보인다. 복구 모델은 agent가 바꾸지 않는다.
- **로그 사슬 지키기**: 로그 백업은 dba-agent만 해야 한다. 운영 서버에는 다른 백업 작업이 있다(WQ6). 그래서 PITR을 켤 때 사전 확인이 최근 7일 `msdb.dbo.backupset`에서 dba-agent가 만들지 않은 로그 백업(`type='L'`)을 찾으면 **켜기를 막고** 그 작업 이름(`msdb.dbo.sysjobs`의 단계 명령에 `BACKUP LOG`가 든 것)을 보여 준다. 운영자가 그 작업의 로그 백업을 끈 뒤 다시 켠다. 다른 도구(유지관리 계획, SQL Agent 작업, 백업 솔루션)가 로그 백업을 하면 사슬이 갈라진다. agent는 매번 `msdb.dbo.backupset`에서 자기가 만들지 않은 로그 백업을 찾으면 그 DB의 PITR을 "사슬 끊김"으로 표시하고 알림(warning)을 보낸다. 다른 도구의 **전체** 백업은 사슬을 끊지 않으므로 그대로 둔다(단 `COPY_ONLY`가 아니면 차등 백업 기준이 바뀌므로, 차등은 쓰지 않는다).
- 큰 DB(3TB): `BUFFERCOUNT`·`MAXTRANSFERSIZE`와 파일 나누기(`TO DISK=… , DISK=…` 4개)를 정책 옵션으로 둔다. 로컬 디스크가 모자라면 시작 전에 막는다(DB 크기 × 압축률 추정 0.4).

### 5.3 DB복구

| 방식 | 하는 일 |
| --- | --- |
| new-host | 다른 Windows 서버(같은 메이저 이상)에 `RESTORE DATABASE … WITH MOVE …, NORECOVERY` → 로그들 `RESTORE LOG … NORECOVERY` → 마지막에 `STOPAT='<시각>'`, `RECOVERY` |
| in-place | 같은 서버, 같은 이름. 먼저 꼬리 로그 백업(`BACKUP LOG … WITH NORECOVERY`)을 받아 둘지 고름(기본 받음), `ALTER DATABASE … SET SINGLE_USER WITH ROLLBACK IMMEDIATE` 후 복구. 과거 파일은 `…\old\<시각>\`로 옮겨 둠(MySQL in-place의 과거 데이터 디렉터리와 같음) |
| 다른 이름으로 | 같은 서버에 `<db>_restored_<시각>`으로 |
| restore_test | 예약으로 다른 이름 복구 → `DBCC CHECKDB … WITH NO_INFOMSGS` → 지움. 결과를 DB백업 목록의 "DB복구 시험"에 보임(D21 조건) |

- 사전 확인: 대상 버전 ≥ 원본 버전(MSSQL은 낮은 버전으로 복구 불가), 디스크 공간, 같은 이름 DB 있음(in-place 말고는 막음), 로그 사슬 연속, 목표 시각이 전체 백업 끝 이후.
- 로그인(서버 수준)은 DB에 들어 있지 않다. 복구 뒤 고아 사용자를 찾아 결과에 보이고(`sp_change_users_login 'Report'` 대신 `sys.database_principals`와 `sys.server_principals` 비교), 고치지는 않는다.
- prod in-place는 서버 이름 입력 확인(웹·dbactl 공통 규칙).

### 5.4 파일백업

- 대상 파일: sql_exporter 설정, windows_exporter 설정(있으면), `agent.yaml`. MSSQL 설정은 파일이 아니라 `sys.configurations`·`sys.databases` 옵션·트레이스 플래그(`DBCC TRACESTATUS`)라서, agent가 이것을 정렬된 텍스트 `mssql-config.txt`로 만들어 **가상 파일**로 같은 이력에 넣는다(바뀌면 새 사본, 옵션별 비교 가능). 복원은 가상 파일에는 없다(바뀐 값은 화면에서 보고 사람이 `sp_configure`).

## 6. 메트릭

- windows_exporter(:9182)와 sql_exporter(:9399)를 Prometheus가 긁는다. 기본 알림(DESIGN 9.3)에 Windows 항목을 더한다: 서비스 `MSSQLSERVER`·`MSSQL$<이름>` 멈춤(`DBAMSSQLServiceDown`), 디스크 90%(`DBAWindowsDiskUsageHigh`), 로그 백업 15분 넘게 없음(다른 엔진과 같은 `dba_pitr_lag_seconds{engine="mssql"}`, `DBAPITRLagHigh`), 로그 사슬 끊김(`dba_mssql_log_chain_broken{db}`, `DBAMSSQLLogChainBroken`).
- Grafana `dba-fleet` 대시보드에 Windows 행을 더한다(이름은 그대로).

## 7. 로그 수집 L6 (Windows 로컬)

[log-collection.md](log-collection.md) 3.3의 설계를 구현한다. 넣는 표와 fingerprint·digest 규칙은 Linux와 같다(LA44).

### 7.1 ERRORLOG·SQL Agent 로그 → `logs`

- 위치는 `SERVERPROPERTY('ErrorLogFileName')`에서 얻는다. 원본은 **UTF-16LE(BOM)**이라 읽으며 UTF-8로 바꾼다.
- 줄 머리 `2026-12-23 07:58:39.12 spid51 ` 또는 `Server`·`Logon`이 시각·출처다. 머리가 없는 줄은 앞 건에 이어 붙인다. `Error: 18456, Severity: 14, State: 8.` 같은 줄은 다음 줄과 한 건으로 묶어 `code=18456`을 꺼낸다.
- 회전(`sp_cycle_errorlog`, 재시작)은 `ERRORLOG`가 `ERRORLOG.1`로 이름이 바뀌는 것이다. inode 대신 Windows 파일 ID(`GetFileInformationByHandle`의 볼륨 번호 + 파일 번호)로 같은 파일을 알아보고, 과거 파일의 남은 부분을 마저 읽는다(Linux 파일 읽기와 같은 규칙).
- 로그인 실패(`Login failed for user …`, 18456)는 `FAILED_CONNECT`로 맞춘다(log-collection 12장). 급증 알림은 Linux와 같이 기본 꺼짐.
- SQL Agent 로그 `SQLAGENT.OUT`도 같은 방법(인코딩은 BOM으로 판단).

### 7.2 slow → `slow_queries` (WQ7)

- MSSQL에는 slow 로그 파일이 없다. XE 세션 `dba_agent_slow`를 만든다: `sql_batch_completed`·`rpc_completed`, `duration >= 1초`(정책 `slow_ms`), 대상 `event_file`(`<로그 디렉터리>\dba_agent_slow*.xel`, 파일 50MB × 4개, 자동 시작).
- agent가 `sys.fn_xe_file_target_read_file`로 읽고 위치는 (파일 이름, `file_offset`)로 둔다. 열: `duration_ms`, `cpu_ms`, `logical_reads`→`keys_examined`, `row_count`→`rows_sent`, 사용자·클라이언트·DB, 원문. fingerprint는 T-SQL에도 같은 규칙(값→`?`, `IN (…)` 묶기, 공백·주석 정리), 대괄호 이름 `[dbo].[t]`는 그대로 둔다.
- 세션은 로그수집 정책에서 slow를 켤 때 agent가 만들고, 끌 때 지운다(서버 설정을 바꾸는 일이라 감사로그에 남김).

### 7.3 audit (선택)

- MySQL과 같은 방침(LQ26): 설치 기본값 그대로, **agent가 audit을 켜지 않는다.** 서버에 이미 SQL Server Audit 파일 대상이 있으면 `sys.fn_get_audit_file`로 읽어 `query_events`에 넣는다(RDS MSSQL audit L2의 해석기를 그대로 씀).

### 7.4 이벤트 로그 → `logs` (WQ8)

- Windows Event Log API(`EvtSubscribe`/`EvtQuery`, `golang.org/x/sys/windows`로 `wevtapi.dll` 호출)로 읽고 XML로 받아 L2의 `windows_event_xml` 해석기를 그대로 쓴다(LA27).
- 범위(추천): System·Application의 경고·오류·위험, Security의 로그온 실패 4625(→ `FAILED_CONNECT`, 계정·주소). 로그온 성공 4624는 양이 너무 많아 넣지 않는다.
- 위치는 채널마다 `EventRecordID`(북마크). 처음 켤 때는 지금부터 읽는다(지난 것은 읽지 않음, Linux journal과 같음).

### 7.5 업로드와 겹침

- dba-agent가 로컬로 읽기 시작한 서버는 CloudWatch·S3 업로드 출처(L2)를 같은 종류에서 끈다(LA13). 수집 현황 화면에 "로컬로 바뀜"으로 보이고, 과거 업로드 설정(CloudWatch agent)은 운영자가 지운다.

## 8. controller·dbactl·웹

- 엔진 목록에 `mssql`을 더한다. OS 열에 `windows`가 보이고, 필터 `os:windows`.
- Job 타입: `mssql_adopt`(5.1)를 새로 두고, `backup`·`restore`·`restore_test`·`pkg_*`·`agent_update`·`conf_*`·`log_*`는 엔진·OS를 보고 agent가 고른다.
- 서버 수정 화면: Windows 서버는 엔진 줄에 "설치·업데이트는 이 화면에서 안 함"(WQ1)을 보이고 패키지(4.1)만 고른다. 패치 적용을 구현하면 "패치 적용"으로 바뀐다([mssql-patch.md](mssql-patch.md) 5.3).
- DB백업 화면: MSSQL은 DB 단위로 펼쳐 보이고(전체 백업 하나에 DB 여럿), PITR 막대는 DB마다.
- DB복구 화면: 방식에 "다른 이름으로"를 더하고 partial(테이블)은 숨긴다.
- 백업정책: MSSQL 줄에 로그 백업 주기(기본 5분), 파일 나누기 수, 대상 DB(전부·고름).
- `dbactl mssql adopt <host> [--instance INST01]`: 관리자 로그인을 터미널에서 숨김 입력으로 받는다.

## 9. 권한과 안전

- `mssql_adopt`은 그 env의 admin. 관리자 비밀번호는 Job·감사·로그에 남기지 않는다.
- in-place 복구, DB 지우기는 다른 엔진과 같은 prod 확인.
- agent는 복구 모델, 인증 모드, 서버 설정(`sp_configure`)을 바꾸지 않는다(slow용 XE 세션만 예외, 7.2).

## 10. 시험 방법 (WQ12)

| 무엇 | 어디서 |
| --- | --- |
| T-SQL(백업·복구·로그 사슬·XE·ERRORLOG 해석) | 이 PC의 Docker에 SQL Server 2022 컨테이너(`mcr.microsoft.com/mssql/server:2022-latest`, Linux판). 엔진 동작은 같고, 경로만 Linux식. 시험 코드는 경로를 인자로 받음 |
| Windows의 실제 MSSQL | 이 PC의 SQL Server Express(`MSSQL$SQLEXPRESS`, WQ12). 읽기(인스턴스 찾기·레지스트리·ERRORLOG 위치)부터 하고, 계정을 만들거나 설정을 바꾸는 시험은 그때 따로 허락을 받음 |
| Windows 서비스·ACL·이벤트 로그·파일 ID·업데이트 | 이 PC(Windows 11)에서 `go test`(콘솔 실행). 서비스 등록 시험은 관리자 권한이 필요해 따로 허락을 받음(2026-12-25 시험, 15.1) |
| 실제 Windows Server + MSSQL(2019·2022) | 따로 없음(WQ12: 이 PC). Windows Server에서의 확인은 운영 배포 때 |

## 11. 단계

| 단계 | 내용 | 통과 조건 |
| --- | --- | --- |
| W0 | Windows 서비스·경로·ACL, zip 배포·설치 스크립트, 등록·heartbeat·인벤토리(OS·인스턴스), `agent_update` | 이 PC에서 콘솔로 등록·heartbeat, 인벤토리에 Windows가 보임. 단위 시험 |
| W1 | `mssql_adopt`, `dba_agent`·`exporter` 계정, 인벤토리에 MSSQL DB 목록 | 컨테이너 MSSQL에 adopt, escrow 확인 |
| W2 | DB백업(전체·로그·수동), S3 업로드, manifest, 사슬 검사, 보존·용량 상한 | 컨테이너에서 전체 + 로그 3개, 다른 도구 로그 백업을 끼워 "사슬 끊김" |
| W3 | DB복구(new-host·in-place·다른 이름·시점), restore_test | 컨테이너 두 개 사이 복구, STOPAT 시각의 행 수 확인 |
| W4 | WindowsProvider(MSI·zip, 해시·서명 확인, 버전 조회, 서비스 제어) | 이 PC에서 시험 저장소로 설치 명령 만들기까지(실제 설치는 시험 서버) |
| W5 | L6: ERRORLOG·SQL Agent·XE slow·audit 읽기·이벤트 로그 | 컨테이너 ERRORLOG·XE, 이 PC 이벤트 로그를 ClickHouse(실습)에 넣음 |
| W6 | 웹·dbactl, 파일백업(가상 파일), 메트릭·알림, 문서 | 화면 그림(TestScreenshots), 매뉴얼·가이드 |

## 12. 바뀌는 설계 문서

- DESIGN: 6.2(WindowsProvider), 7.9를 이 문서로 연결, 3.5.2 MSSQL 줄(`exporter` 추가), 11.2-8 상태.
- log-collection.md: L6 상태, 3.3에 7장 연결.

## 13. 위험

- **로그 사슬 충돌**: 서버에 이미 로그 백업을 하는 작업이 있으면 그것을 꺼야 PITR이 된다(WQ6).
- **3TB DB**: 로컬 디스크에 전체 백업을 한 번 받을 공간이 있어야 한다. 없으면 S3로 바로 흘리는 방법(가상 장치 VDI)이 필요하고 그것은 이 판에서 하지 않는다.
- **실제 Windows Server 시험 서버가 없으면** 서비스·MSI 설치·업데이트는 실제 확인 없이 끝난다.

## 14. 정한 것 (2026-12-24)

WQ6·WQ11·WQ12는 답, 나머지는 추천대로 정했다.

| 번호 | 질문 | 정한 것 |
| --- | --- | --- |
| WQ1 | MSSQL 엔진 설치·CU 적용을 agent가 맡나 | **설치는 맡지 않음.** 이미 설치된 인스턴스를 관리. 설치 미디어가 rpmbuilder에 없고 서버가 10대 미만. CU 적용은 다음 판 → 2026-12-26 CU·GDR 적용을 맡기로 함([mssql-patch.md](mssql-patch.md)) → 2026-12-28 설치도 맡기로 함: rpmbuilder에 설치 미디어 저장소가 생김([mssql-install.md](mssql-install.md)) |
| WQ2 | dba-agent Windows 배포 형태 | **zip + `install-dba-agent.ps1`**, 저장소 `windows/dba-agent1/`. MSI는 만들지 않음 |
| WQ3 | 처음 연결 방법 | **`mssql_adopt` Job**: 관리자 로그인을 한 번 넣으면 agent가 `dba_agent`를 만듦(저장 안 함) |
| WQ4 | `dba_agent` 권한 | **sysadmin** |
| WQ5 | 백업 종류와 주기 | **전체 매일 + 로그 5분**(FULL 복구 모델 DB만), 차등 없음, 압축·CHECKSUM 켬, 수동은 COPY_ONLY |
| WQ6 | 지금 서버에 다른 백업 작업이 있나 | **있음.** 로그 백업은 dba-agent로 일원화(그 작업의 로그 백업을 끔), 다른 로그 백업이 있으면 PITR 켜기를 막음(5.2). 전체 백업 작업은 둬도 됨 |
| WQ7 | slow(XE 세션) | **로그수집 정책에서 켤 때만 만듦**, 기준 1초 |
| WQ8 | 이벤트 로그 범위 | **System·Application 경고 이상 + Security 4625**(4624 제외) |
| WQ9 | Windows 서버진단 | **이 판에서 안 함**(pt-stalk이 없음. DMV 묶음은 분석 서버 설계 때) |
| WQ10 | MSSQL 설정 이력 | **`mssql-config.txt` 가상 파일로 파일백업에 넣음**, 복원은 없음 |
| WQ11 | 한 서버에 인스턴스가 여럿인가 | **하나.** 서버마다 인스턴스 하나(5.1) |
| WQ12 | 실제 Windows Server 시험 서버 | **이 PC**(Windows 11, SQL Server Express)와 SQL Server 컨테이너 |

## 15. 구현 결과와 바뀐 것 (v1.1, 2026-12-24)

| 단계 | 구현 | 확인 |
| --- | --- | --- |
| W0 | Windows 서비스(`svc`), 경로·ACL(`secfile`), 로그 파일 회전, `install-dba-agent.ps1`, `dist.sh`의 zip, 인벤토리(OS·인스턴스), `agent_update`(exe 바꿔치기, 5분·3번 시작 안에 안 뜨면 되돌림) | 단위 시험, 이 PC 콘솔 실행, zip 해시 확인 |
| W1 | `mssql_adopt`(관리자 로그인은 agent 공개키로 봉인), `dba_agent` sysadmin, escrow 먼저 | 컨테이너 lab 시험, e2e `TestMSSQLAdopt` |
| W2 | 전체·로그·수동(COPY_ONLY) DB백업, S3, manifest의 DB별 LSN, 로그 사슬 검사, 보존 | lab 시험, e2e `TestMSSQLBackupPITR` |
| W3 | new-host·in-place·rename(다른 이름)·시점 복구, restore_test, 과거 DB(`<db>_before_restore_<시각>`) 정리 | 컨테이너에서 STOPAT 시각 행 수 확인 |
| W4 | WindowsProvider(`winpkg`): `LATEST`·`SHA256SUMS`, MSI·zip 설치, Uninstall 레지스트리 버전, 서비스 제어 | 가짜 저장소 시험, 이 PC 읽기 전용 시험 |
| W5 | L6: ERRORLOG·SQLAGENT.OUT(UTF-16LE, 파일 ID 회전), XE `dba_agent_slow`, audit(있을 때만), 이벤트 로그(wevtapi) | 컨테이너 XE·audit, 이 PC 이벤트 로그 |
| W6 | 웹(네이티브 DB백업, rename 복구, DB별 PITR 막대, 정책), 가상 파일 `mssql-config.txt`, 알림 4개, Grafana Windows 행 | 화면 그림, promtool |

구현하며 바뀐 것:

- **exporter 로그인 이름**: `exporter` → `dba_exporter`. 권한은 DB마다 `CONNECT` 대신 `CONNECT ANY DATABASE`(새 DB도 따로 손대지 않음).
- **`LATEST`**: rpmbuilder 저장소처럼 파일 이름이 아니라 버전만 적는다.
- **datadog-agent(Windows)**: 이 판에서 관리하지 않는다. 처음 설치에 API 키가 필요하고 Windows 서버가 적어 사람이 맡는다.
- **windows_exporter 서명**: rpmbuilder MSI에 서명이 없어 SHA256만 확인한다.
- **로그 사슬 지키기**: PITR 켜기를 막지 않는다. 다른 도구의 로그 백업을 찾으면 그 DB만 로그 백업을 멈추고 "사슬 끊김" 지표·알림(prod는 critical)을 낸다. 그 도구의 로그 백업이 7일 동안 없으면 다시 받는다. 지금 DB의 생애(`database_creation_date`) 안의 기록만 센다.
- **수동 DB백업**: 전체 백업이 한 번도 없던 DB는 COPY_ONLY가 아닌 전체로 받아 로그 사슬을 시작한다. 그 전에는 로그 백업을 기다린다.
- **로그 백업 주기**: 백업정책이 아니라 `agent.yaml`의 `mssql.log_every`(기본 5분).
- **로그 백업 나이 지표**: 새 이름 대신 다른 엔진과 같은 `dba_pitr_lag_seconds{engine="mssql"}`.
- **SQL Agent 로그 위치**: `msdb.dbo.sp_get_sqlagent_properties`의 `errorlog_file`, 없으면 ERRORLOG 옆 `SQLAGENT.OUT`. Express에는 SQL Agent가 없어 읽지 않는다.
- **이벤트 로그**: 구독(`EvtSubscribe`) 대신 5초마다 `EvtQuery`로 `EventRecordID`보다 큰 것을 읽는다. Security 채널은 관리자(서비스의 LocalSystem)만 읽힌다. 못 읽는 채널은 수집 현황에 이유를 보이고 나머지는 계속 읽는다.
- **7.5 업로드와 겹침(LA13)**: 수집 agent가 원격 출처(`skip_managed`)에서 dba-agent가 로컬로 읽는 종류를 건너뛴다(`mssql_error`·`mssql_agent`·`mssql_audit`, 이벤트 로그 `system`·`application`·`security` → `eventlog`). 수집 현황에 "건너뜀(로컬로 읽음)"으로 보인다. 서버의 CloudWatch agent 설정을 지우는 일은 운영자가 한다.
- **시험의 OS**: e2e 시험은 agent `Options.GOOS="linux"`로 돈다(Windows PC에서도 Linux agent처럼). Windows 동작은 lab·단위 시험으로 확인한다.

### 15.1 이 PC 관리자 시험 (2026-12-25)

허락을 받아 이 PC(Windows 11, Windows PowerShell 5.1)의 관리자 셸에서 시험했다. 시험용 controller(메모리 저장소, `127.0.0.1:38443`)와 시험 저장소(`http://127.0.0.1:38080/windows/dba-agent1/`, 9.0.0·9.0.1 zip)를 이 PC에 띄웠다.

| 시험 | 결과 |
| --- | --- |
| `install-dba-agent.ps1 -RepoUrl`로 설치 | `LATEST`·`SHA256SUMS` 확인, 폴더 ACL(SYSTEM·Administrators만), 서비스 `dba-agent`(LocalSystem, 자동 시작) 등록·시작. 처음 시도는 실패해 고침(아래) |
| 복구 설정 | `sc qfailure`: 10초·10초·60초 다시 시작, 86400초 뒤 초기화 |
| 등록·heartbeat·인벤토리 | 토큰으로 등록, `dbactl agent list`에 `windows/amd64`, 인스턴스 `mssql SQLEXPRESS 16.0.1230.4`(관리 안 함) |
| Security 이벤트 로그 | 관리자로 `TestEventLogSecurity`: 실패 로그인(4625)을 `query_events` `FAILED_CONNECT`(사용자, 클라이언트 `127.0.0.1`, retcode 4625)로 읽음. System·Application도 오류 없음 |
| `agent_update` 9.0.0 → 9.0.1 | exe 바꿔치기 → 종료 코드 1 → 복구 설정이 약 10초 뒤 9.0.1로 시작 → 작업을 이어 SUCCEEDED. `dba-agent.exe.old`는 지워짐 |
| `-Uninstall` | 서비스·`C:\Program Files\dba-agent` 지움, `C:\ProgramData\dba-agent`는 남김(시험 뒤 직접 지움) |

고친 것: 서비스 등록에 `sc.exe create binPath= "<exe>" -config "<yaml>"`를 쓰면 Windows PowerShell 5.1이 따옴표 든 인자를 잘못 나눠 `sc.exe`가 사용법만 찍고 실패했다. 새로 만들 때는 `New-Service`, 이미 있으면 `Win32_Service.Change`(서비스 API)로 경로·시작 방식·계정을 넣는다. 설명·복구 설정은 따옴표가 없어 그대로 `sc.exe`.

못 한 것: 실제 Windows Server + MSSQL 2019·2022 확인(시험 서버 없음, 운영 배포 때), WindowsProvider의 MSI 실제 설치(이 PC에 exporter를 깔지 않음, 가짜 저장소 시험까지).

### 15.2 전체 시험에서 찾아 고친 것 (2026-12-26, DESIGN v0.5.80)

시험 컨테이너에 앞선 시험의 DB가 쌓여 전체 DB백업이 길어지자 e2e `TestMSSQLBackupPITR`이 실패했고, 원인을 따라가 세 가지를 고쳤다.

| 문제 | 영향 | 고침 |
| --- | --- | --- |
| 로그 사슬(`mssqllog.Chain`)이 전체 DB백업이 **끝난** 뒤에 끝난 로그 백업만 셌다 | 전체 DB백업이 도는 동안 받은 로그 백업이 그 백업의 마지막 LSN을 담고 먼저 끝나면 사슬의 첫 고리가 빠져, PITR 범위가 없고 DB복구 사전 확인이 거절했다. 큰 DB(몇 시간짜리 전체 백업)에서는 늘 생긴다 | 전체 DB백업이 **시작한** 뒤에 끝난 로그 백업을 센다(같은 이름으로 다시 만든 DB의 과거 로그는 그 전에 끝나므로 여전히 빠짐). 컨트롤 서버 PITR 범위와 agent DB복구 둘 다. 단위 `TestKeyParseChain`에 경우 추가 |
| DB복구 postcheck가 서버의 **모든** DB가 ONLINE인지 봤다 | 다른 DB가 RESTORING(로그 전달 대기 서버, 다른 복구)이면 성공한 DB복구가 실패로 남았다 | 이 Job이 복구한 DB만 Run 끝에서 확인 |
| 가상 파일 `mssql-config.txt`의 기록을 컨트롤 서버가 `unknown engine`으로 거절했다 | MSSQL 설정 이력이 남지 않았고, 사본 키가 `config//`(이름 없음)였다 | `configfile.Name("mssql") = "mssql-config.txt"`. 복원 요청은 "파일이 아님(sp_configure)"으로 거절 |

- e2e 시험도 로그 백업이 목표 시각까지 올라올 때까지(최대 2분) 사전 확인을 기다리게 했다(고정 8초 대기에 기대지 않음).


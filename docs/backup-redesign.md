# DB백업·DB복구·스토리지 재설계

- 상태: v0.2 결정 확정 (2026-12-15, 15장). 1단계(종류·서버별 설정, 논리만) DESIGN v0.5.27, 2~5단계(저장 위치, 물리 DB백업, DB복구 화면, 스토리지 화면) DESIGN v0.5.28, 새 Job 화면 정리 v0.5.30, 로컬 용량 상한 v0.5.42. **본문은 지금 만든 대로 적는다.** 아직 없는 것과 일부러 뺀 것은 16장.
- 화면 예시: Design 캔버스 "dba-agent DB백업·DB복구·스토리지 화면 시안" (https://claude.ai/artifact/B4QYZupUcNaFhMg7HPeVKr, 작성자만 열람). 시안이라 지금 화면과 다른 곳이 있다(정책 탭 → 백업정책 메뉴 등).
- 관련: DESIGN 6.3(D15 도구 호환), 7.4·7.4.1(DB백업·정책), 7.5·7.8(DB복구), 8(저장 레이아웃·보존), [webui.md](webui.md) 6.4·6.6, [server-maintenance.md](server-maintenance.md) 8

v0.2에서 바뀐 것 (검토 의견)

| 의견 | 반영 |
|---|---|
| prod에서도 로컬 가능 | "로컬만"을 모든 env에서 허용(8.1) |
| DB백업은 기본 꺼짐, 필요할 때 설정 | 새 서버의 자동 DB백업은 꺼짐(7.3) |
| PITR도 DB백업처럼 따로 설정, 기본 꺼짐 | PITR 스위치를 따로 둠(6장) |
| 수동·자동 DB백업에 물리·논리 도구 선택 | 3.2, 4장, 5장 |
| 자동 DB백업에 전체·증분 | 5장(증분은 물리 도구만) |

## 1. 지금 문제

재설계(2026-12) 전의 문제와 바꾼 이유다. 모두 이 문서대로 바뀌었다.

- DB백업이 한 종류라 사람이 업그레이드 전에 받아 둔 DB백업도 GFS 보존으로 지워질 수 있었다 → 자동/수동(3장).
- 백업정책이 env 기본값 + 호스트 덮어쓰기였고 내장 기본값이 켜짐이었다. 등록만 해도 DB백업과 binlog 수집이 돌았다 → 서버마다 하나, 기본 꺼짐(7장).
- PITR이 백업정책에 묶여 따로 끌 수 없었다 → PITR 스위치(6장).
- 논리 도구뿐이라 큰 DB의 RTO가 길고 증분이 없었다 → 물리 도구(4장), 증분(5장).
- 저장 위치가 S3 버킷 하나였다 → 로컬·이름 붙인 S3 저장소(8장).
- DB복구가 "새 Job" 화면의 한 종류였고, 공간을 보는 화면이 없었다 → DB복구 화면(10장), 스토리지 화면(11장).

## 2. 바꾸는 것 한눈에

| 항목 | 이전 | 지금 |
|---|---|---|
| DB백업 종류 | 하나 | **자동**(서버 설정) / **수동**(사람) |
| 보존 | 모든 DB백업에 GFS | 자동만 GFS. **수동은 보존 없음, 사람이 지운다** |
| 도구 | 논리만 | DB백업마다 **논리**(mysqlsh·mongodump) 또는 **물리**(XtraBackup, MySQL만, 4장) |
| 자동 DB백업 방식 | 매일 전체 | **전체만** 또는 **전체 + 증분**(물리만) |
| PITR | 백업정책에 묶여 항상 켜짐 | **따로 켜고 끔, 기본 꺼짐** |
| 정책 단위·기본값 | env 기본 + 호스트, 내장 기본 켜짐 | **서버·엔진마다 하나, 기본 꺼짐** |
| 저장 위치 | S3 하나 | **로컬** / **S3**(이름 붙인 저장소) / **로컬 + S3**, 모든 env |
| DB복구 | 새 Job 화면의 한 종류 | **DB복구 화면** 3단계 + DB복구 이력 |
| 공간 | 없음 | **스토리지 화면** |
| 메뉴 | DB백업, 백업정책 | DB백업, DB복구, 스토리지, 백업정책(DB백업·파일백업·예약) |

## 3. DB백업 종류

### 3.1 자동 DB백업

- 서버의 DB백업 설정(7장)을 켜면 그 시각에 agent가 스스로 받는다(agent cron, controller가 멈춰도 마지막 설정으로 계속).
- 도구(논리·물리)와 방식(전체만·전체 + 증분)을 서버마다 고른다(4장, 5장).
- 보존 주기(GFS)가 적용되고 controller의 보존 정리가 지운다. 하나씩 지우는 것은 admin만 한다(15장 D5).
- 예약(`schedules`)의 `backup` 종류는 남아 있다. 예약이 만든 DB백업은 **수동**이고(메모가 없으면 "스케줄 <이름>"), 보존이 없다.

### 3.2 수동 DB백업

- 사람이 웹(`수동 DB백업…`, `/backups/new`) 또는 dbactl(`backup run --host <h> --note <이유>`)로 만든다. 변경·업그레이드 전, 이관 전처럼 남겨 둘 이유가 있는 시점에 쓴다.
- **보존 주기가 없다.** 사람이 지울 때까지 남는다. 서버의 자동 DB백업이 꺼져 있어도 만들 수 있다. 수동 DB백업은 binlog 보관을 붙잡지 않는다(D6).
- 만들 때 정하는 것

  | 항목 | 설명 |
  |---|---|
  | 서버·엔진 | 한 대 |
  | 도구 | **논리**(기본) 또는 **물리**(MySQL만, 서버에 XtraBackup이 있어야 한다) |
  | 위치 | S3(기본, `default` = agent 버킷 또는 이름 붙인 저장소) / 로컬(기본 경로 `/backup`) / 로컬 + S3 |
  | 메모 | 필수, 500자까지. 목록과 삭제 확인에 보인다 |
  | threads | 기본 4 |

- 수동 DB백업은 **항상 전체**다(웹·dbactl·API 모두. controller가 `level: incremental`을 거부하고, agent도 Job의 증분을 거부한다). 증분은 자동 DB백업 사슬에 기대는데, 자동 사슬은 보존 정리로 지워지므로 수동 증분이 깨질 수 있기 때문이다.
- 삭제: 목록에서 골라 `삭제`(`DELETE /v1/backups/{id}`, `dbactl backup delete`). 권한은 dev·stg operator, prod admin(D4). 감사 로그 `backup.delete`. S3 사본은 controller가 지우고, 로컬 사본은 `backup_delete` Job으로 agent가 지운다.
- 90일 넘은 수동 DB백업은 스토리지 화면의 "정리할 만한 것"에 뜬다. 자동으로 지우지 않는다.

## 4. DB백업 도구: 논리와 물리

### 4.1 엔진별 도구

| 엔진 | 논리 | 물리 |
|---|---|---|
| MySQL 8.4 | mysqlsh `util.dumpInstance` / `loadDump` | **Percona XtraBackup 8.4** (패키지 `percona-xtrabackup`, 저장소 `xtrabackup84`. MySQL 9.7은 `xtrabackup97`) |
| MySQL 9.7 | mysqlsh 9.7 | 9.7을 지원하는 XtraBackup 빌드가 나오면 추가 |
| MongoDB 8.3·9.0 | mongodump `--archive --gzip --oplog` | **없음.** 설정은 controller가, 수동 DB백업 Job은 agent가 거부한다(15장 D11) |

- XtraBackup은 서버와 **같은 시리즈**(메이저.마이너)여야 한다. 다르면 agent가 DB백업을 거부한다.
- 물리를 고른 설정은 그 서버 인벤토리에 XtraBackup 패키지가 있어야 저장된다. 없으면 "install it first (server edit)"로 거부한다(서버 수정의 도구 설치).

### 4.2 무엇이 다른가

| | 논리 | 물리 |
|---|---|---|
| 속도 | 덤프·적재가 느리다. 적재 뒤 인덱스 재생성이 RTO의 대부분 | 파일 복사라 빠르다(실측 전) |
| 크기 | 압축 덤프, 데이터보다 작다 | 데이터 파일 그대로(zstd 압축), 논리보다 크다 |
| 증분 | 없다(변경분은 PITR로 보완) | 있다(LSN 기준) |
| 운영 영향 | 긴 일관 스냅샷 트랜잭션(undo 증가, DESIGN 7.4) | 백업 잠금 잠깐, 디스크 읽기 부하 |
| DB복구 방식 | new-host · in-place · **partial** | new-host · in-place만(**partial 불가**) |
| PITR 기준 위치 | 덤프 메타데이터의 GTID | `xtrabackup_binlog_info`의 GTID·binlog 위치 |
| 검증 | mysqlsh checksum | prepare 성공 + DB복구 뒤 확인. restore_test 권장 |

- DESIGN D6("논리 DB백업만")은 "논리가 기본, 물리는 선택"으로 바뀌었다.
- 테이블 없는 MySQL: mysqlsh `dumpInstance`는 체크섬할 테이블이 없으면(스키마 없음, 빈 스키마, 뷰만) `Still in progress (LogicError)`로 실패한다. agent는 사용자 BASE TABLE이 없으면 그 덤프만 `checksum` 없이 받고, DB복구는 덤프의 `@.json` `checksum`을 따라 `loadDump`의 `checksum`을 정한다.

### 4.3 물리 DB백업 절차 (MySQL, XtraBackup)

1. 사전 확인: XtraBackup 설치와 시리즈(4.1). 여유 공간·redo 여유 확인은 없다(16장).
2. DB백업: `xtrabackup --backup --stream=xbstream --compress=zstd --parallel=N --extra-lsndir=…`. 출력을 10 GiB 조각(`data/part-000000.xbstream` …, 조각마다 sha256)으로 쓴다. S3면 agent가 직접 올리고(Instance Role, xbcloud는 쓰지 않는다), 로컬이면 로컬 경로에 같은 이름으로 쓴다. 로컬 + S3는 8.1.
3. 증분: 쓰는 위치에서 가장 최근 자동 물리 DB백업을 부모로 `--incremental-lsn=<부모 to_lsn>`을 쓴다(5.1).
4. manifest: 도구·버전, `method`, `level`(full·incremental), `parent_id`, `from_lsn`·`to_lsn`(`xtrabackup_checkpoints`), binlog 위치·GTID(`xtrabackup_info`), 조각 목록과 sha256.
5. DB복구: 사슬(전체 + 증분들)을 데이터 디렉터리 옆 작업 디렉터리에 풀고(`xbstream -x --decompress`), 마지막 것을 빼고 `--apply-log-only`로 prepare → mysqld 중지 → datadir·binlog 디렉터리를 `.before-restore-<시각>`으로 옮김 → `--move-back` → 기동. 계정은 데이터 파일에서 오므로 agent 계정은 init_file로 이 서버의 escrow 비밀번호로 맞춘다. 일부(partial) DB복구는 거부한다.

## 5. 자동 DB백업: 전체와 증분

### 5.1 방식

| 방식 (`mode`) | 도구 | 일정 |
|---|---|---|
| 전체만 (`full`) | 논리·물리 | `cron` 하나(기본 매일 03:00 Asia/Seoul) |
| 전체 + 증분 (`incremental`) | **물리만** | `cron`이 전체, `incr_cron`(기본 `0 */6 * * *`)이 증분 |

- 논리 도구에 증분을 고르면 controller가 거부한다("incremental backups are physical only").
- 증분은 **바로 앞 DB백업**(전체 또는 증분) 기준의 누적 사슬이다. 사슬이 `incr_max`(기본 13, 0~100)에 이르면 다음 회차를 전체로 받는다.
- 부모가 없으면(첫 회, 보존 정리, 가장 최근 자동 DB백업이 논리) 그 회차를 **전체로 받는다**.
- 전체와 증분 시각이 겹치면 전체만 받는다.

### 5.2 보존 (사슬 단위)

- GFS(일·주·월)는 S3 사본이 있는 자동 DB백업에 적용한다. 남길 DB백업을 고른 뒤 그 DB백업을 DB복구하는 데 필요한 **사슬 전체**(전체 + 앞 증분)를 함께 남긴다.
- 그래서 전체 DB백업은 그 뒤 증분이 하나라도 남아 있으면 지워지지 않는다. 지울 때는 증분부터 지운다.
- 로컬의 `local_keep`도 사슬 단위(최근 N개 전체와 그 증분)다(8.3).

## 6. PITR 설정

### 6.1 항목

PITR은 DB백업 설정 안의 스위치다(따로 표를 두지 않았다).

| 항목 | 기본값 | 설명 |
|---|---|---|
| PITR (`pitr`) | **꺼짐** | 켜면 binlog(MySQL)·oplog(MongoDB)를 계속 올린다 |
| 보관 (`binlog_days`) | 7일 | 이 기간이 지난 binlog·oplog는 지운다(6.3) |
| 위치 | — | **언제나 agent의 기본 버킷**(8.5). DB백업 위치가 로컬이어도 PITR을 켜면 버킷이 필요하다 |
| 올리는 주기 | 5분 | 설정 항목이 아니다. MySQL은 5분 고정, MongoDB는 agent.yaml `oplog_every` |

### 6.2 켜기 전 확인

켤 때 서버 설정(`log_bin`, `gtid_mode`, replica set 등)을 확인하는 단계는 없다(16장). 인벤토리에는 MySQL binlog 켜짐 여부만 있다. binlog는 install이 기본으로 켠다(`no_binlog`로 끔).

### 6.3 DB백업과의 관계

- PITR은 **기준이 되는 일관 전체 DB백업**(자동이든 수동이든)에서 출발한다. DB백업 화면의 PITR 막대(`GET /v1/pitr`)는 그 DB백업에서 시작해 binlog 번호(MySQL)·oplog 조각(MongoDB)이 끊기지 않고 이어지는 구간을 보인다.
- binlog 보존 정리는 `binlog_days`를 본다. 단 **보존 중인 자동 DB백업**이 PITR에 쓰는 binlog는 지우지 않는다. 수동 DB백업은 binlog를 붙잡지 않는다(D6).
- PITR을 끄면 수집을 멈추고, 이미 올린 binlog·oplog는 보관 기간이 지나면 지워진다.
- 지표 `dba_pitr_lag_seconds`와 알림은 PITR이 켜진 서버만 대상이다.

## 7. 서버별 설정 (DB백업 + PITR)

### 7.1 자동 DB백업 항목

키는 `(env, hostname, engine)`이다.

| 항목 | 기본값 | 설명 |
|---|---|---|
| 자동 DB백업 (`enabled`) | **꺼짐** | 켜야 아래 항목이 쓰인다 |
| 도구 (`method`) | 논리 | 논리 / 물리(MySQL, 도구가 있을 때) |
| 방식 (`mode`) | 전체만 | 전체만 / 전체 + 증분(물리만) |
| 전체 시각 (`cron`, `tz`) | `0 3 * * *` Asia/Seoul | 웹은 다음 실행 미리 보기, 유지관리 시간과 겹치면 서버 카드에 경고 |
| 증분 시각·최대 (`incr_cron`, `incr_max`) | `0 */6 * * *` · 13 | 전체 + 증분일 때 |
| 위치 (`location`, `storage`) | S3, 기본 버킷 | 로컬 / S3 / 로컬 + S3 (8장) |
| 로컬 경로 (`local_path`) | `/backup` | |
| 로컬 보존 (`local_keep`) | 최근 2개 사슬 | |
| 로컬 용량 상한 (`local_max_gb`) | 0(없음) | 8.3 |
| 보존 (S3) | 일 7 · 주 4 · 월 12 | 사슬 단위 GFS(5.2) |
| threads | 4 | 1~64 |
| PITR, binlog 보관 | 꺼짐, 7일 | 6장 |

### 7.2 어디서 바꾸나

- **백업정책 메뉴 → `DB백업`**(`/policies`): 모든 서버·엔진을 표 하나로(자동 DB백업·도구·방식, 실행 시각, 보존, 위치, PITR, 바꾼 사람). 행의 `설정`으로 한 대씩 고친다. 일괄 적용은 없다(16장).
- **서버 상세의 DB백업 카드**(엔진마다): 자동 DB백업·PITR 상태, 수동 DB백업 수, 마지막 성공, 다음 DB백업, `설정` 링크.
- dbactl: `backup policy list|show|set|unset`. PITR은 `backup policy set --pitr --binlog-days N`.
- API: `GET/PUT/DELETE /v1/backup-policies`, `GET /v1/backup-policies/effective`. agent는 `GET /v1/agents/{id}/backup-policy`로 받는다.

### 7.3 기본값과 새 서버

- 설정 행이 없는 서버는 **자동 DB백업 꺼짐, PITR 꺼짐**이다(`api.DefaultBackupPolicy`). 서버 목록에는 `DB백업 끔` 칩이 붙고, "DB백업 늦음·없음" 문제 표시는 자동 DB백업이 켜진 서버만 대상이다. 처음 켤 때 폼과 `backup policy set`의 빈 값도 이 내장 기본값에서 온다. controller 설정으로 env별 틀을 두지는 않는다.
- `backup policy unset`(`DELETE`)은 설정 행을 지워 기본값(꺼짐)으로 되돌린다.
- 기존 서버는 이전 때 그때 적용되던 값 그대로 켜짐으로 옮겼다(D3, 마이그레이션 0016).

### 7.4 권한

- 설정 바꾸기: 그 env의 operator. prod에서 자동 DB백업이나 PITR을 **끄는 것**(unset 포함)은 admin. 감사 로그 `backup_policy.put`·`backup_policy.delete`.

## 8. 저장 위치

### 8.1 세 가지

| 위치 | DB백업 데이터 | 좋은 점 | 한계 |
|---|---|---|---|
| **로컬** | `<local_path>/backups/<env>/<host>/<engine>/full/<backup_id>/` (S3 키와 같은 구조, `dba-agent` 소유) | 빠르다. S3가 없어도 된다 | 서버(디스크)를 잃으면 DB백업도 잃는다. 그 서버에서만 DB복구(8.4) |
| **S3** | `s3://<bucket>/<prefix>/backups/<env>/<host>/<engine>/full/<backup_id>/` | 서버를 잃어도 남는다. 다른 서버로 DB복구 | 큰 DB는 받는 시간이 RTO를 늘린다 |
| **로컬 + S3** | 로컬에 먼저 쓰고 S3로 복사한다(manifest는 마지막) | 같은 서버 DB복구는 로컬로, 서버를 잃으면 S3 | 로컬 디스크 필요 |

- **모든 env에서 로컬만을 허용한다.** 스토리지 화면의 서버별 표에 S3 사본이 없는 DB백업 수를 `로컬만 N` 칩으로 보인다.
- 로컬 + S3에서 복사가 실패하면 DB백업은 성공(로컬 사본)으로 남고 Job 메시지에 경고가 붙는다. 이미 올라간 S3 조각은 남을 수 있다.
- DB백업 하나에 위치별 사본이 manifest `copies`(위치, 저장소, 버킷, 경로, `deleted_at`·`deleted_by`)로 남는다. 사본이 모두 지워지면 DB백업이 `deleted`가 된다.

### 8.2 S3 저장소 (이름 붙인 위치)

- admin(모든 env)이 스토리지 화면 또는 `dbactl storage add`로 등록: 이름, 버킷, 리전, prefix, endpoint(호환 스토리지), 서버 측 암호화(`AES256`, `aws:kms` + KMS 키), 메모. `default`는 agent의 자기 버킷(agent.yaml `backup`)이고 등록하지 않는다.
- 자격증명은 agent의 Instance Role(DESIGN 3.4). 메타DB에 비밀을 두지 않는다.
- 접근 확인: 저장해도 자동으로 확인하지 않는다. 스토리지 화면의 `접근 확인…`이나 `dbactl storage check --host`로 서버 하나씩 `storage_check` Job(쓰기·읽기·지우기, 로컬이면 여유 공간도)을 보낸다.
- SSE·KMS 키는 agent가 직접 올리는 객체(물리 조각, MongoDB 아카이브, manifest)에 적용된다. mysqlsh 논리 덤프는 mysqlsh가 직접 올리므로 버킷 기본 암호화를 따른다.
- 쓰는 설정이나 남은 DB백업이 있으면 삭제할 수 없다.

### 8.3 보존

- S3: S3 사본이 있는 자동 DB백업에 사슬 단위 GFS(5.2). controller가 지운다(D9).
- 로컬: agent가 로컬에 쓴 DB백업이 끝날 때마다(자동·수동 모두) 정리한다.
  - 자동 DB백업의 최근 `local_keep`개 전체 사슬(기본 2)을 남기고 그보다 오래된 사슬을 지운다. 수동 DB백업은 지우지 않는다.
  - **용량 상한 `local_max_gb`**(엔진마다, 0=없음): `local_keep`을 먼저 적용한 뒤, 로컬 경로에서 이 서버·엔진의 DB백업이 차지하는 크기를 센다(수동 DB백업도 센다). 상한을 넘으면 오래된 자동 사슬(전체와 그 증분)부터 통째로, 증분부터 지운다. 가장 최근 전체 DB백업과 그 증분, 수동 DB백업은 지우지 않는다.
  - 상한은 DB백업이 성공한 뒤에만 계산하므로 지우기 전 잠깐 "상한 + DB백업 1개"만큼 차지할 수 있다. 새 DB백업 전에 지우면 그 DB백업이 실패했을 때 남는 것이 없을 수 있기 때문이다.
  - 엔진마다 따로 센다. 같은 경로를 쓰는 두 엔진의 합은 보지 않는다. 상한은 자동 DB백업 설정에만 있다. 수동 DB백업 Job은 `local_keep`만 적용한다.
  - 지워도 상한 아래로 내려가지 않으면 agent가 로그에 경고를 남기고, controller가 보존 주기마다 manifest `stored_bytes`를 더해 넘은 서버를 한 번 알린다(prod Critical, 그 밖 Warning). 다시 내려갈 때까지 반복하지 않는다.
  - 화면: 백업정책 수정의 `로컬 용량 상한 (GB, 0=없음)`, 스토리지 화면 설정 열(`로컬 /backup (2개, 최대 500GB)`). dbactl `backup policy set --local-max-gb`. 메타DB `backup_policies.local_max_gb`(0024).
- "로컬 + S3"에서 로컬 사본이 지워져도 S3 사본은 GFS로 남는다.
- 실패한 DB백업의 로컬 사본은 controller 보존 작업이 `backup_delete` Job으로 지운다.
- 수동 DB백업: 위치와 상관없이 보존 없음.

### 8.4 로컬 위치의 제약

- 로컬 DB백업은 **그 서버에서만** DB복구한다. 다른 서버로 DB복구하거나 restore_test에 쓰려면 `S3로 복사`(`POST /v1/backups/{id}/copy`, `dbactl backup copy`, `backup_copy` Job)한다.
- 로컬 여유 공간은 `storage_check` 결과로만 본다. DB백업 전 여유 공간 확인과 로컬 디렉터리 목록 보고는 없다(16장).

### 8.5 binlog·oplog의 위치

- 언제나 agent의 기본 버킷이다: `backups/<env>/<host>/mysql/binlog/<server_uuid>/`, `backups/<env>/<host>/mongodb/oplog/<replicaSetId>/`. 로컬로 복사하지 않는다.

## 9. DB백업 화면

- 위: `수동 DB백업…`(→ `/backups/new`), 시점 DB복구 가능 구간 막대(최근 7일).
- 종류 버튼: `전체` · `자동` · `수동`. 표 열: DB백업 ID, 서버, 종류, 위치, 상태, 시작, 걸린 시간, 크기, DB복구 시험, 설정(그때 엔진 설정 파일 사본의 sha, 파일백업 화면 링크).
- 설정은 백업정책 메뉴에서 바꾼다(7.2).
- 왼쪽 필터: 위치, 상태, env, 엔진, 서버.
- 새 Job 화면은 없앴다(v0.5.30). 수동 DB백업은 `/backups/new`, DB복구·DB복구 시험은 DB복구 화면에서만 만든다.

## 10. DB복구

### 10.1 흐름

```
① 원본과 시점              ② 대상과 방식                  ③ 사전 확인과 실행
 원본 서버                   ○ 같은 서버(in-place)           controller 확인(plan)
 ○ DB백업 하나 고르기            ○ 다른 서버(new-host)           → Job 사전 확인(agent)
 ○ 시점 고르기(PITR)          ○ 일부(partial, 논리 DB백업만)     prod: 서버 이름 → DB복구 시작
```

- ② 물리 DB백업이면 partial을 고를 수 없다.
- ③ `POST /v1/restores/plan`(dbactl `restore run --plan`)은 controller가 아는 것(DB백업·사본·사슬 완전성·대상·도구·방식·PITR 범위·권한)만 확인한다. 디스크와 엔진 상태는 Job의 사전 확인 단계에서 agent가 본다. DB백업의 서버 버전이 기록되지 않았으면 대상 버전 확인은 경고다.
- `POST /v1/jobs`도 restore·restore_test에 같은 확인을 강제한다(`dbactl job create`로 만들어도 건너뛰지 않는다).
- 실행하면 Job 상세로 간다. 단계: 받기 → (물리) 압축 해제·prepare / (논리) 적재 → binlog·oplog 적용 → 사후 확인.

### 10.2 DB복구 이력

- DB복구 화면 아래에 restore와 restore_test Job을 모아 보인다(따로 API를 두지 않고 Job 목록으로 만든다).
- in-place·new-host가 옮겨 둔 과거 데이터 디렉터리는 인벤토리 `old_dirs`로 보고되고, `restore_cleanup` Job으로 지운다. agent는 그 목록에 있는 경로만 지운다(operator, prod는 confirm).
- restore_test 결과는 DB백업의 `verified_at`에 남는다.

## 11. 스토리지 화면

- 요약 카드, 저장소 표(이름, 위치, 리전·암호화, DB백업 수, 크기, 30일 추세, 접근 확인, admin 추가·수정·삭제).
- 서버별 표: 서버, 엔진, 설정(위치·로컬 보존·상한), DB백업 수(`로컬만 N`), S3, 로컬, 마지막 DB백업.
- 정리할 만한 것: 90일 넘은 수동 DB백업, 실패한 DB백업, DB복구가 남긴 과거 데이터 디렉터리.
- 추세는 보존 작업이 하루 한 번 `storage_usage`에 남긴다. API `GET /v1/storages/usage?days=30`.

## 12. 데이터·API

| 대상 | 지금 |
|---|---|
| `backups` | `kind`(auto·manual), `note`, `created_by`, `deleted_by` 열(0016). 도구·유형·사슬은 manifest의 `method`, `level`, `parent_id`, `from_lsn`·`to_lsn` |
| 사본 | 표를 두지 않고 manifest `copies`. agent가 다시 보고해도 controller가 사본을 합친다(이미 지운 사본은 지운 채로). `copies`가 없는 예전 manifest는 기본 버킷의 S3 사본 하나로 본다 |
| `backup_policies` | 키 `(env, hostname, engine)`. `enabled`(기본 false), `method`, `mode`, `pitr_enabled`, `cron_expr`, `tz`, `threads`, `keep_*`, `binlog_days`, `location`, `storage`, `local_path`, `local_keep`, `local_max_gb`, `incr_cron`, `incr_max` (0010, 0016, 0017, 0024) |
| `storages` | `name`, `bucket`, `region`, `endpoint`, `prefix`, `sse`, `kms_key`, `note` (0017) |
| `storage_usage` | 일별 위치·서버·엔진별 DB백업 수·크기 (0017) |
| API | `GET/PUT/DELETE /v1/backup-policies`, `GET /v1/backup-policies/effective`, `GET /v1/backups`, `GET/DELETE /v1/backups/{id}`, `POST /v1/backups/{id}/copy`, `GET/PUT /v1/storages`, `DELETE /v1/storages/{name}`, `GET /v1/storages/usage`, `GET /v1/pitr`, `POST /v1/restores/plan`, `POST /v1/retention/run` |
| Job | `backup`(params `method`·`level`·`location`·`storage`·`local_path`·`note`; 늘 수동), `backup_delete`, `backup_copy`, `storage_check`, `restore_cleanup`. `restore`는 manifest의 `method`로 절차를 고른다 |
| D15 호환표 | 물리 도구는 `catalog.PhysicalTool`(MySQL ↔ `percona-xtrabackup`, 저장소는 `Tool.RepoFor`로 서버 메이저에 맞춤) |
| dbactl | `backup run --method logical|physical --location --storage --local-path --note`, `backup list|get|delete|copy|retention`, `backup policy list|show|set|unset`, `storage list|add|delete|check`, `restore run [--plan]`, `restore test` |

## 13. 바뀌는 원칙과 바꾸지 않는 것

- 바뀜: DESIGN D6 "논리 DB백업만" → "논리가 기본, 물리는 선택". PITR이 따로 켜고 끄는 스위치가 되고 기본 꺼짐. DB백업 기본 꺼짐. RPO 5분은 **PITR을 켠 서버**의 목표다(DESIGN 8.1).
- 그대로: 논리 도구 절차, S3 경로 구조(`backups/<env>/<host>/<engine>/...`), 권한 규칙(3.6), agent가 controller 없이 마지막 설정으로 계속 DB백업하는 것, restore_test.

## 14. 이전과 단계

모두 끝났다(DESIGN v0.5.27·v0.5.28).

- 이전(마이그레이션 0016): 서버마다 그때 적용되던 값으로 설정 행을 만들고 켜짐·PITR 켜짐으로 옮겼다(D3). env 기본 행은 지웠다(D9). 기존 DB백업은 모두 자동(D7), manifest에 `method`가 없으면 논리·전체로 본다.
- 단계: 1 종류·설정 분리(논리만) → 2 저장 위치 → 3 물리 DB백업(rpmbuilder에 XtraBackup 8.4 선행) → 4 DB복구 화면 → 5 스토리지 화면.

## 15. 결정

결정됨 (v0.2): D1 로컬 + S3 둔다 · D2 **모든 env 로컬 허용** · D4 수동 삭제 dev·stg operator, prod admin · D5 자동 DB백업 개별 삭제는 admin만 · D8 S3 저장소 여러 개 · D9 env 기본 정책 없앰 · D10 수동 만료일 없음 · DB백업·PITR 기본 꺼짐 · 수동·자동 모두 도구 선택 · 자동 전체·증분.

2026-12-15 아래 제안을 모두 채택했다.

| # | 질문 | 결정 |
|---|---|---|
| D3 | 기존 서버(지금 내장 기본값으로 DB백업·binlog가 켜져 있음)를 이전할 때 | **지금 상태 그대로 켜진 설정으로 옮긴다.** 새 서버부터 꺼짐. 이전 한 번으로 운영 중인 DB백업이 멈추면 위험하다. 이전 뒤 필요 없는 서버는 사람이 끈다 |
| D6 | 수동 DB백업이 binlog 보관을 붙잡게 할까 | 안 한다(보관 기간만) |
| D7 | 기존 DB백업의 종류 | 모두 자동·논리·전체 |
| D11 | MongoDB 물리 DB백업 | **1차는 논리만, 물리는 회색.** Community에는 실행 중 물리 DB백업 도구가 없다. 후보: (a) Percona Server for MongoDB로 바꾸고 PBM 물리, (b) `fsyncLock` + EBS 스냅샷(위치 모델 밖, AWS API 필요), (c) `fsyncLock` + 파일 복사(복사하는 동안 쓰기 멈춤, 작은 dev만) |
| D12 | MySQL 물리 도구 | **Percona XtraBackup.** MySQL Enterprise Backup은 상용, Clone 플러그인은 증분이 없고 로컬 디렉터리·원격 인스턴스로만 복제 |
| D13 | 증분 방식 | **누적 사슬(앞 DB백업 기준), 전체 사이 최대 13개.** 차등(항상 전체 기준)은 DB복구가 단순하지만 크기가 날마다 커진다 |
| D14 | 물리 DB백업의 S3 출력 | **agent 조각 업로더**(xbstream을 10GiB 객체로). xbcloud는 자격증명·재시도를 따로 관리해야 한다 |

## 16. 구현 메모 (2~5단계, DESIGN v0.5.28)

본문에 넣은 설계 변경(사본은 manifest `copies`, binlog·oplog는 기본 버킷, `pitr_policies` 없음, 저장소 접근 확인은 수동, 로컬 보존은 agent)은 2~5단계(DESIGN v0.5.28)에서 정했다. 로컬 용량 상한 `local_max_gb`는 2026-12-23 DESIGN v0.5.42(8.3).

아직 없는 것, 일부러 뺀 것

- DB백업 전 여유 공간 확인("직전 × 1.2"), XtraBackup의 redo 여유 확인.
- 인벤토리의 로컬 DB백업 디렉터리 목록. 그래서 기록과 디스크의 "불일치", "기록 없는 로컬 디렉터리"가 없다.
- binlog·oplog의 로컬 위치(8.5).
- PITR 켜기 전 서버 설정 확인(6.2), PITR 올리는 주기 설정.
- DB백업 설정 일괄 적용(여러 서버에 한 번에), `backup policy copy`.
- 서버 수정의 "변경 전 수동 DB백업"(`ChangeRequest.db_backup`은 거부된다). 파일백업의 "변경 전 파일백업"은 있다.
- 스토리지 화면의 구성 막대와 binlog·oplog 사용량.
- MongoDB 물리 DB백업(D11).
- 아직 리눅스 실기 확인 전: XtraBackup DB백업·증분·DB복구, mysqlsh 로컬 덤프, 물리 DB복구의 init_file 계정 재설정.

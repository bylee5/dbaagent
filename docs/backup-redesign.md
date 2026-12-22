# DB백업·DB복구·스토리지 재설계

- 상태: v0.2 결정 확정 (2026-12-15). 15장의 제안을 모두 채택. 1단계(종류·서버별 설정, 논리만) 구현됨 (DESIGN v0.5.27). 2~5단계(저장 위치, 물리 DB백업, DB복구 화면, 스토리지 화면) 구현됨 (DESIGN v0.5.28). 설계와 다르게 만든 것은 16장.
- 화면 예시: Design 캔버스 "dba-agent DB백업·DB복구·스토리지 화면 시안" (https://claude.ai/artifact/B4QYZupUcNaFhMg7HPeVKr, 작성자만 열람). 보드: DB백업(자동·수동·정책 탭, 수동 DB백업·삭제 확인 창), 서버별 DB백업·PITR 설정, DB복구 3단계, DB복구 이력, 스토리지(S3 저장소 추가 창)
- 관련: DESIGN 6.3(D15 도구 호환), 7.4·7.4.1(DB백업·정책), 7.5·7.8(DB복구), 8(저장 레이아웃·보존), [webui.md](webui.md) 6.4·6.6, [server-maintenance.md](server-maintenance.md) 8

v0.2에서 바뀐 것 (검토 의견)

| 의견 | 반영 |
|---|---|
| prod에서도 로컬 가능 | "로컬만"을 모든 env에서 허용. 경고 칩만 남김(8.1) |
| DB백업은 기본 꺼짐, 필요할 때 설정 | 새 서버의 자동 DB백업은 꺼짐(7.3) |
| PITR도 DB백업처럼 따로 설정, 기본 꺼짐 | PITR 설정을 DB백업과 분리(6장) |
| 수동 DB백업에 물리·논리 도구 선택 | 3.2, 4장 |
| 자동 DB백업에 물리·논리 도구 선택 | 4장, 5장 |
| 자동 DB백업에 전체·증분 | 5장(증분은 물리 도구만) |

## 1. 지금 문제

| 지금 | 불편 |
|---|---|
| DB백업은 한 종류다. 정책(agent cron) DB백업과 사람이 띄운 `backup` Job이 같은 목록에 섞이고, 둘 다 GFS 보존 주기로 지워진다 | 업그레이드 전에 받아 둔 DB백업이 다음 날 보존 계산에서 사라질 수 있다 |
| 백업정책은 env 기본값 + 호스트 덮어쓰기이고, 내장 기본값이 **켜짐**이다 | 서버를 등록하기만 하면 DB백업과 binlog 수집이 돈다. DB백업이 필요 없는 서버도 공간을 쓴다. 적용 값을 보려면 두 행을 합쳐 봐야 한다 |
| PITR(binlog·oplog 수집)은 백업정책의 일부라 따로 끄고 켤 수 없다 | DB백업은 하루 한 번이면 되는 서버도 binlog를 5분마다 올린다 |
| 도구는 논리 DB백업(mysqlsh, mongodump)뿐이다(DESIGN D6) | 큰 DB는 덤프·적재가 느려 RTO가 길다(1TB 넘으면 best effort, DESIGN 8.1). 증분이 없어 매일 전체를 받는다 |
| 저장 위치는 S3 버킷 하나뿐이다 | 로컬 디스크에 사본을 두는 운영을 할 수 없다. S3가 없는 환경에서 DB백업을 못 한다 |
| DB복구는 "새 Job" 화면의 한 종류다 | DB복구 가능 시점, 대상 조건, 다운타임을 실행 전에 볼 수 없다 |
| DB백업이 쓰는 공간을 보는 화면이 없다 | 어느 서버가 얼마를 쓰는지, 무엇을 지우면 되는지 모른다 |

## 2. 바꾸는 것 한눈에

| 항목 | 지금 | 바뀐 뒤 |
|---|---|---|
| DB백업 종류 | 하나 | **자동**(정책) / **수동**(사람) |
| 보존 | 모든 DB백업에 GFS | 자동만 GFS. **수동은 보존 없음, 사람이 지운다** |
| 도구 | 논리만 | DB백업마다 **논리**(mysqlsh·mongodump) 또는 **물리**(XtraBackup 등, 4장) |
| 자동 DB백업 방식 | 매일 전체 | **전체만** 또는 **전체 + 증분**(물리만) |
| PITR | 백업정책에 묶여 항상 켜짐 | **따로 설정, 기본 꺼짐** |
| 정책 단위·기본값 | env 기본 + 호스트, 내장 기본 켜짐 | **서버마다 하나, 기본 꺼짐**. 일괄 적용으로 편의를 메움 |
| 저장 위치 | S3 하나 | **로컬** / **S3**(이름 붙인 저장소) / **로컬 + S3**, 모든 env |
| DB복구 | 새 Job 화면의 한 종류 | **DB복구 화면** 3단계 + DB복구 이력 |
| 공간 | 없음 | **스토리지 화면** |
| 메뉴 | DB백업, 백업정책 | **DB백업, DB복구, 스토리지**, 일정 |

## 3. DB백업 종류

### 3.1 자동 DB백업

- 서버의 DB백업 설정(7장)을 켜면 그 시각에 agent가 스스로 받는다(지금처럼 agent cron, controller가 멈춰도 계속).
- 도구(논리·물리)와 방식(전체만·전체 + 증분)을 서버마다 고른다(4장, 5장).
- 보존 주기(GFS)가 적용되고, controller의 보존 정리가 지운다. 사람이 하나씩 지우지 않는다(예외 15장 D5).
- 일정(`schedules`)의 `backup` 종류는 서버별 정책과 겹치므로 없앤다(기존 일정은 이전 때 정책으로 옮김, 14장).

### 3.2 수동 DB백업

- 사람이 웹(`지금 DB백업`) 또는 dbactl(`backup run`)로 만든다. 변경·업그레이드 전, 이관 전처럼 남겨 둘 이유가 있는 시점에 쓴다.
- **보존 주기가 없다.** 사람이 지울 때까지 남는다. 서버의 자동 DB백업이 꺼져 있어도 만들 수 있다.
- 만들 때 정하는 것

  | 항목 | 설명 |
  |---|---|
  | 서버 | 한 대 |
  | 도구 | **논리** 또는 **물리**. 백업정책이 있으면 그 도구가 기본값, 없으면 논리. 엔진·버전에 물리 도구가 없으면 물리는 꺼져 있다(4.3) |
  | 위치 | 백업정책의 위치가 기본값(없으면 S3 `default`). 로컬·S3·둘 다 모두 고를 수 있다 |
  | 메모 | 필수. 목록과 삭제 확인에 보인다 |
  | threads·압축 | 도구 기본값 |

- 수동 DB백업은 **항상 전체**다. 증분은 기준 전체 DB백업에 기대는데, 자동 DB백업 사슬은 보존 정리로 지워지므로 수동 증분이 깨질 수 있기 때문이다.
- 삭제: 목록에서 골라 `삭제`. 확인 창에 메모·크기·위치·도구를 보여 주고 prod는 서버 이름을 입력한다. 권한은 dev·stg operator, prod admin(15장 D4). 감사 로그 `backup.delete`. 로컬 사본은 agent가 지운다.
- 90일 넘은 수동 DB백업은 스토리지 화면의 "정리 후보"에 뜬다. 자동으로 지우지 않는다.
- 서버 수정 요약 화면에 `변경 전 수동 DB백업 받기` 체크(엔진 업그레이드·삭제는 기본 체크). change의 첫 단계가 수동 DB백업이 되고 메모는 change ID와 내용으로 채운다.

## 4. DB백업 도구: 논리와 물리

### 4.1 엔진별 도구

| 엔진 | 논리 | 물리 |
|---|---|---|
| MySQL 8.4 | mysqlsh `util.dumpInstance` / `loadDump` (지금) | **Percona XtraBackup 8.4** (`xtrabackup --backup --stream=xbstream --compress=zstd`, DB복구는 `--prepare` + `--copy-back`) |
| MySQL 9.7 | mysqlsh 9.7 | 9.7을 지원하는 XtraBackup 빌드가 나오면 호환표(D15)에 추가. 그 전에는 물리 선택 불가 |
| MongoDB 8.3·9.0 | mongodump `--archive --gzip --oplog` (지금) | **Community에 실행 중 물리 DB백업 도구가 없다**(`$backupCursor`는 Enterprise, PBM 물리는 Percona Server for MongoDB 전용). 선택지는 15장 D11 |

- 물리 도구 패키지는 rpmbuilder에 **새로 넣어야 한다**(지금 없음). 저장소 ID 예: `pxb84`. 넣기 전까지 물리 선택지는 회색이다.
- 도구와 서버 버전의 짝은 지금처럼 호환표(D15)가 정한다. XtraBackup은 DB백업하는 서버보다 낮은 버전이면 안 된다.
- agent가 인벤토리에 설치된 DB백업 도구와 버전을 보고하고, 정책·수동 DB백업 화면은 그 서버에서 쓸 수 있는 도구만 켠다. 없으면 `설치…`(서버 수정의 도구 설치로 이동).

### 4.2 무엇이 다른가

| | 논리 | 물리 |
|---|---|---|
| 속도 | 덤프·적재가 느리다. 적재 뒤 인덱스 재생성이 RTO의 대부분 | 파일 복사라 빠르다. 3TB도 수 시간 안 DB복구 기대(실측으로 확정) |
| 크기 | 압축 덤프, 데이터보다 작다 | 데이터 파일 그대로(zstd 압축), 논리보다 크다 |
| 증분 | 없다(변경분은 PITR로 보완) | 있다(MySQL: LSN 기준 `--incremental-basedir`) |
| 운영 영향 | 긴 일관 스냅샷 트랜잭션(undo 증가, DESIGN 7.4) | `LOCK INSTANCE FOR BACKUP` 잠깐, 디스크 읽기 부하 |
| DB복구 방식 | new-host · in-place · **partial** | new-host · in-place만(**partial 불가**) |
| DB복구 대상 버전 | 같은 메이저면 된다 | 같은 메이저, 대상 mysqld가 DB백업한 버전 이상(서버가 기동 때 datadir 업그레이드) |
| PITR 기준 위치 | 덤프 메타데이터의 GTID | `xtrabackup_binlog_info`의 GTID·binlog 위치 |
| 검증 | mysqlsh checksum | `xtrabackup --prepare` 성공 + DB복구 뒤 확인. restore_test 권장 |

- DESIGN D6("논리 DB백업만")은 "논리가 기본, 물리는 서버별 선택"으로 바꾼다. MSSQL의 `BACKUP DATABASE` 예외(D21)는 그대로 물리 도구 하나로 본다.

### 4.3 물리 DB백업 절차 (MySQL, XtraBackup)

1. 사전 확인: 도구 버전(D15), 위치 여유 공간(직전 DB백업 × 1.2), `innodb_log_file_size`가 아닌 `innodb_redo_log_capacity` 기준 redo 여유(DB백업 중 redo가 덮이면 실패하므로 경고).
2. DB백업: `xtrabackup --backup --stream=xbstream --compress=zstd --parallel=N --target-dir=<임시>`. 출력은
   - S3: agent의 조각 업로더로 10GiB 단위 객체(`data/part-000000.xbstream`)로 올린다. 자격증명은 지금처럼 Instance Role(xbcloud는 쓰지 않는다).
   - 로컬: `<로컬 경로>/<backup_id>/`에 xbstream 파일로 쓴다.
   - 로컬 + S3: 로컬에 쓰고 agent가 올린다.
3. 증분: `--incremental-basedir` 대신 앞 DB백업의 `to_lsn`을 manifest에서 읽어 `--incremental-lsn=<to_lsn>`으로 받는다(앞 DB백업이 S3에만 있어도 된다). MySQL 8.4의 page tracking 컴포넌트가 켜져 있으면 쓴다(증분이 빨라짐).
4. manifest: 도구·버전, `kind`(full·incr), `parent_id`(증분의 앞 DB백업), `from_lsn`·`to_lsn`, binlog 위치·GTID, 조각 목록과 sha256.
5. DB복구: 사슬(전체 + 증분들)을 내려받아 `--decompress` → 전체 `--prepare --apply-log-only` → 증분을 순서대로 `--prepare --apply-log-only --incremental-dir` → 마지막 `--prepare` → mysqld 중지, datadir 이름 바꿔 보관(지금 재초기화와 같은 규칙) → `--copy-back` → 소유자 정리 → 기동. 계정은 데이터 파일에 그대로 있으므로 agent 계정 비밀번호를 escrow 값으로 맞춘다(3.5.4).

## 5. 자동 DB백업: 전체와 증분

### 5.1 방식

| 방식 | 도구 | 일정 |
|---|---|---|
| 전체만 | 논리·물리 | 전체 cron 하나(예: 매일 03:00) |
| 전체 + 증분 | **물리만** | 전체 cron(예: 일요일 03:00) + 증분 cron(예: 월~토 03:00, 또는 6시간마다) |

- 논리 도구에서는 "전체 + 증분"을 고를 수 없다. 화면에 "논리 DB백업에는 증분이 없습니다. 변경분은 PITR로 보완하세요"를 보인다.
- 증분은 **바로 앞 DB백업**(전체 또는 증분) 기준이다(차등이 아니라 누적 사슬). 사슬이 길어지면 DB복구가 느려지므로 증분은 전체 사이 최대 개수(기본 13)를 둔다. 넘으면 다음 회차를 전체로 받는다.
- 증분 시각에 기준 전체가 없거나(첫 회, 보존 정리, 실패) 앞 DB백업이 실패했으면 그 회차를 **전체로 받는다**. 결과에 "전체로 바뀜: 이유"를 남긴다.
- 전체와 증분 시각이 겹치면 전체만 받는다.

### 5.2 보존 (사슬 단위)

- GFS(일·주·월)는 **DB복구 지점**에 적용한다. 남길 DB복구 지점을 고른 뒤, 그 지점을 DB복구하는 데 필요한 **사슬 전체**(전체 + 그 지점까지의 증분)를 남긴다.
- 그래서 전체 DB백업은 그 뒤 증분이 하나라도 남아 있으면 지워지지 않는다. 지울 때는 사슬의 뒤에서부터(증분 → 전체) 지운다.
- 로컬 위치의 "최근 N개"도 사슬 단위(최근 N개 사슬)다.
- 목록과 스토리지 화면은 사슬을 묶어 보여 준다(전체 행 아래 증분 행).

## 6. PITR 설정

### 6.1 항목

| 항목 | 기본값 | 설명 |
|---|---|---|
| PITR | **꺼짐** | 켜면 binlog(MySQL)·oplog(MongoDB)를 계속 올린다 |
| 보관 | 7일 | 이 기간만큼 시점 DB복구가 가능하다(아래 규칙) |
| 위치 | DB백업과 같게 | 로컬 / S3 / 로컬 + S3. 자동 DB백업이 꺼져 있으면 직접 고른다 |
| 올리는 주기 | 5분 | 진행 중인 파일을 올리는 간격 = RPO. 1~15분 |

### 6.2 켜기 전 확인

agent가 인벤토리로 보고하는 서버 설정을 화면에서 확인하고, 맞지 않으면 켤 수 없다.

| 엔진 | 확인 | 맞지 않을 때 |
|---|---|---|
| MySQL | `log_bin=ON`, `gtid_mode=ON`, `binlog_format=ROW`, `binlog_encryption=OFF` | 설정 이력 화면 링크와 바꿀 값을 보여 준다(my.cnf는 사람이 바꾼다) |
| MySQL | `binlog_expire_logs_seconds` ≥ 올리는 주기 × 3 | 경고만 |
| MongoDB | replica set, oplog 기간 ≥ 올리는 주기 × 3 | replica set이 아니면 불가 |

### 6.3 DB백업과의 관계

- PITR은 **기준이 되는 전체 DB백업**(자동이든 수동이든, 논리든 물리든)에서 출발한다. PITR만 켜고 DB백업이 없으면 "기준 DB백업 없음: 아직 시점 DB복구를 할 수 없습니다"를 보이고, DB백업 설정 또는 `지금 DB백업`으로 안내한다.
- 시점 DB복구 가능 구간 = (보관 기간 안의 가장 오래된 기준 DB백업 시점) ~ (마지막으로 올린 binlog·oplog). 기준 DB백업보다 앞선 binlog는 쓸모가 없으므로 보관 기간 안이라도 그런 구간은 막대에 회색이다.
- binlog 보존 정리는 보관 기간만 본다. "가장 오래된 자동 DB백업이 필요로 하는 binlog는 지우지 않는다"는 지금 규칙은 **자동 DB백업이 켜진 서버에서만** 적용하고, 수동 DB백업은 binlog를 붙잡지 않는다(15장 D6).
- PITR을 끄면 수집을 멈추고, 이미 올린 binlog·oplog는 보관 기간이 지나면 지워진다(바로 지우지 않음).
- 지표 `dba_pitr_lag_seconds`와 알림은 PITR이 켜진 서버만 대상이다.

## 7. 서버별 설정 (DB백업 + PITR)

### 7.1 자동 DB백업 항목

| 항목 | 기본값 | 설명 |
|---|---|---|
| 자동 DB백업 | **꺼짐** | 켜야 아래 항목이 쓰인다 |
| 도구 | 논리 | 논리 / 물리(그 서버에 도구가 있을 때) |
| 방식 | 전체만 | 전체만 / 전체 + 증분(물리만) |
| 전체 시각 | 매일 03:00 KST | cron. 다음 실행 3개 미리 보기. 유지관리 시간과 겹치면 경고 |
| 증분 시각 | 전체가 없는 날 03:00 | 전체 + 증분일 때. 증분 최대 연속 개수 |
| 위치 | S3 `default` | 로컬 / S3 / 로컬 + S3 (8장) |
| 로컬 경로 | `/backup/<engine>` | 데이터 볼륨과 같으면 경고 |
| 보존 (S3) | 일 7 · 주 4 · 월 12 | 사슬 단위 GFS(5.2) |
| 보존 (로컬) | 최근 2개 사슬 | |
| threads·압축 | 4 · zstd | |
| 일관성(논리) | 일관 덤프 | dev만 `consistent:false` |

### 7.2 어디서 바꾸나

- **서버 상세의 DB백업 카드** → `설정`(서버 한 대). 카드에는 자동 DB백업·PITR 상태, 도구, 방식, 위치, 마지막 성공, 다음 DB백업, 시점 DB복구 가능 구간, 사용 공간.
- **DB백업 화면의 `정책` 탭**: 모든 서버의 설정을 표 하나로(자동 DB백업, 도구, 방식, 시각, 위치, 보존, PITR). 여러 대를 골라 `일괄 적용`(한 서버 설정 복사 또는 바꿀 항목만). 적용 전에 서버별 차이를 보여 준다. 도구가 없는 서버에는 물리를 적용하지 않고 건너뛴 이유를 보인다.
- dbactl: `backup policy show|set|copy <host>`, `pitr show|set <host>`.

### 7.3 기본값과 새 서버

- 새 서버는 **자동 DB백업 꺼짐, PITR 꺼짐**으로 등록된다. 서버 목록의 기능 칩은 `DB백업 꺼짐`이고, DB백업 없음 알림(DESIGN 9.3)은 **자동 DB백업이 켜진 서버만** 대상이다.
- 처음 켤 때 폼의 값은 controller 설정 `backup.defaults.<env>`(틀)에서 온다. 화면에서는 틀을 바꾸지 않는다.
- 기존 서버: 지금은 내장 기본값으로 모두 켜져 있다. 이전 때 어떻게 할지는 15장 D3.

### 7.4 권한

- 설정 바꾸기: 그 env의 operator. prod에서 자동 DB백업이나 PITR을 **끄는 것**은 admin + 서버 이름 입력.

## 8. 저장 위치

### 8.1 세 가지

| 위치 | DB백업 데이터 | 좋은 점 | 한계 |
|---|---|---|---|
| **로컬** | 서버의 로컬 경로(`/backup/mysql/<backup_id>/`) | 빠르다. S3가 없어도 된다 | 서버(디스크)를 잃으면 DB백업도 잃는다. 다른 서버로 DB복구, restore_test 불가(8.4) |
| **S3** | `s3://<bucket>/<prefix>/backups/...` | 서버를 잃어도 남는다. 다른 서버·env로 DB복구 | 큰 DB는 받는 시간이 RTO를 늘린다 |
| **로컬 + S3** | 로컬에 쓰고 agent가 S3로 올림. 로컬은 최근 N개 | 같은 서버 DB복구는 로컬로, 서버를 잃으면 S3 | 로컬 디스크 필요 |

- **모든 env에서 로컬만을 허용한다.** 로컬만 쓰는 서버에는 서버 목록·정책 표·DB백업 카드에 `로컬만` 경고 칩(툴팁 "서버를 잃으면 DB백업도 잃습니다")을 붙인다. prod에서 로컬만으로 바꾸면 저장 화면에서 한 번 더 확인한다.

### 8.2 S3 저장소 (이름 붙인 위치)

- admin이 스토리지 화면에서 등록: 이름, 버킷, 리전, prefix, endpoint(호환 스토리지), 서버 측 암호화(SSE-S3, SSE-KMS), 메모. 처음에는 controller 설정 `backup.bucket`이 `default`로 들어간다.
- 자격증명은 agent의 Instance Role(DESIGN 3.4). 저장하면 controller가 각 agent에 접근 확인 Job(작은 객체 쓰기·읽기·지우기)을 보내 결과를 표에 보인다.
- 쓰는 설정·DB백업이 있으면 삭제할 수 없다.

### 8.3 보존

- S3: 자동 DB백업에 사슬 단위 GFS(5.2).
- 로컬: 자동 DB백업 최근 N개 사슬. 용량 상한(`local_max_gb`, 엔진마다, 0=없음)을 두면 넘을 때 오래된 사슬부터 더 지운다(16장). "로컬 + S3"에서는 로컬 사본이 지워져도 S3 사본은 GFS로 남는다(DB백업 하나에 위치별 사본, 12장 `backup_copies`).
- 수동 DB백업: 위치와 상관없이 보존 없음.
- S3는 controller가 지우고, 로컬은 agent에 `backup_delete` Job을 보낸다.

### 8.4 로컬 위치의 제약

- 로컬 DB백업은 **그 서버에서만** DB복구한다. 다른 서버로 DB복구하거나 restore_test에 쓰려면 `S3로 복사`(agent가 올림)한다.
- agent가 인벤토리에 로컬 경로의 여유 공간과 DB백업 디렉터리 목록을 보낸다(6시간마다, DB백업이 끝날 때마다). 기록과 디스크가 다르면 스토리지 화면에 "불일치".
- DB백업 전 여유 공간이 직전 DB백업(물리는 직전 전체) × 1.2보다 작으면 시작하지 않고 실패로 남긴다.

### 8.5 binlog·oplog의 위치

- PITR 설정의 위치를 따른다(6.1). 로컬이면 같은 수집기가 `<로컬 경로>/binlog/<server_uuid>/`에 복사한다.

## 9. DB백업 화면

- 위: `지금 DB백업`, 시점 DB복구 가능 구간 막대(**PITR이 켜진 서버만**, 꺼진 서버는 "PITR 꺼짐 · DB백업 시점으로만").
- 탭
  - **자동**: DB백업 ID, 서버, 상태, 도구(`논리 mysqlsh`·`물리 xtrabackup`), 유형(`전체`·`증분`, 증분은 앞 DB백업 아래 들여쓰기), 위치, 시작·걸린 시간, 크기, 보존(`일`·`주`·`월`, `사슬 유지`, `삭제 예정`), DB복구 시험.
  - **수동**: DB백업 ID, 서버, 메모, 도구, 만든 사람, 나이(90일 넘으면 노랑), 위치, 크기. 여러 개 골라 `삭제`.
  - **정책**: 7.2의 표와 일괄 적용.
- 행의 `DB복구…`는 DB복구 1단계로 원본·DB백업을 채워 간다.
- 왼쪽 필터: 서버, env, 엔진, 상태, 도구, 유형, 위치, DB복구 시험, 기간.

## 10. DB복구

### 10.1 흐름

```
① 원본과 시점              ② 대상과 방식                  ③ 사전 확인과 실행
 원본 서버                   ○ 같은 서버(in-place)           엔진·도구 버전 · 디스크
 ○ DB백업 하나 고르기            ○ 다른 서버(new-host)           위치 접근 · 사슬 완전성
 ○ 시점 고르기(PITR 켜짐만)     ○ 일부(partial, 논리 DB백업만)     binlog 연속 · env 규칙
   → 쓸 사슬 + binlog 범위                                    예상 시간 · 다운타임
                                                             prod: 서버 이름 → DB복구 시작
```

- ① 시점: 그 시점을 덮는 가장 가까운 앞 DB복구 지점(물리 증분 포함)과 적용할 binlog 범위를 보여 준다. 물리 증분이면 "전체 1 + 증분 3 적용". `가장 최근 DB복구 가능 시각` 버튼. PITR이 꺼진 서버는 DB백업 고르기만.
- ② 물리 DB백업이면 partial을 끈다("물리 DB백업은 인스턴스 전체만 DB복구합니다"). 대상 목록에 엔진·버전 조건(물리는 대상 mysqld ≥ DB백업 버전), 데이터 유무, 디스크를 보인다.
- ③ controller가 `restore` dry-run(`POST /v1/restores/plan`)으로 대상 agent의 확인을 받아 표로 보인다. 물리면 도구 버전, 사슬 완전성(모든 조각 manifest 존재), prepare 공간(압축 해제 크기 × 1.1)도 확인한다.
- 실행하면 Job 상세로 간다. 단계: 받기 → (물리) 압축 해제·prepare / (논리) 적재 → binlog·oplog 적용 → 사후 확인.

### 10.2 DB복구 이력

- restore와 restore_test를 모아 보인다: 시작, 종류, 원본 → 대상, DB복구 지점, 도구, 방식, 걸린 시간(처리량), 결과, 남은 것, 요청자.
- in-place가 옆에 남긴 옛 데이터 디렉터리를 보이고 `지우기`(operator, prod는 admin + confirm).
- restore_test 결과는 지금처럼 DB백업의 `verified_at`에 남는다. 도구별 처리량을 따로 낸다(RTO 표를 도구별로 다시 잡는 근거).

## 11. 스토리지 화면

- 요약 카드: 전체 사용량, S3 저장소별 사용량, 로컬 위치 서버 수와 가장 빠듯한 여유 공간, 다음 보존 정리.
- 구성 막대: 자동 전체 · 자동 증분 · 수동 · binlog/oplog · 로컬 사본. 30일 추이.
- 저장소 표: 이름, 종류, 위치, 쓰는 서버, 사용량, 접근 확인. admin `S3 저장소 추가`.
- 서버별 표: 서버, 도구, 위치, 자동(사슬 수·크기), 수동, binlog·oplog, 로컬 여유 공간, 30일 증가.
- 정리 후보: 90일 넘은 수동 DB백업, 실패한 DB백업 조각, DB복구 전 옛 데이터, 기록 없는 로컬 디렉터리.

## 12. 데이터·API

| 대상 | 바뀌는 것 |
|---|---|
| `backups` | `kind`(auto·manual), `tool`(logical·physical, 도구 이름·버전은 manifest), `level`(full·incr), `parent_id`, `note`, `created_by`, `deleted_by` |
| `backup_copies` (새) | `backup_id`, `location`(storage 이름 또는 `local`), `path`, `stored_bytes`, `created_at`, `deleted_at` |
| `backup_policies` | 키 `(hostname, engine)`. `enabled`(기본 false), `tool`, `mode`(full·full_incr), `full_cron`, `incr_cron`, `incr_max`, `location`, `local_path`, `storage`, `local_keep`, `local_max_gb`, `compression` |
| `pitr_policies` (새) | `(hostname, engine)`, `enabled`(기본 false), `days`, `location`, `local_path`, `storage`, `interval` |
| `storages` (새) | `name`, `bucket`, `region`, `prefix`, `endpoint`, `sse`, `kms_key`, `note` |
| `storage_usage` (새) | 일별 위치·서버·분류별 합계 |
| API | `GET/PUT /v1/agents/{host}/backup-policy`, `GET/PUT /v1/agents/{host}/pitr`, `POST /v1/backup-policies/apply`, `DELETE /v1/backups/{id}`, `POST /v1/backups/{id}/copy`, `GET/POST/DELETE /v1/storages`, `GET /v1/storage/usage`, `POST /v1/restores/plan`, `GET /v1/restores`, `POST /v1/restores/{id}/cleanup` |
| Job | `backup`에 `kind`·`note`·`tool`·`level`·`location`, 새 `backup_delete`, `backup_copy`, `storage_check`, `restore_cleanup`. `restore`는 manifest의 `tool`로 절차를 고른다 |
| agent | XtraBackup 실행·증분 LSN·xbstream 조각 업로드·사슬 DB복구, 로컬 출력, PITR 설정 분리(수집기 켜고 끄기), 인벤토리에 DB백업 도구·PITR 전제 설정·로컬 공간 |
| D15 호환표 | 물리 도구 행 추가(MySQL 8.4 ↔ XtraBackup 8.4) |
| dbactl | `backup run --tool logical|physical --note`, `backup delete|copy`, `backup policy show|set|copy`, `pitr show|set`, `storage list|add|check`, `restore plan` |

## 13. 바뀌는 원칙과 바꾸지 않는 것

- 바뀜: DESIGN D6 "논리 DB백업만" → "논리가 기본, 물리는 선택". PITR이 DB백업과 분리되고 기본 꺼짐. DB백업 기본 꺼짐. RPO 5분은 **PITR을 켠 서버**의 목표가 된다(DESIGN 8.1 표를 고침).
- 그대로: 논리 도구 절차, S3 경로 구조(`backups/<env>/<host>/<engine>/...`), 권한 규칙(3.6), agent가 controller 없이 마지막 설정으로 계속 DB백업하는 것, restore_test.

## 14. 이전과 단계

0. **선행**: rpmbuilder에 XtraBackup 8.4 패키지(물리 단계 전까지). 사용자 작업.
1. **이전(메타DB)**: 서버마다 지금 적용 값을 서버 설정 행으로 만든다(켜짐 여부는 D3). binlog 설정은 `pitr_policies`로 옮긴다. 기존 DB백업은 모두 `kind=auto`, `tool=logical`, `level=full`(D7). `backup` 일정은 정책과 합치거나 경고.
2. **1단계: 종류·설정 분리** — 수동/자동, 수동 삭제, 서버별 백업정책(기본 꺼짐), PITR 설정 분리, DB백업 화면 탭, 일괄 적용. 논리 도구만.
3. **2단계: 저장 위치** — 로컬·S3·둘 다, 이름 붙인 S3 저장소, 로컬 보존, S3로 복사.
4. **3단계: 물리 DB백업** — XtraBackup 전체, 그다음 증분과 사슬 보존·DB복구. D15 갱신.
5. **4단계: DB복구 화면** — dry-run, 3단계 화면, DB복구 이력, 옛 데이터 지우기.
6. **5단계: 스토리지 화면**.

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

설계와 다르게 만든 것, 아직 없는 것.

- **사본 기록**: `backup_copies` 표 대신 manifest의 `copies`(위치, 저장소, 버킷, 경로, `deleted_at`·`deleted_by`)에 둔다. manifest가 DB백업 행의 JSON이라 agent가 다시 보고해도 controller가 사본을 합치고(이미 지운 사본은 지운 채로) 상태·Job ID를 지킨다. 사본이 모두 지워지면 DB백업이 `deleted`가 된다. `copies`가 없는 예전 manifest는 기본 버킷의 S3 사본 하나로 본다.
- **binlog·oplog 위치**: 8.5와 달리 언제나 agent의 기본 버킷이다. DB백업 위치가 로컬이어도 PITR을 켜면 기본 버킷이 필요하다. `pitr_policies` 표는 만들지 않았다(1단계처럼 DB백업 설정의 `pitr` 스위치).
- **둘 다(both)**: 로컬에 먼저 쓰고 S3로 복사한다(manifest는 마지막). 복사가 실패하면 DB백업은 성공(로컬 사본)으로 남고 Job 메시지에 경고가 붙는다. 이미 올라간 S3 조각은 남을 수 있다.
- **로컬 보존**: 자동 DB백업의 최근 `local_keep`개 전체 사슬(기본 2)을 남기고 agent가 DB백업 뒤 지운다. 수동 DB백업은 남긴다. 실패한 DB백업의 로컬 사본은 보존 작업이 `backup_delete` Job으로 지운다.
- **로컬 용량 상한 (`local_max_gb`, DESIGN v0.5.42)**: 백업정책 항목. 0(기본)은 상한 없음.
  - agent가 DB백업 뒤 `local_keep` 규칙을 먼저 적용한다.
  - 그다음 로컬 경로에서 이 서버·엔진의 DB백업이 차지하는 크기를 센다. 수동 DB백업도 센다.
  - 상한을 넘으면 오래된 자동 사슬(전체와 그 증분)부터 통째로 지운다. 증분부터 지워서 중간에 실패해도 증분만 남지 않는다.
  - 가장 최근 전체 DB백업과 그 증분, 수동 DB백업은 지우지 않는다.
  - 상한은 백업이 성공한 뒤에만 계산한다. 지우기 전에 잠깐 "상한 + DB백업 1개"만큼 차지할 수 있다. 새 DB백업 전에 지우면 실패했을 때 남는 DB백업이 없을 수 있기 때문이다.
  - 엔진마다 따로 센다. 같은 경로를 쓰는 두 엔진의 합은 보지 않는다.
  - 자동 DB백업 설정에만 적용한다. 수동 DB백업 Job은 `local_keep`만 적용한다.
  - 지운 것으로도 상한 아래로 내려가지 않으면 agent가 로그에 경고를 남긴다. controller는 보존 주기마다 기록(manifest `stored_bytes`)을 더해 넘은 서버를 한 번 알린다(prod Critical, 그 밖 Warning). 다시 내려갈 때까지 같은 알림을 반복하지 않는다.
  - 화면: 백업정책 수정의 `로컬 용량 상한 (GB, 0=없음)`, 스토리지 화면 설정 열(`로컬 /backup (2개, 최대 500GB)`). dbactl `backup policy set --local-max-gb`. 메타DB `backup_policies.local_max_gb`(0024).
- **S3 보존**: S3 사본이 있는 DB백업만 GFS에 든다. 남는 증분의 앞 사슬(전체·앞 증분)은 함께 남기고, 지울 때는 증분부터 지운다.
- **저장소 등록 후 접근 확인**: 자동으로 모든 agent에 보내지 않는다. 스토리지 화면의 `접근 확인…`이나 `dbactl storage check --host`로 서버 하나씩 `storage_check` Job을 보낸다.
- **로컬 여유 공간**: 접근 확인 결과에 나오고, DB백업 전 "직전 × 1.2" 확인은 아직 없다(8.4). 인벤토리에 로컬 DB백업 디렉터리 목록을 보내지 않아 "불일치"와 "기록 없는 로컬 디렉터리"는 없다.
- **S3 암호화 옵션**: 이름 붙인 저장소의 SSE·KMS 키는 agent의 S3 업로드(물리 조각, MongoDB 아카이브, manifest)에 적용된다. mysqlsh 논리 덤프는 mysqlsh가 직접 올리므로 버킷 기본 암호화를 따른다.
- **물리 DB백업**: MySQL만(MongoDB 물리는 거부). `xtrabackup --backup --stream=xbstream --compress=zstd`를 10 GiB 조각(`part-00000` …, 조각마다 sha256)으로 올리고, `--extra-lsndir`의 `xtrabackup_checkpoints`·`xtrabackup_info`에서 LSN과 binlog 위치(GTID)를 읽는다. 증분은 기본 저장소에서 가장 최근 자동 물리 DB백업을 부모로 `--incremental-lsn`을 쓴다. 사슬이 `incr_max`에 이르면 전체를 받는다.
- **물리 DB복구**: 사슬을 데이터 디렉터리 옆 작업 디렉터리에 풀고(`xbstream -x --decompress`), 마지막 것을 빼고 `--apply-log-only`로 prepare, mysqld를 멈추고 datadir·binlog 디렉터리를 `.before-restore-<시각>`으로 옮긴 뒤 `--move-back`. agent 계정은 init_file로 이 서버의 비밀번호로 맞춘다. 일부 DB복구는 거부한다.
- **DB복구 사전 확인**: `POST /v1/restores/plan`은 controller가 아는 것(DB백업·사본·사슬·대상·도구·방식·PITR 범위·권한)만 확인한다. 디스크와 엔진 상태는 Job의 사전 확인 단계에서 agent가 본다.
- **DB복구 이력**: `GET /v1/restores` 대신 Job 목록(restore, restore_test)으로 만든다. 옛 데이터 디렉터리는 인벤토리 `old_dirs`로 보고되고, `restore_cleanup` Job은 그 목록에 있는 경로만 지운다(operator, prod는 confirm).
- **스토리지 화면**: 요약 카드, 저장소 표(사용량, 30일 추세, 접근 확인, admin 추가·수정·삭제), 서버별 표, 정리 후보(90일 넘은 수동 DB백업, 실패한 DB백업, 옛 데이터 디렉터리). 구성 막대와 binlog·oplog 사용량은 아직 없다. 사용량 API는 `GET /v1/storages/usage?days=30`.
- **로컬 경로**: `<local_path>/backups/<env>/<host>/<engine>/full/<backup_id>/`(S3 키와 같은 구조), 디렉터리는 `dba-agent` 소유.
- **테이블 없는 MySQL**: mysqlsh `dumpInstance`는 체크섬할 테이블이 없으면(스키마 없음, 빈 스키마, 뷰만) `Still in progress (LogicError)`로 실패한다. agent는 사용자 BASE TABLE이 없으면 그 덤프만 `checksum` 없이 받고, DB복구는 덤프의 `@.json` `checksum`을 따라 `loadDump`의 `checksum`을 정한다(없는 덤프에 켜면 loadDump가 거부한다).
- **새 Job 화면 정리 (DESIGN v0.5.30)**: 새 Job 화면을 없앴다. 수동 DB백업은 `/backups/new`, DB복구·DB복구 시험은 DB복구 화면에서만 만든다. `POST /v1/jobs`가 restore·restore_test에도 DB복구 사전 확인을 강제한다(예전에는 plan 엔드포인트에서만 확인해 `dbactl job create`나 새 Job 화면으로 만들면 건너뛰었다). DB백업의 서버 버전이 기록되지 않았으면 대상 버전 확인은 오류가 아니라 경고다.
- **아직 리눅스 실기 확인 전**: XtraBackup DB백업·증분·DB복구, mysqlsh 로컬 덤프, 물리 DB복구의 init_file 계정 재설정.

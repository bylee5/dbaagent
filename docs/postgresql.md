# PostgreSQL 설계와 구현

- 판: v1.2 (2026-12-26, standby 만들기·전환 구현, 14.1)
- 관련: [DESIGN.md](DESIGN.md) 7장(엔진별 절차)·8장(DB백업)·11.2 7번, [credential-rotate.md](credential-rotate.md), [log-collection.md](log-collection.md), [backup-redesign.md](backup-redesign.md)
- 2차 로드맵 7번: 설치·업데이트·논리 DB백업·PITR(WAL)·DB복구, postgres_exporter. 나머지(v0.5.78): 서버진단(13장), 복제 상태(14장), 메이저 업그레이드(15장). v0.5.83: standby 만들기·전환(14.1).

## 1. 범위

| 들어가는 것 | 빠지는 것(이 판) |
| --- | --- |
| rpmbuilder `postgresql19` 설치(서버 한 대에 하나), 마이너 업데이트, 메이저 업그레이드(15장, `pg_upgrade --link`) | 확장이 있는 서버의 메이저 업그레이드(확장 패키지가 없음) |
| `postgres-exporter0` 설치·계정 연결, `postgresqltop0` 도구 | 기존 서버 채택(adopt). 지금은 빈 서버에 설치한 것만 관리 |
| DB백업: 물리(`pg_basebackup`, PITR 기준), 논리(`pg_dumpall -g` + DB마다 `pg_dump -Fc`) | 증분 DB백업(PG17 `--incremental`) |
| PITR: WAL 보관(`archive_command`) → agent가 S3로 올림 | 복제 구성 작업(standby 만들기·전환). 상태 보기와 알림은 14장 |
| DB복구: new-host·in-place(물리·논리, 시점 지정은 물리), partial(논리, DB 단위) | |
| 비밀번호 교체(`dba_agent`·`dba_exporter`), 로그 수집(`postgresql-%a.log`) | |
| 서버진단 수집(13장), 복제 상태·알림(14장) | |

## 2. 패키지와 경로 (rpmbuilder)

| 항목 | 값 |
| --- | --- |
| 저장소·패키지 | `postgresql19` / `postgresql` (Epoch 2), `postgres-exporter0` / `postgres-exporter`, `postgresqltop0` / `postgresqltop` |
| 바이너리 | `/opt/postgresql/bin` (`/usr/local/bin`에 링크) |
| 설정 | `/etc/postgresql/postgresql.conf`, `pg_hba.conf`, `pg_ident.conf`, `conf.d/` (`include_dir`) |
| 데이터·로그 | `/data/postgresql/data`, `/data/postgresql/logs/postgresql-%a.log` |
| 서비스 | `postgresql.service` (Type=notify, 데이터 디렉터리가 비어 있으면 첫 기동 때 `initdb --encoding=UTF8 --locale=C.UTF-8 --data-checksums`) |
| 인증 | 로컬 소켓 peer, `127.0.0.1` scram-sha-256 (복제 연결도 같음) |
| exporter | `postgres_exporter.service`, `/etc/postgres-exporter/postgres-exporter.env` (0640 root:postgres_exporter, `DATA_SOURCE_NAME`), 포트 9187 |

- 서버 패키지에 `pg_dump`·`pg_basebackup`·`psql`이 들어 있다. 따로 깔 백업 도구가 없으므로 D15(백업 도구 호환) 규칙은 PostgreSQL에 적용하지 않는다.

## 3. 결정

| 번호 | 결정 | 이유 |
| --- | --- | --- |
| PG1 | agent는 `dba_agent`(SUPERUSER)로 `127.0.0.1`에 비밀번호로 붙는다. 비밀번호는 `/etc/dba-agent/secrets/postgresql.pgpass`(root 0600, `PGPASSFILE` 형식) | MySQL과 같은 구조. 비밀번호 교체 대상이 실제로 쓰이는 계정이어야 확인할 수 있다 |
| PG2 | 운영체제 사용자 `postgres`의 peer 접속(`runuser -u postgres -- psql`)은 **처음 계정을 만들 때와 물리 DB복구 직후 비밀번호를 되돌릴 때만** 쓴다 | 설치 직후에는 비밀번호가 없고, 물리 DB복구는 원본 서버의 역할 비밀번호를 가져온다 |
| PG3 | 비밀번호는 agent가 SCRAM-SHA-256 verifier로 바꿔서 `ALTER ROLE … PASSWORD 'SCRAM-SHA-256$…'`로 넣는다 | 평문이 서버 로그(오류 문장, `log_statement`)에 남지 않는다 |
| PG4 | agent 설정은 `conf.d/dba-agent.conf` 한 파일에 쓴다. `postgresql.conf`는 고치지 않는다 | 패키지 파일과 섞이지 않고, 파일백업·설정 비교가 쉽다 |
| PG5 | PITR은 `archive_command`로 WAL을 `/data/postgresql/wal_archive`에 복사하고, agent가 30초마다 S3로 올린 뒤 지운다. `archive_timeout = 300` | 별도 프로세스(`pg_receivewal`)를 감시하지 않아도 되고, S3가 잠시 끊겨도 서버는 계속 돈다. 5분마다 세그먼트를 끊어 RPO 5분(DESIGN 8.1) |
| PG6 | 자동 DB백업 기본 방식은 **물리**. 수동 DB백업 기본은 논리 | PITR은 물리 DB백업에서만 된다. 논리는 DB 하나만 되돌리기(partial)용 |
| PG7 | 물리 DB복구는 항상 복구 모드(`recovery.signal`)로 시작해 새 타임라인으로 승격한다. 시점이 없으면 `recovery_target = 'immediate'` | 같은 서버 in-place로 복구한 뒤 과거 타임라인과 같은 이름의 WAL이 S3의 과거 파일을 덮어쓰지 않게 |
| PG8 | 같은 메이저 버전으로만 DB복구한다 | 물리 DB백업은 메이저가 달라지면 열리지 않는다 |

## 4. 계정

| 계정 | 권한 | 쓰는 곳 | escrow |
| --- | --- | --- | --- |
| `dba_agent` | `SUPERUSER LOGIN` (복제 포함) | agent의 psql·pg_dump·pg_basebackup | `postgresql.dba_agent` |
| `dba_exporter` | `LOGIN CONNECTION LIMIT 3`, `pg_monitor` | postgres_exporter (`DATA_SOURCE_NAME`) | `postgresql.dba_exporter` |

- 순서는 MySQL과 같다: escrow 먼저(3.5.1), 그다음 DB, 그다음 로컬 파일.
- `postgres` 역할은 비밀번호 없이 둔다(peer로만 접속).

## 5. 설치 (`install`, engine `postgresql`)

1. 점검: 저장소가 `postgresql*` 계열인지, 이미 관리 중이 아닌지(`postgresql.pgpass`), 데이터 디렉터리가 비었는지, 포트(기본 5432)가 비었는지.
2. `dnf install postgresql-<버전>`.
3. `conf.d/dba-agent.conf` 작성: `settings`(예: `port`, `shared_buffers`)와 PITR 설정(`no_binlog`이 아니면 `wal_level = replica`, `archive_mode = on`, `archive_command`, `archive_timeout = 300`)와, `settings`에 없으면 로그 설정(`logging_collector = on`, `log_line_prefix = '%t:%r:%u@%d:[%p]: '`, `log_min_duration_statement = 1000`). 보관 디렉터리 `/data/postgresql/wal_archive`(postgres 0700)를 만든다.
4. `systemctl enable --now postgresql` → 첫 기동이 initdb를 한다. `pg_isready`로 기다린다.
5. 두 계정 비밀번호를 escrow → peer로 `CREATE ROLE` → `postgresql.pgpass` 작성.
6. postgres_exporter 설치, env 파일의 `DATA_SOURCE_NAME`을 `postgresql://dba_exporter:<pw>@127.0.0.1:<port>/postgres?sslmode=disable`로 바꾸고 재시작.
7. 확인: `dba_agent`로 `SELECT version()`, `archive_mode`가 원하는 값인지, exporter `pg_up 1`.

## 6. 업데이트 (`update`)

- 같은 메이저 안의 새 빌드만(`19.0-2` → `19.0-3`, `19.0` → `19.1`). 저장소가 다르면(메이저) 거부.
- WAL 전송을 멈추고 → `dnf install` → `systemctl restart postgresql` → `pg_isready` → 확인 → 전송 재개. 재시작 전에 `CHECKPOINT`로 재시작 시간을 줄인다.

## 7. DB백업

### 7.1 물리 (`method: physical`)

- `pg_basebackup -h 127.0.0.1 -U dba_agent -D - -Ft -X fetch --checkpoint=fast --compress=client-zstd:3`의 표준 출력을 받아 1 GiB(설정 `PartSize`) 조각으로 S3(또는 로컬 디렉터리)에 올린다. 조각마다 sha256을 `manifest.json`의 `parts`에 남긴다.
- `-X fetch`로 DB백업에 필요한 WAL이 tar 안에 들어간다: WAL 보관이 꺼져 있어도 그 시점으로 복구된다.
- tablespace가 따로 있으면 표준 출력으로 받을 수 없으므로 거부한다("기본 tablespace만 지원").
- manifest의 `position`: `system_id`(`pg_control_system()`), `wal_file`(시작 LSN이 든 WAL 파일 이름), `timeline`.
- 키: `backups/<env>/<host>/postgresql/full/<id>/base.tar.zst.000`, `.001`, …, 마지막에 `manifest.json`.

### 7.2 논리 (`method: logical`)

- `pg_dumpall -g`(역할·tablespace 정의) → `globals.sql`, 템플릿이 아닌 DB마다 `pg_dump -Fc` → `db/<이름>.dump`. 각각 표준 출력을 바로 올린다.
- 일관성은 DB 하나 안에서만 보장된다(DB 사이 시점은 조금씩 다름). PITR 기준이 아니다.

### 7.3 WAL 전송

- 키: `backups/<env>/<host>/postgresql/wal/<system_id>/<파일 이름>`. `.history`·`.backup` 파일도 같이 올린다.
- 보관 디렉터리의 완성된 파일(`.tmp`가 아닌 것)을 올리고 지운다. 이미 S3에 같은 크기로 있으면 다시 올리지 않는다.
- 지표 `dba_pitr_lag_seconds{engine="postgresql"}`: 보관 디렉터리가 마지막으로 비었던 때부터 지난 시간. 보존은 MySQL binlog와 같은 규칙(`binlog_days`, 가장 오래된 DB백업이 필요한 것은 남김).

## 8. DB복구 (`restore`)

| 모드 | 물리 DB백업 | 논리 DB백업 |
| --- | --- | --- |
| new-host | 애플리케이션 DB가 없는 서버. 데이터 디렉터리 교체 | 애플리케이션 DB가 없는 서버. globals와 모든 DB 적재 |
| in-place | 데이터 디렉터리를 옆으로 옮기고(`.before-restore-<시각>`) 교체 | 같은 이름의 DB를 `<이름>_before_restore_<시각>`으로 이름 바꾸고 적재 |
| partial | 안 됨 | `include`의 DB만(같은 이름은 이름 바꿔 둠) |
| 시점(`until`) | 됨 | 안 됨 |

물리 DB복구 순서:

1. 점검(plan): manifest, 같은 메이저, 디스크 여유(데이터 × 1.2), 시점이면 WAL이 그 시각까지 S3에 있는지.
2. 필요한 WAL과 모든 `.history`를 작업 디렉터리로 내려받는다(아무것도 바꾸기 전).
3. WAL 전송 flush·일시 정지 → `systemctl stop postgresql` → 데이터 디렉터리를 옆으로 옮김 → 빈 디렉터리(postgres 0700)에 조각을 이어 붙여 tar 풀기.
4. `recovery.signal`과 `conf.d/dba-agent-recovery.conf`(`restore_command = 'cp <작업>/wal/%f %p'`, `recovery_target_time` 또는 `recovery_target = 'immediate'`, `recovery_target_action = 'promote'`) 작성 → 시작.
5. `pg_is_in_recovery()`가 false가 될 때까지 기다림 → 복구 설정 파일 지우고 reload.
6. peer로 `dba_agent`·`dba_exporter` 비밀번호를 escrow 값으로 다시 건다(PG2) → `dba_agent`로 확인.

논리 DB복구는 서버를 바꾸지 않는다: globals를 `psql`로 넣되(이미 있는 역할 오류는 무시, agent 계정 줄은 빼고), DB마다 `pg_restore --create`.

Postcheck: `dba_agent`로 접속, 애플리케이션 DB 수, exporter `pg_up 1`. 과거 데이터 디렉터리는 `restore_cleanup`(기존)으로 지운다.

## 9. 비밀번호 교체

- `ALTER ROLE <계정> PASSWORD '<SCRAM verifier>'`(PG3)를 `dba_agent`로. 로컬 파일: `dba_agent` → `postgresql.pgpass`, `dba_exporter` → exporter env(재시작 후 `pg_up 1`).
- 지금 값 확인은 새 연결(`psql -c 'SELECT 1'`)로 한다. 순서·되돌리기는 [credential-rotate.md](credential-rotate.md) 3장 그대로.

## 10. 로그 수집

- 로컬 소스 `postgresql`: `log_directory`에서 `log_filename`의 `%` 앞부분으로 시작하는 `.log` 중 가장 최근에 바뀐 파일. `logging_collector`가 꺼져 있으면 대기(waiting)로 보고한다.
- 서버는 날짜가 바뀌면 새 이름의 파일에 쓴다. reader는 10초마다 파일 이름을 다시 묻고, 새 이름이 생기면 과거 파일이 조용해질 때까지 읽은 뒤 새 파일을 처음부터 읽는다. agent가 멈춘 사이 바뀌었으면 과거 파일의 남은 부분을 먼저 읽는다. rpmbuilder 패키지 기본은 요일 이름 파일(`postgresql-%a.log`, `log_truncate_on_rotation = on`)이라 일주일 뒤 같은 파일을 비우고 다시 쓴다. agent는 파일 이름을 바꾸지 않는다.
- 줄 앞부분은 서버의 `log_line_prefix`(소스를 시작할 때 읽음, 설정이 없으면 서버 기본 `%m [%p] `)로 해석한다. 시각·클라이언트·사용자·DB·PID를 읽고, 여러 줄 문장(`STATEMENT:`, `DETAIL:`)은 앞 줄에 붙인다. 접두어가 시각으로 시작하지 않으면 여러 줄 묶기가 맞지 않는다. `log_line_prefix`를 바꾸면 agent를 다시 시작해야 반영된다.
- 느린 문장은 `log_min_duration_statement`(기본 1초)의 `duration: … ms  statement: …` 줄을 slow로 분류하고 fingerprint를 만든다.

## 11. controller·웹·dbactl

- 엔진 `postgresql`을 DB백업·DB복구·백업정책·PITR 막대·보존·서버 수정(엔진 설치·업데이트)·비밀번호 교체에 넣는다.
- 백업정책: 방식 logical/physical, 증분 없음. 새 정책 기본은 physical.
- 서버 화면 엔진 저장소 후보: `postgresql19`.

## 12. 시험

| 시험 | 내용 |
| --- | --- |
| 단위 | SCRAM verifier(RFC 7677 시험 벡터), WAL 파일 이름·순서, pgpass 읽기·쓰기, 설정 파일 렌더링, PITR 범위 계산, 보존 |
| lab (`postgres:17` 컨테이너, `DBA_TEST_PG_*`) | 물리 DB백업 → 데이터 바꿈 → 시점 복구, 논리 DB백업 → partial 복구, 비밀번호 교체 |
| 실습 환경 | `lab.sh postgres`로 rpm을 저장소에 넣고 db-dev-01에 설치 → 자동 DB백업·WAL → 시점 복구 → 비밀번호 교체 → 웹 화면 |

### 12.1 결과 (2026-12-25)

| 시험 | 결과 |
| --- | --- |
| 단위(`internal/agent/engine/postgresql`, `internal/pgwal`, retention `TestWALs`, pitr `TestWALRanges`, policy, restore plan) | 통과 |
| logship `TestFileFollow`(날짜별 새 파일, 멈춘 사이 바뀐 파일) | 통과 |
| lab `TestLab`(`postgres:17` 컨테이너, PostgreSQL 17.12, `DBA_TEST_PG_LAB=/usr/lib/postgresql/17/bin`) | 통과(약 210초). 설치 → exporter `pg_up 1` → 서버 로그의 slow 행(`pg_sleep(1.2)`, 사용자·DB) → physical DB백업 → 데이터 바꿈 → WAL 4개 전송 → in-place 시점 복구(150행, timeline 2) → 시점 없는 복구(100행) → logical DB백업 → partial 복구(`shop` 100행, 과거 DB 남음) → 비밀번호 교체(두 계정 1→2, 과거 비밀번호 거부, escrow와 파일 일치, 서버 로그에 비밀번호 없음) |
| 실습 환경 db-dev-01 (rpmbuilder `postgresql-19.0-3`, `postgres-exporter-0.21.1-2`, `postgresqltop-0.3.0`) | 통과. `dbactl change`로 설치(약 2분, `pg_up 1`) → 백업정책 physical·PITR → 수동 physical DB백업 3.5MiB → 데이터 바꿈 → in-place 시점 복구(150행, timeline 2, WAL 3개) → logical DB백업 → partial 복구(`shop`, 과거 DB `shop_before_restore_…`) → 비밀번호 교체(두 계정 1→2, `pg_up 1`) → 로그 소스 `postgresql`(slow `pg_sleep`, 로그인 실패 `FAILED_CONNECT`) → 복구 뒤 새 timeline WAL 전송 |

실습에서 찾아 고친 것:

- 시점 복구가 계획 때 정한 WAL 목록으로 받고 그 뒤에 현재 WAL을 올려(Flush), 목표 시각이 든 WAL이 빠졌다(`recovery ended before configured recovery target was reached`). 이제 Flush를 먼저 하고 WAL 목록을 다시 정한다. 같은 서버의 DB백업이면 계획 단계에서 "업로드가 목표 시각까지 닿았나"는 보지 않고 실행 때 본다. lab 시험도 복구 전에 Flush를 부르지 않게 바꿨다.
- physical 복구가 기동 단계에서 실패하면 서버가 재시작을 되풀이하고 과거 데이터는 옆에 남았다. 이제 실패한 디렉터리를 `<datadir>.failed-restore-<시각>`으로 옮기고 과거 데이터를 되돌려 기동한다.
- 서버 로그 시각 `… KST`(`log_timezone = 'Asia/Seoul'`)를 Go가 오프셋 0으로 읽어 9시간 뒤로 저장했다. 이제 소스의 위치(`log_timezone`)나 알려진 약어 표(KST·JST·UTC 등)로 읽는다. 고치기 전 실습에서 넣은 4행은 시각이 9시간 뒤로 남아 있다.
- 패키지 기본 로그 파일 이름(`postgresql-%a.log`)을 agent 설정이 덮지 않게 했다.

시험 방법: `GOOS=linux go test -c ./internal/agent/engine/postgresql/`로 만든 바이너리를 `postgres:17` 컨테이너(entrypoint `sleep`)에 복사해 root로 `DBA_TEST_PG_LAB=<bin 디렉터리> ./postgresql.test -test.run TestLab`. 가짜 systemd는 `pg_ctl`, 가짜 패키지 관리자는 설치된 판을 돌려준다.

## 13. 서버진단 (v0.5.78)

[diag.md](diag.md)의 수집을 PostgreSQL에도 쓴다. 트리거 루프·묶음·저장·화면은 MySQL·MongoDB와 같고, 엔진이 읽는 값과 수집 파일만 다르다.

- 접속: `dba_agent`(PG1, `pg_monitor` 포함)로 `psql`을 쿼리마다 한 번 실행한다(agent에 PostgreSQL 드라이버가 없음). 필드·행 구분은 `\x1f`·`\x1e`, NULL은 `\x1dNULL\x1d`라 값 안의 탭·줄바꿈이 깨지지 않는다(`engine/postgresql/diagrows.go`). 쿼리마다 5초 제한.
- 트리거 값(source `pg_stat`): 쿼리 한 번으로 아래 값을 모두 읽는다(`api.DiagPGStatVars`). 뒤 다섯은 누적값이라 `delta`(초당 변화)로 쓴다.

| var | 뜻 |
| --- | --- |
| `connections` | client backend 수 |
| `active` | 그중 `state = 'active'` |
| `idle_in_xact` | `idle in transaction`(aborted 포함) |
| `lock_waits` | `wait_event_type = 'Lock'` |
| `longest_xact` | 가장 오래된 트랜잭션의 초 |
| `xact_commit`·`xact_rollback`·`deadlocks`·`temp_bytes`·`tup_returned` | `pg_stat_database` 합계(누적) |

- `replica_lag`: standby면 `now() - pg_last_xact_replay_timestamp()`(받은 WAL을 다 재생했으면 0), primary면 값이 없어 트리거가 서지 않는다. `cpu`는 다른 엔진과 같다.
- 기본 트리거(꺼진 채): `replica_lag > 10`(10회), `active > 100`(5회), `lock_waits > 20`(5회), `cpu > 50`(5회). 추천 목록에 `connections`·`idle_in_xact`·`longest_xact`·`deadlocks`(초당)·`tps`(`xact_commit` 초당)를 더 둔다.
- 수집 파일(pt-stalk 이름 규칙, 반복 파일은 `TS` 줄로 나눔):

| 파일 | 언제 | 내용 |
| --- | --- | --- |
| `pgstat` | 1초마다 | 트리거 값 전부. 형식은 `mysqladmin`과 같은 표라 같은 파서가 읽어 `diag_status`에 넣는다 |
| `pg-activity` | 1초마다 | `pg_stat_activity`(자기 연결 빼고, 2000행, 쿼리 64KiB) 세로 형식 → `diag_sessions` kind `pg_activity` |
| `pg-lock-waits` | 1초마다 | `pg_blocking_pids`로 잇는 대기·막는 세션(1000행) → kind `pg_lock_wait`(`blocking_sid`) |
| `pg-settings` | 시작 | `pg_settings`(name, setting, unit, source) |
| `pg-stat-database1`·`2` | 시작·끝 | `pg_stat_database` |
| `pg-replication1`·`2` | 시작·끝 | `pg_is_in_recovery()`와 `pg_stat_replication` |

- 프로세스 이름은 `postgres`(ps·top·lsof·pmap의 pid). `diag_sessions`의 fingerprint는 MySQL과 같은 `logparse.Fingerprint`다.
- 시험: 단위 `diag` `TestPostgresCollector`(값·파일·파서 왕복), `postgresql` `TestSplitRows`, `api` `TestDiagPGStat`. 실습 db-dev-01(2026-12-25): 수동 수집 8초 → 22개 파일 24KB, ClickHouse `diag_sessions` `pg_activity` 81행·`diag_status` 10개 값. 트리거 `connections>0x2`로 자동 수집 발동 확인 후 정책을 되돌리고 두 수집을 지움.
- dbactl: `dbactl diag capture <host> --engine postgresql`, `dbactl diag policy set <host> --engine postgresql ...`. 화면의 정책 편집은 값 칸에 `pg_stat`·`replica_lag`·`cpu`를 보여 준다.

## 14. 복제 상태 (v0.5.78)

[ha.md](ha.md) 3장의 `replication`을 PostgreSQL도 채운다. 인벤토리를 만들 때 쿼리 한 번(`engine/postgresql/replication.go`).

- `pg_is_in_recovery()`가 참이면 `replica`: `source`는 `pg_stat_wal_receiver`의 `sender_host:sender_port`, `io`는 WAL receiver가 `streaming`이면 `Yes`, `sql`은 재생 중이면 `Yes`, `pg_wal_replay_pause()` 상태면 `No (replay paused)`. `lag_seconds`는 13장 `replica_lag`와 같은 식.
- 아니면 `pg_stat_replication`에 행이 있으면 `primary`(standby마다 `replicas`에 `client_addr`·`application_name`·`state`), 없으면 `standalone`.
- 알림·화면은 MySQL과 같다: 문제(`io`·`sql`이 `Yes`가 아님, `error`)가 생기거나 없어질 때, 지연이 300초를 넘거나 내려올 때.
- 실습 db-dev-01은 `standalone`으로 보고했고(2026-12-25), 14.1로 db-dev-02를 붙인 뒤 `primary`, db-dev-02는 `replica`(source db-dev-01:5432, 지연 0)로 보고한다.

### 14.1 standby 만들기와 전환 (v0.5.83)

[ha.md](ha.md) 6.4·7.7. `dbactl replica setup --engine postgresql --source <원본> --replica <host> [--restart]`, `dbactl replica switchover --engine postgresql --primary <원본> --replica <standby>`.

- 물리 스트리밍 복제, 비동기, 원본마다 slot 하나(`dba_<host>`, `max_slot_wal_keep_size` 20GB로 WAL이 끝없이 쌓이지 않게).
- 복제 role `dba_repl`(`REPLICATION`, superuser 아님), 비밀번호는 vault `postgresql.dba_repl`을 두 서버에 같이 둔다. 접속 비밀번호는 `/etc/postgresql/dba-agent-repl.pgpass`(postgres 소유 0600)에 두고 `primary_conninfo`에는 `passfile`만 쓴다.
- 설정은 `conf.d/dba-agent-replication.conf`(`listen_addresses`, `max_slot_wal_keep_size`, standby의 `primary_conninfo`·`primary_slot_name`). `pg_hba.conf`는 맨 위 표시 줄(`# BEGIN dba-agent replication …`·`# END dba-agent replication`) 사이만 agent가 다시 쓴다.
- standby는 원본과 같은 role·비밀번호다(물리 복제). standby agent는 원본의 `dba_agent`·`dba_exporter` 비밀번호를 받아 쓴다. 교체는 원본에서만 하고, 끝나면 컨트롤 서버가 standby에 `secret_restore`를 만든다([credential-rotate.md](credential-rotate.md) 4.4.1).
- 전환은 깨끗한 멈춤(shutdown checkpoint) 뒤 standby가 그 checkpoint를 받았는지 확인하므로 `pg_rewind` 없이 과거 원본이 standby로 붙는다.

## 15. 메이저 업그레이드 (v0.5.78)

`major_upgrade`(engine `postgresql`)는 **같은 서버에서 `pg_upgrade --link`**로 올린다. 변경(서버 수정)의 `postgresql:major@postgresql<N>` 단계로 쓰고, 다른 엔진과 같은 작업·점검·감사·알림을 쓴다([major-upgrade.md](major-upgrade.md)). 경로는 같은 계열의 더 높은 메이저면 된다(pg_upgrade는 메이저를 건너뛸 수 있음, 서버 수정 화면은 바로 다음 메이저를 보여 줌).

### 15.1 결정

| 번호 | 결정 | 이유 |
| --- | --- | --- |
| PU1 | 같은 서버에서 `pg_upgrade`. 새 서버로 옮기는 방식은 MySQL처럼 절차로 둔다([major-upgrade.md](major-upgrade.md) 11.3) | 다른 엔진과 같은 `major_upgrade` 작업·변경 단계로 다룬다 |
| PU2 | `--link`(하드링크). 새 데이터 디렉터리는 같은 파일시스템의 `<datadir>.new` | 3TB도 몇 분 안에 끝나고 디스크가 두 배로 들지 않는다 |
| PU3 | 새 메이저 rpm을 `pkgmgr.Extract`로 `<datadir 부모>/.dba-major`에 풀어(설치하지 않음) 그 `initdb`·`pg_upgrade`를 쓴다. 패키지 교체는 `pg_upgrade`가 끝난 뒤 | `pg_upgrade`는 과거 바이너리와 새 바이너리가 함께 있어야 하는데, 두 메이저 패키지는 같은 `/opt/postgresql`이라 함께 설치할 수 없다 |
| PU4 | 변경에 "변경 전 DB백업"(`--db-backup`)이 없으면 계획이 막는다 | `--link` 뒤 새 서버를 한 번 띄우면 과거 클러스터로 돌아갈 수 없다 |
| PU5 | 새 클러스터는 새 시스템 식별자로 시작하므로 WAL은 새 S3 경로로 간다(과거 WAL을 덮어쓰지 않음). PITR은 업그레이드 뒤 첫 physical DB백업부터 다시 된다 | WAL 경로가 시스템 식별자로 나뉜다(7.3) |
| PU6 | 새 서버가 뜨지 못하면 되돌리지 않고 실패 + "DB복구 필요"(`restore: true`) | 새 서버가 공유 파일에 쓴 뒤에는 과거 클러스터가 안전하지 않다(PostgreSQL 문서) |

### 15.2 절차 (`engine/postgresql/major.go`, `MajorUp`)

| 단계 | 내용 | 실패하면 |
| --- | --- | --- |
| 0 | 점검(`MajorCheck`): 관리 중, 서버가 돔, 복제가 `standalone`(아니면 block: 이중화 3단계), 모든 DB에 `plpgsql` 말고 확장이 없음(rpmbuilder 패키지에 확장이 없음), `<datadir>.new`가 없음, 패키지 관리자가 풀 수 있음. DB백업 경고 | 변경 없음 |
| 1 | 새 메이저 rpm 풀기(PU3), 과거 클러스터와 같은 encoding·collate·ctype·locale provider·checksums·WAL 세그먼트 크기로 `initdb <datadir>.new`(`template1`에서 읽음) | 지움, 변경 없음 |
| 2 | WAL 전송 멈춤, `CHECKPOINT`, 서비스 중지 | 새 디렉터리 지우고 과거 서버 시작 |
| 3 | `pg_upgrade --check`, 이어서 `pg_upgrade --link`(postgres 사용자, 포트 50432·50433, 소켓은 작업 디렉터리) | `global/pg_control.old`를 되돌리고 새 디렉터리 지운 뒤 과거 서버 시작 |
| 4 | 패키지 교체(`major.Replace`): `postgresql.conf`·`pg_hba.conf`·`pg_ident.conf`·`conf.d/dba-agent.conf`·`conf.d/zz-config-apply.conf`(설정 적용, [config-apply.md](config-apply.md) 7장)를 옆에 두고 → 과거 패키지 제거 → 저장소 교체 → 새 패키지 설치 → 설정 복원 | 3과 같음(Replace가 과거 패키지를 다시 설치) |
| 5 | `<datadir>` → `<datadir>.old-<UTC 시각>`, `<datadir>.new` → `<datadir>`, WAL 전송의 시스템 식별자 잊기, 서비스 시작, 버전 확인 | 이름 바꾸기 실패는 되돌림. 서버가 뜨지 않으면 PU6 |
| 6 | `vacuumdb --all --analyze-in-stages`를 백그라운드로(통계는 `pg_upgrade`가 옮기지 않음), exporter 재시작·`pg_up` 확인, WAL 전송 재개 | 경고만 |

- 과거 클러스터 `<datadir>.old-<시각>`은 하드링크라 공간을 거의 쓰지 않는다. agent는 지우지 않는다. 새 메이저가 잘 돌면 운영자가 지운다(`rm -rf`, 새 클러스터 파일은 하드링크의 다른 이름이라 영향 없음).
- 결과 메시지가 "다음 physical DB백업부터 PITR"을 알린다. 백업정책이 physical이면 다음 자동 DB백업이 그 역할을 한다.

### 15.3 시험

| 시험 | 결과 |
| --- | --- |
| 단위 `TestInitArgs`(libc·builtin·icu, checksums, WAL 크기, 잘못된 값), `TestUnlink` | 통과 |
| lab `TestLabMajor`(`postgres:17` 이미지에 16 바이너리를 넣고 실제 `pg_upgrade`, 2026-12-25) | 통과(약 150초). 16.16 설치 → `pg_trgm`이 있으면 block, 지우면 통과 → **패키지 설치를 일부러 실패**시켜 `pg_upgrade --link` 뒤 되돌림(과거 서버 16 그대로, 5000행, 시스템 식별자 같음, `.new` 없음) → 다시 실행해 17.12로(5000행 값 일치, 새 시스템 식별자, checksums on, `.old-*` 하나, 작업 디렉터리 지워짐) |
| e2e `TestMajorUpgrade` "postgresql major needs the db backup" | 통과. `--db-backup` 없으면 계획 block, 있으면 DB백업 → major_upgrade 두 단계 |
| 실습(rpmbuilder) | 하지 않음. rpmbuilder에 `postgresql19` 하나뿐이다. `postgresql20`이 생기면 db-dev-01에서 19 → 20 |

시험 방법은 `major_lab_test.go` 머리 주석(16 바이너리·share를 `postgres:16` 이미지에서 복사).

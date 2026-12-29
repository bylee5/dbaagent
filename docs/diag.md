# 진단 수집(diag) 상세 설계

- 상태: 설계 v2.0 (2026-12-24). D0~D5는 구현 완료(2026-12-22, v1.1 기준). **v2.0: 수집 관점으로 범위를 좁힘**. 트리거·수집·정책·안전장치는 dba-agent에 그대로 두고, 저장은 메타DB에서 **ClickHouse**로 옮기며(원본 묶음 + 세션·status·OS 행), 요약·그래프·증상 안내·비교 화면은 지운다. 해석은 따로 만들 로그 분석 시스템의 몫이다([log-collection.md](log-collection.md) 16장). 바꾸는 구현 D6(14장)도 구현함(2026-12-24, 실습 확인 마침). DESIGN v0.5.69. **PostgreSQL 추가(DESIGN v0.5.78)**: source `pg_stat`, 파일 `pgstat`·`pg-activity`·`pg-lock-waits` 등, 세션 kind `pg_activity`·`pg_lock_wait`. 자세한 것은 [postgresql.md](postgresql.md) 13장.
- 원본: https://github.com/bylee5/RainGauge (`develop`, Box RainGauge 포크). 원본 구조, 옮긴 함수, 옮기지 않은 보안 문제는 12장.
- 관련: DESIGN 3.2(agent API), 4(메타DB), 5.1(Job), 8.3(진단 수집 저장), 9.2·9.6(지표·알림), [conf-backup-redesign.md](conf-backup-redesign.md)(정책·outbox 패턴), [webui.md](webui.md)

진단 수집은 DB 서버에 조건(트리거)이 맞으면 그 순간의 DB·OS 상태를 일정 시간 모아 ClickHouse에 남기고(v2.0, 그전에는 controller 메타DB), controller 웹 UI에서 목록과 원문을 보는 기능이다. 장애 순간은 다시 얻을 수 없고 DB 권한과 서버 로컬 접근이 필요하므로, 모으는 일은 dba-agent가 한다. 모은 것을 해석하는 일(요약·그래프·원인 찾기)은 로그와 함께 분석 시스템이 한다. RainGauge(PHP 웹 + Bash/pt-stalk)를 dbaagent 기능으로 다시 만든 것이다.

## 1. 결정

| ID | 결정 | 근거 |
|---|---|---|
| Q1 | RainGauge를 **dbaagent 기능으로 흡수**한다. 독립 프로젝트로 두지 않는다 | 인증·비밀·배포·보존·알림을 다시 만들지 않음 |
| Q2 | ~~수집 묶음은 controller 메타DB(`diag_blobs`)에 저장한다~~ → **v2.0에서 Q6으로 바꿈**. 처음에는 S3 `diag/` prefix, v1.1에서 메타DB였다 | 메타DB에 두면 분석 시스템이 메타DB를 읽어야 해서 두 시스템이 묶이고, 메타DB 백업이 커짐 |
| Q3 | 1차 범위는 **MySQL + MongoDB**. PostgreSQL은 v0.5.78에 더함([postgresql.md](postgresql.md) 13장) | |
| Q4 | **prod** 수집 상세(쿼리 원문이 들어간 파일 내용·검색·다운로드)는 **operator 이상**. 목록·트리거 정보는 viewer. dev·stg 상세는 viewer | processlist·InnoDB status·currentOp에 쿼리 원문이 들어감 |
| Q5 | 기존 RainGauge `collected/`를 옮기는 import는 **만들지 않는다**. 새 수집부터 쌓는다 | |
| E1 | 수집은 **agent 안의 Go 코드**로 한다. `mysql`·`mysqladmin`·`mongosh`·pt-stalk를 실행하지 않는다. OS 지표는 `/proc`를 직접 읽고, `top`·`vmstat`은 설치돼 있을 때만 쓴다 | 2장의 실측: 새 클라이언트가 `\G`를 거부, 26.10 버전 판별 실패, AL2023 기본 이미지에 netstat·iostat·mpstat·lsof·hostname 없음. percona-toolkit은 rpmbuilder 저장소에 없음 |
| E2 | 수집 파일의 **이름과 형식은 pt-stalk와 같게** 둔다: `<YYYY_MM_DD_HH_MM_SS>-<이름>`, 반복 수집은 `TS <epoch.ns> <날짜 시각>` 줄로 나눈다. MongoDB는 같은 규칙에 `TS` 줄 다음 relaxed Extended JSON 한 줄 | 원본 파서·pt-sift·사람이 익숙한 형식을 그대로 씀 |
| E3 | 묶음은 agent가 **보고에 실어** controller로 보낸다(outbox, mTLS). 묶음 하나는 압축 16MiB, 전체는 controller 설정 `diag.max_total_gib`(기본 100GiB, Q11. v1.1은 20GiB)로 묶는다. v2.0에서도 agent 쪽은 바뀌지 않는다(controller가 ClickHouse에 넣음) | 실측 묶음은 30초에 약 0.4~1MB. 파일백업의 로컬 사본도 같은 방식으로 보낸다(v0.5.35) |
| E4 | 정책은 **서버·엔진별, 기본 꺼짐**. 정책이 없는 서버는 내장 기본값(4.3)으로 보이되 꺼져 있다 | 파일백업 정책과 같은 방식 |
| E5 | 쿼리 원문은 **가리지 않는다**. 대신 Q4 권한과 감사 로그(`diag.view`)로 막는다. 비밀번호가 나올 수 있는 MongoDB 실행 옵션(`cmdline`)은 이름에 password·passwd·secret·token이 든 값을 `***`로 가린다(5.3) | 진단에는 쿼리 원문이 필요함. D22와 같은 판단 |
| Q6 | 진단 데이터는 **ClickHouse에만 저장한다**(v2.0). 원본 묶음(tar.gz)도 ClickHouse `diag_bundles`에 넣고, 메타DB에는 정책(`diag_policies`)만 남긴다(6장) | 로그와 같은 저장소·계약(`analyzer`, `schema_version`)으로 분석 시스템이 읽음. 메타DB 백업이 진단만큼 커지지 않음 |
| Q7 | controller가 받은 묶음을 풀어 **구조화 행**을 함께 넣는다: 세션(processlist·currentOp·INNODB_TRX·lock 대기, 쿼리에 fingerprint·digest), status·serverStatus 1초 값, OS 1초 값(6.2) | 분석 시스템이 묶음을 다시 풀지 않고 SQL로 씀. 세션의 digest가 slow log·general log의 digest와 같아 묶어 볼 수 있음 |
| Q8 | **요약·그래프·증상 안내·수집 간 비교는 지운다**(v2.0). 화면은 목록·정책·원문 파일 보기·검색·내려받기·삭제만(9장). 지운 것은 분석 시스템의 추후 과제다 | 수집 관점(log-collection.md LA43)과 같음 |
| Q9 | **ClickHouse가 없으면 진단도 꺼진다**(`log.clickhouse_url`이 비면). 메타DB로 되돌아가는 길은 두지 않는다 | 저장 경로를 하나로. 정책 응답이 꺼짐이 되어 agent는 트리거를 확인하지 않음 |
| Q10 | 메타DB에 있던 수집(v1.1)은 **옮기지 않는다**. D6의 마이그레이션이 `diag_blobs`·`diag_captures`를 지운다. 필요한 것은 올리기 전에 `dbactl diag download`로 받아 둔다 | 운영 서버에서는 서버진단을 쓰지 않았고(2026-12-24 확인) 실습 기록뿐이다. v1.1은 최대 14일 보존이라 잃어도 되는 기록. 옮기는 코드를 한 번 쓰고 버리지 않음 |
| Q11 | 보존 기본은 **30일**(정책 `keep_days`, 1~90), 전체 상한 기본은 **100GiB**(`diag.max_total_gib`)다(v2.0, D6부터. v1.1은 14일·20GiB) | 저장소가 메타DB에서 ClickHouse로 옮겨 크게 둘 수 있고, 분석 시스템이 한 달을 이어 볼 수 있음. 서버 100대·하루 2번·30일이면 묶음 약 6GB에 행 표를 더해도 상한에 여유가 큼(6.3) |
| E6 | 수집은 **인스턴스 잠금을 잡지 않는다**. DB백업·Job과 함께 돌 수 있다. 엔진이 멈춰 있거나(`stopped`) 접속이 안 되면 트리거를 확인하지 않는다 | 장애 순간이 백업 중일 수 있음 |

## 2. 실습에서 확인한 원본의 문제 (2026-12-22)

실습 환경에서 원본 `scripts/pt-stalk-raingauge`(고치지 않은 것)를 부하(SLEEP 세션 6개, 조인 반복 2개, 행 잠금 대기 1개)와 함께 돌렸다. 결과 샘플은 `internal/diag/parse/testdata/`에 있다.

| 확인한 것 | 영향 | 이 설계에서 |
|---|---|---|
| mysql 9.7.4·26.10.0 클라이언트가 `-e "SHOW FULL PROCESSLIST\G"`를 `Unknown command '\G'`로 거부(로컬 명령 기본 꺼짐, `--commands=ON`이 필요) | processlist·InnoDB status 파일이 비어 지워짐 | Go 드라이버로 직접 실행(E1) |
| `--commands=ON`을 넘기면 같은 인자를 받는 `mysqladmin`이 `unknown variable`로 실패 | 클라이언트마다 옵션이 다름 | 같음 |
| 26.10에서 버전 판별이 틀려 없어진 `SHOW MUTEX STATUS`를 실행(ERROR 1064) | mutex 파일 없음 | 엔진 버전과 상관없이 `SHOW ENGINE INNODB MUTEX` |
| `INFORMATION_SCHEMA.INNODB_LOCK_WAITS`(8.0에서 없어짐)로 lock 대기 수집을 판단 | lock-waits·locks 파일이 생기지 않음 | `performance_schema.data_lock_waits`·`data_locks`·`information_schema.INNODB_TRX` |
| 원본 트리거가 `SHOW SLAVE STATUS`(8.4에서 없어짐) 사용 | 복제 지연 트리거가 항상 빈 값 | `SHOW REPLICA STATUS`의 `Seconds_Behind_Source` |
| `log_error` 판별이 여러 줄 결과를 파일 이름으로 씀 | error log 꼬리 수집 실패 | 1차에는 error log를 넣지 않음(2차 로그 분석, DESIGN 11.2-1) |
| AL2023 서버에 `hostname`·`netstat`·`iostat`·`mpstat`·`lsof`·`gdb` 없음(`top`·`vmstat`·`pmap`·`sysctl`·`df`는 있음) | 해당 파일 없음 | `/proc`에서 직접 읽음 |
| 디스크 여유 검사가 `df` 첫 열이 `/`로 시작해야 동작(컨테이너 `overlay`에서 계산 실패로 수집 중단) | | `statfs`로 계산 |
| `mysqladmin ext` 표 폭이 가장 긴 값(`Rsa_public_key`, 여러 줄)에 맞춰져 10초에 2.6MB. 값 안의 줄바꿈이 표 행을 깨뜨림 | 파서가 여러 줄 값을 견뎌야 함 | 줄바꿈이 있는 값은 쓰지 않음(5.3). 파서는 원본 형식도 읽음 |
| `status_presets`의 `Innodb_mutex_os_waits`·`Innodb_*_lock_os_waits`·`Innodb_lsn_*`·`binlog_commits`·`binlog_group_commits`가 9.7·26.10에 없음 | 그래프 일부가 빔 | 프리셋을 바꿈(9.3) |
| MongoDB `serverStatus` 한 번이 약 160KB(wiredTiger 83KB, metrics 47KB) | 1초마다 수집하면 커짐 | 트리거 확인은 필요한 section만, 수집 파일은 전부(5.3) |

크기(10초 수집, 압축 전 → tar.gz): MySQL 9.7 3.0MB → 125KB, 26.10 3.0MB → 126KB, MongoDB 9.0 2.0MB → 329KB.

## 3. 흐름

```
agent                                                     controller                          ClickHouse (dba_logs_<env>)
 diag 루프(엔진마다) ── 정책 1분마다 ◀── GET /v1/agents/{id}/diag-policy
   │ 1초마다 트리거 값 읽기                               (ClickHouse 없으면 꺼짐, Q9)
   │ N회 연속 넘음 → 수집(run_time초) ──▶ tar.gz
   └ outbox(묶음 포함) ─────────────────────────▶ POST /v1/agents/{id}/diag-captures
 diag_capture Job(수동) ── 같은 수집                    확인(sha256·이름 규칙) → 풀기·파싱 ──▶ diag_captures, diag_bundles,
                                                                                                diag_sessions, diag_status, diag_os
                                                         웹 "서버진단": 목록·원문·검색·내려받기 ◀── 읽기(reader)
                                                         보존: 정책 keep_days → expire_at TTL, 전체 상한
                                                                                       분석 시스템 ◀── 읽기(analyzer)
```

## 4. 정책

### 4.1 항목

서버·엔진마다 하나(`diag_policies`, PK `env, hostname, engine`).

| 항목 | 기본 | 범위 | 뜻 |
|---|---|---|---|
| `enabled` | 꺼짐 | | 트리거 감시. 꺼져 있어도 수동 수집은 된다 |
| `interval_sec` | 1 | 1~60 | 트리거 확인 주기(pt-stalk `--interval`) |
| `run_time_sec` | 30 | 5~300 | 수집 시간(pt-stalk `--run-time`). 그동안 1초마다 반복 파일을 쓴다 |
| `cooldown_sec` | 300 | 60~86400 | 수집이 끝난 뒤 다음 트리거까지 쉬는 시간(pt-stalk `--sleep`) |
| `max_per_hour` | 4 | 1~60 | 1시간(이동 창)에 트리거로 수집하는 최대 횟수 |
| `keep_days` | 30 | 1~90 | 보존 기간(7.5, Q11. v1.1은 14) |
| `notify` | `info` | `off`·`info` | 트리거 수집을 Slack으로 알릴지(7.6) |
| `triggers` | 4.3 | 1~10개 | 4.2 |
| `options` | 모두 꺼짐 | | 선택 수집: `lsof`(mysqld·mongod의 열린 파일), `pmap` |

### 4.2 트리거

```json
{"name": "threads_running", "source": "status", "var": "Threads_running", "op": ">", "value": 150, "delta": false, "cycles": 5}
```

| `source` | 엔진 | 값 |
|---|---|---|
| `status` | MySQL | `performance_schema.global_status`의 `var`. 확인할 변수만 `WHERE VARIABLE_NAME IN (...)`로 읽는다 |
| `replica_lag` | MySQL | `SHOW REPLICA STATUS`의 `Seconds_Behind_Source`. 복제가 없거나 NULL이면 넘지 않은 것으로 본다 |
| `server_status` | MongoDB | `serverStatus`의 점 경로(`var`, 예: `connections.active`). 무거운 section(`wiredTiger`·`metrics`·`locks`·`repl` 등)은 빼고 받되, 트리거가 그 section의 경로를 쓰면 넣는다. 키에 공백·점이 있으면 가장 긴 키를 먼저 맞춘다(`wiredTiger.cache.bytes currently in the cache`) |
| `cpu` | 공통 | `/proc/stat`으로 계산한 전체 CPU 사용률(%) |

- `op`는 `>`·`<`. `delta: true`면 직전 확인과의 차이를 초당 값으로 바꿔 비교한다(원본 `get_delta`). 첫 확인과 값이 줄어든 경우(재시작)는 넘지 않은 것으로 본다.
- `cycles`번 **연속** 넘으면 그 트리거로 수집한다. 여러 트리거가 동시에 차면 정책 순서상 앞의 것을 이름으로 쓰고, 그 순간의 모든 트리거 값을 함께 남긴다.
- 이름은 `^[a-z][a-z0-9_]{0,31}$`(파일 이름 `-trigger-<name>`에 들어감).

### 4.3 내장 기본값

원본 `raingauge_triggers.sh`의 값을 시작점으로 둔다. D5 부하 측정(11.1)에서 바꿀 이유가 없어 그대로 둔다.

| 엔진 | 트리거 |
|---|---|
| MySQL | `replica_lag > 10`(10회), `Threads_running > 150`(5회), `cpu > 50`(5회), `Threads_created` 초당 `> 100`(5회) |
| MongoDB | `connections.active > 150`(5회), `globalLock.currentQueue.total > 20`(5회), `cpu > 50`(5회) |

### 4.4 agent에 전달

- `GET /v1/agents/{id}/diag-policy?engine=` (정책이 없으면 내장 기본값, `builtin: true`). agent는 1분마다 받고 상태 디렉터리 `diag-policy-<engine>.json`에 남겨 controller가 멈춰도 계속 감시한다(파일백업 정책과 같음).
- 엔진이 설치되지 않았거나 `stopped`이면 그 엔진 루프는 쉰다.

## 5. agent (`internal/agent/diag/`)

### 5.1 트리거 루프

- 엔진마다 goroutine 하나. 접속은 DB 계정 `dba_agent`(MySQL, `mysql.cnf`), `dba_admin`(MongoDB, `mongodb.conf`). 연결은 루프마다 하나를 오래 쓰고, 끊기면 다시 맺는다. 쿼리마다 5초 제한.
- 접속이 실패하면 확인을 건너뛰고 연속 횟수를 0으로 되돌린다. 로그는 실패가 시작될 때 1줄(warn), 회복될 때 1줄(info). 계속 실패하는 동안은 `dba_diag_trigger_up` 0으로 보인다.
- 정책이 꺼져 있거나, agent가 관리하지 않거나, 일부러 멈춘 엔진(`stopped`)이면 연결을 닫고 5초마다 정책만 다시 본다. 이때 `dba_diag_trigger_up`은 내보내지 않는다.
- `cooldown_sec`·`max_per_hour`에 걸린 발동은 `dba_diag_captures_total{result="skipped_limit"}`로 센다. 발동하면 연속 횟수가 0으로 돌아가므로 `cycles`회를 다시 채워야 또 센다.
- 수집 중에는 트리거를 확인하지 않는다. 수집이 끝나면 `cooldown_sec` 동안 쉰다.

### 5.2 수집 순서

1. 안전장치(5.4)를 확인한다. 막히면 수집하지 않고 이유를 지표·로그에 남긴다(트리거 수집은 보고하지 않음, 수동 수집 Job은 FAILED).
2. 작업 디렉터리 `<state_dir>/diag/work/<capture_id>/`(0700)를 만든다. `capture_id = 20261222T010203Z-<6자>`. 파일 접두어는 서버 현지 시각 `YYYY_MM_DD_HH_MM_SS`(pt-stalk와 같음).
3. `<prefix>-trigger-<name>`: 트리거 이름, 조건, 직전 `cycles`회의 값, 정책 요약. 수동 수집은 `trigger-manual`.
4. 시작 파일(한 번) → `run_time_sec` 동안 1초마다 반복 파일 → 끝 파일(한 번). 각 수집 항목은 따로 돌고, 한 항목이 실패해도 나머지는 계속한다. 실패는 `<prefix>-output`에 남긴다(원본과 같은 이름).
5. `<prefix>-meta.json`: capture_id, env, host, engine, 트리거와 그 값, job_id, 메모, 시작·끝 시각(UTC), 멈춘 이유, 뺀 파일, 파일 목록과 크기, 오류. 엔진 버전은 `variables`·`buildinfo`에 있다.
6. tar.gz로 묶고 sha256을 계산해 outbox에 넣는다(5.5).

### 5.3 수집 파일

MySQL (`SHOW` 결과는 원본처럼 `\G` 세로 형식 또는 표 형식으로 쓴다)

| 파일 | 언제 | 내용 |
|---|---|---|
| `variables` | 시작 | `SHOW GLOBAL VARIABLES`(탭 구분, 원본과 같음) |
| `innodbstatus1`·`2` | 시작·끝 | `SHOW ENGINE INNODB STATUS` 세로 형식 |
| `mutex-status1`·`2` | 시작·끝 | `SHOW ENGINE INNODB MUTEX` |
| `opentables1`·`2` | 시작·끝 | `Open_tables`가 1000 미만일 때만 `SHOW OPEN TABLES`(원본과 같음) |
| `replica-status` | 시작·끝 | `SHOW REPLICA STATUS` 세로 형식(복제가 있을 때) |
| `mysqladmin` | 1초 | 전역 status를 `mysqladmin ext`의 표 형식으로. **줄바꿈이 있는 값(`Rsa_public_key` 등)은 뺀다** |
| `processlist` | 1초 | `SHOW FULL PROCESSLIST` 세로 형식. `Info`가 64KiB를 넘으면 자르고 `...(N바이트 잘림)`을 붙인다 |
| `lock-waits` | 1초 | `performance_schema.data_lock_waits` + `INNODB_TRX` + `data_locks` + `performance_schema.processlist`: 기다리는 쪽·막는 쪽의 스레드·트랜잭션·대기 시간·잠금·쿼리 |
| `innodb-trx` | 1초 | `information_schema.INNODB_TRX` 세로 형식 |

MongoDB

| 파일 | 언제 | 내용 |
|---|---|---|
| `buildinfo`·`hostinfo` | 시작 | `buildInfo`, `hostInfo` |
| `cmdline` | 시작 | `getCmdLineOpts`. `parsed`에서 이름에 password·passwd·secret·token이 든 값, `argv`의 `--x=값`과 `--xPassword 값`을 `***`로 가린다(E5) |
| `rs-status` | 시작·끝 | `replSetGetStatus` |
| `serverstatus` | 1초 | `serverStatus` 전체 |
| `currentop` | 1초 | `$currentOp`(`allUsers: true`, `idleConnections: false`) 배열 |
| `mongotop` | 1초 | `top` 명령. OS의 `top` 파일과 이름이 겹치지 않게 `mongotop`(D5에서 바꿈. 2장 샘플은 `top`) |

OS (공통, `/proc`를 직접 읽음)

| 파일 | 언제 | 내용 |
|---|---|---|
| `diskstats`·`procstat`·`procvmstat`·`meminfo`·`interrupts`·`loadavg` | 1초 | `/proc`의 같은 파일(원본과 같은 이름) |
| `netdev`·`netsnmp` | 1초 | `/proc/net/dev`, `/proc/net/snmp`·`netstat`(원본 `netstat_s` 대체) |
| `df` | 1초 | `/proc/mounts`의 실제 파일시스템을 `statfs`로(`df -h` 형식) |
| `ps` | 시작 | `/proc/<pid>/stat`·`cmdline`으로 만든 프로세스 목록(PID, PPID, 상태, RSS KB, CPU 초, 명령줄 512자) |
| `top`·`vmstat` | 시작·전체 | 명령이 있으면 `top -bn1`, `vmstat 1 <run_time>`. 없으면 건너뜀 |
| `lsof` | 시작 | 선택(`options.lsof`): mysqld·mongod(`/proc/<pid>/comm`으로 찾음)의 `/proc/<pid>/fd` 목록, `fd N -> 대상` 줄(원본의 `ls -l` 대체 형식, 파서가 읽음) |
| `pmap` | 시작 | 선택(`options.pmap`): `pmap -x <pid>`(명령이 있을 때) |

### 5.4 안전장치

- **동시 수집 1개**(엔진 합쳐서). 수동 수집이 트리거 수집과 겹치면 Job이 끝날 때까지 기다리다 `not_after`에 EXPIRED.
- **디스크**: 상태 디렉터리 파일시스템의 여유가 1GiB 이상이고 10% 이상이어야 시작한다. 수집 중에도 1초마다 확인해 모자라면 그 자리에서 멈추고 모은 것만 올린다(`meta.json`에 `stopped: "disk"`).
- **크기**: 압축 전 200MiB를 넘으면 멈춘다(`stopped: "size"`). 묶은 뒤 압축 16MiB를 넘으면 큰 반복 파일부터 빼고 다시 묶는다(`meta.json`의 `dropped`). 수집 시간 상한은 `run_time_sec + 60초`.
- **횟수**: 트리거 수집은 `max_per_hour`·`cooldown_sec`을 지킨다. 수동 수집은 두 제한을 받지 않는다.
- **부하**: DB 연결은 엔진마다 최대 2개(트리거 1, 수집 1). 수집 항목은 정해진 쿼리만 쓰고 사용자 입력을 쿼리에 넣지 않는다. D5 실측(11.1): 30초 수집에 agent CPU 1~2%, DB 1.4~3.5%(한 코어 기준), 트리거 루프만 돌 때는 수집 없을 때와 같다.

### 5.5 묶기·보고

- 묶음: `<capture_id>.tar.gz`(파일은 접두어가 붙은 이름 그대로, 디렉터리 없음), 압축 16MiB 이하.
- 보고: outbox(`outbox-diag`)로 `POST /v1/agents/{id}/diag-captures`. 기록에는 capture_id, engine, trigger(이름·값), job_id, 메모, 시작·끝, size, sha256, 파일 목록, 오류, 멈춘 이유, `status`(`ok`·`failed`)와 **묶음(`data`)**이 들어간다. 같은 capture_id는 한 번만 받는다.
- controller가 멈춰 있으면 outbox에 쌓인다. 진단 outbox는 최대 10개·500MiB만 묶음을 가진다. 넘으면 가장 오래된 기록에서 묶음을 빼고 `status: failed`, `message: "controller에 보내지 못해 묶음을 버림"`으로 바꿔 기록만 보낸다.
- 묶음을 outbox에 넣으면 작업 디렉터리를 지운다.

### 5.6 수동 수집 Job `diag_capture`

- params `{"engine", "run_time_sec", "note"}`(`run_time_sec` 0이면 정책 값, 최대 300). 정책이 꺼져 있어도 된다. `lsof`·`pmap` 선택은 정책을 따른다. 결과 `{"capture_id", "size", "files", "stopped", "errors"}`. 묶음은 결과가 아니라 보고(outbox)로 간다.
- 권한: 모든 env operator, `confirm` 없음(DB를 바꾸지 않음). 예약(5.3)으로도 만들 수 있다.
- 웹 "지금 수집", `dbactl diag capture <host> --engine mysql [--run-time 30] [--note ...]`.

### 5.7 지표 (agent `/metrics`)

- `dba_diag_captures_total{engine,trigger,result}`(result: `ok`·`failed`·`skipped_disk`·`skipped_limit`)
- `dba_diag_last_capture_timestamp_seconds{engine}`
- `dba_diag_trigger_up{engine}`: 마지막 트리거 확인이 성공했으면 1

### 5.8 코드와 시험

- 코드: `internal/agent/diag/` — `writer.go`(파일 쓰기·`TS` 줄·세로/표 형식), `checker.go`(트리거 판정·trigger 파일), `mysql.go`·`mongo.go`(엔진 수집기와 트리거 값), `os.go`(`/proc`·`statfs`·명령), `capture.go`(안전장치·반복·묶음), `watch.go`(정책·트리거 루프·Job). outbox 상한은 `internal/agent/diagbox.go`. 엔진 접속은 `mysqleng.Engine.OpenDB`·`mongoeng.Engine.AdminClient`.
- 단위(`diag_test.go`): 트리거 판정, 묶음 만들기와 `parse.ReadBundle` 왕복, 16MiB 넘으면 큰 파일 빼기, 200MiB에서 멈춤, 디스크·동시 수집 거부, 트리거 루프의 발동과 cooldown, 정책 보관, MongoDB 경로·가리기, EJSON·세로 형식 왕복, `/proc` pid·CPU. outbox 상한은 `diagbox_test.go`.
- MySQL 8.4(`DBA_TEST_MYSQL_DSN`, `mysql_test.go`): 트리거 값, 시작·반복·끝 파일, 파서로 다시 읽기.
- 실습 수집기 시험(`lab_test.go`, `GOOS=linux go test -c`로 만든 시험 파일을 lab에서 실행, 2026-12-22): MySQL 9.7.4·26.10.0(`dba_agent`), MongoDB 9.0.8(`dba_admin`), 실제 `/proc`(lsof·pmap 켬)에서 오류 0. 부하 측정은 11.1.

## 6. 저장 (v2.0: ClickHouse, Q6)

### 6.1 배치

- env마다 로그와 같은 데이터베이스 `dba_logs_<env>`에 둔다(env 격리, [log-collection.md](log-collection.md) 6.1). `dba_logs_all`의 `merge()` 뷰에도 더한다.
- 넣기는 controller가 한다(agent는 그대로 controller에 보고, E3). 계정은 로그 중계의 넣기 계정 `clickhouse.relay`에 진단 표 `INSERT`와 `ALTER DELETE`(사람이 지울 때)를 더한다. 읽기는 `reader`(화면), 분석 시스템은 `analyzer`.
- 받는 순서: sha256·이름 규칙 확인(7.3) → 풀어서 파싱(7.4) → `diag_bundles` → 행 표들 → 마지막에 `diag_captures`(목록에 보이는 행). 중간에 실패하면 503을 돌려 agent가 다시 보내고, 같은 `capture_id`로 다시 넣은 행은 `ReplacingMergeTree`로 합쳐진다. 묶음이 깨졌으면 `diag_captures`만 `failed`로 넣는다.

### 6.2 표

모든 표에 `capture_id`, `env`, `host`, `engine`, `expire_at DateTime`(정책 `keep_days`로 계산)이 있고 `TTL expire_at DELETE`다.

| 표 | 내용 | 주요 열 | 정렬 키 |
|---|---|---|---|
| `diag_captures` | 수집 한 건(목록) | `agent_id`, `trigger_name`, `trigger_values Map(String, Float64)`, `job_id`, `status`(`ok`·`failed`), `message`, `size`, `sha256`, `files Array(String)`, `file_sizes Array(UInt64)`, `dropped`, `errors`, `stopped`, `note`, `started_at`, `finished_at`, `recorded_at` | `(env, host, started_at, capture_id)`, `ReplacingMergeTree(recorded_at)` |
| `diag_bundles` | 원본 묶음 tar.gz(내려받기·원문 보기) | `started_at`, `size`, `sha256`, `data String CODEC(NONE)`(이미 gzip) | `(env, host, capture_id)` |
| `diag_sessions` | 1초마다의 세션·작업 | `ts DateTime64(3)`, `kind`(`processlist`·`currentop`·`innodb_trx`·`lock_wait`, PostgreSQL `pg_activity`·`pg_lock_wait`), `sid`(thread id·opid), `user`, `client`, `db`, `command`, `state`, `time_sec Float64`, `waiting UInt8`(잠금 대기), `blocking_sid`(lock_wait), `plan`(MongoDB `planSummary`), `query`(원문, 64KiB), `fingerprint`(추상화 문장), `digest String`(32자리 hex, 로그와 같은 값), `norm_ver`, `attrs Map(String,String)` | `(env, host, capture_id, ts, kind, sid)` |
| `diag_status` | 1초마다의 status·serverStatus 값 | `ts DateTime64(3)`, `name LowCardinality(String)`(MySQL `Threads_running`, MongoDB 점 경로 `opcounters.insert`), `value Float64`(**원래 값**. 카운터의 초당 변화량은 분석의 일이라 계산하지 않음) | `(env, host, capture_id, name, ts)` |
| `diag_os` | 1초마다의 OS 값 | `ts DateTime64(3)`, `metric LowCardinality(String)`(`cpu.user`·`cpu.iowait`·`mem.available`·`swap.in`·`disk.<dev>.io_ms`·`net.<if>.rx_bytes`·`load.1` …), `value Float64`(원래 값) | `(env, host, capture_id, metric, ts)` |

- 행으로 풀지 않는 파일(`variables`, `innodbstatus`, `mutex-status`, `opentables`, `replica-status`, `rs-status`, `buildinfo`·`hostinfo`·`cmdline`, `top`·`vmstat`·`ps`·`df`·`lsof`·`pmap`, `trigger-*`)은 `diag_bundles`의 원문으로만 남는다.
- `diag_sessions.query`의 fingerprint·digest는 로그와 같은 규칙·코드다(MySQL은 pt-fingerprint와 같은 규칙, digest는 pt-query-digest의 query ID와 같은 값)([log-collection.md](log-collection.md) 6.4, `internal/logparse`). Sleep 세션과 MongoDB 내부 작업도 넣는다(거르는 것은 보는 쪽의 일).
- 묶음 넣기는 RowBinary 형식으로 한다(JSON은 바이너리 값을 실을 수 없음). 읽기는 `SELECT data … FORMAT RawBLOB`.

### 6.3 상한과 보존

| 항목 | 기본 | 넘으면 |
|---|---|---|
| 묶음 하나(압축) | 16MiB | agent가 큰 반복 파일부터 빼고 다시 묶음(5.4). controller는 넘는 보고를 413으로 거부 |
| 전체(controller 설정 `diag.max_total_gib`, 1~10000) | 100GiB | 받을 때 `diag_captures`의 `size` 합으로 확인해 가장 오래된 수집부터 모든 진단 표에서 지우고(`DELETE … WHERE capture_id`) Slack warning(하루 1회) |
| 보존 | 서버·엔진 정책 `keep_days`(30일) | 행마다 `expire_at`, ClickHouse TTL이 지운다. `failed`는 7일 |

- 크기 추정(실측 묶음 기준): 서버 100대가 하루 2번, 30일이면 묶음 약 6GB. 행 표는 묶음보다 작다(30초 MySQL 수집에 세션 수백~수천 행, status 약 1만 행, OS 약 3천 행. ClickHouse 압축 뒤 묶음의 절반 안팎으로 본다, D6 실측으로 확인).
- 메타DB 백업은 더 이상 진단만큼 커지지 않는다. ClickHouse의 진단 데이터는 백업하지 않는다(최대 30일(정책으로 90일까지), 다시 만들 수 없지만 잃어도 되는 기록).

## 7. controller

### 7.1 메타DB

v1.1의 마이그레이션 `0022_diag.sql`이 만든 표 중 **`diag_policies`만 남는다**. D6의 마이그레이션(`0030_diag_clickhouse.sql`)이 `diag_blobs`·`diag_captures`를 지운다(Q10). 수집 기록은 ClickHouse `diag_captures`(6.2)에 있다.

```
diag_policies(env, hostname, engine, enabled, interval_sec, run_time_sec, cooldown_sec, max_per_hour,
              keep_days, notify, triggers JSON, options JSON, updated_by, updated_at)  -- PK(env, hostname, engine)
```

memstore와 MySQL store를 같은 contract test로 확인한다. 진단 기록의 store는 ClickHouse(`internal/clickhouse`)이고, 시험은 `DBA_TEST_CLICKHOUSE_URL`로 한다.

### 7.2 API

agent (mTLS)

| 메서드 | 경로 | 용도 |
|---|---|---|
| GET | `/v1/agents/{id}/diag-policy?engine=` | 정책(4.4) |
| POST | `/v1/agents/{id}/diag-captures` | 수집 보고와 묶음(5.5). 같은 id는 200으로 무시(다른 agent가 보낸 같은 id는 409), 묶음 16MiB 넘으면 413(요청 본문 상한은 base64 포함 약 23.3MiB). 받을 때 sha256, 파일 목록과 묶음 내용의 일치, 7.3의 거부 규칙을 확인하고, 어긋나면 기록만 `failed`(`message: "묶음 확인 실패: ..."`)로 남긴다. ClickHouse 넣기가 실패하면 503(agent outbox가 다시 보냄), ClickHouse가 설정되지 않았으면 410(agent는 그 기록을 버림, Q9) |

운영자 (unix socket·웹)

| 메서드 | 경로 | 권한 |
|---|---|---|
| GET | `/v1/diag/captures?env=&host=&engine=&trigger=&status=&from=&to=&limit=` | viewer. `from`·`to`는 RFC3339 또는 `YYYY-MM-DD`, `limit` 기본 200·최대 1000 |
| GET | `/v1/diag/captures/{id}` | viewer(메타·파일 목록) |
| GET | `/v1/diag/captures/{id}/files/{name}?page=` | 8장 상세 권한. 파일 그대로(text/plain), `page=N`이면 N번째 `TS` 페이지만(`X-Pages`에 페이지 수) |
| GET | `/v1/diag/captures/{id}/search?q=&file=&context=` | 8장 상세 권한. `q` 1~200자, 결과는 파일별 `{file, lines:[{line, text, match}], full}`, 전체 2000줄까지 |
| GET | `/v1/diag/captures/{id}/download` | 8장 상세 권한(tar.gz 그대로) |
| DELETE | `/v1/diag/captures/{id}` | 8장. 그 수집의 모든 진단 표 행을 지운다(ClickHouse `DELETE … WHERE capture_id`). 누가 지웠는지는 감사 로그 `diag.delete`에만 남는다. 없으면 404 |
| POST | `/v1/diag/captures` | operator. `{hostname, engine, run_time_sec, note}` → `diag_capture` Job(`not_after` 10분). `POST /v1/jobs`·예약으로 만든 Job도 같은 params 확인을 거친다 |
| GET | `/v1/diag/policies[?host=]` | viewer. 서버마다 인벤토리에 있는 엔진의 정책(없으면 기본값, `builtin`) |
| GET·PUT | `/v1/diag/policies/{host}?engine=` | viewer·operator. PUT은 `api.DiagPolicy.Validate`를 거치고 감사 `diag.policy`(이전 값 포함) |

### 7.3 읽기 (ClickHouse → 캐시)

- 원문·검색을 처음 열 때 controller가 `diag_bundles`에서 묶음을 읽어(`FORMAT RawBLOB`) sha256을 확인하고 `<state_dir>/diag-cache/<capture_id>/`(0700)에 푼다. 셸 명령을 쓰지 않는다(`archive/tar` + `compress/gzip`). 내려받기는 풀지 않고 그대로 흘려 보낸다.
- 풀 때 거부: 일반 파일이 아닌 것(링크·디렉터리·장치), 이름이 `^\d{4}(_\d\d){5}-[A-Za-z0-9_.-]+$`가 아닌 것, 파일 200개 초과, 파일 하나 512MiB 초과, 합계 1GiB 초과. 요청의 `name`도 같은 규칙과 그 묶음의 파일 목록으로 확인한다(원본의 경로 조작 문제, 12.2). 받을 때(6.1)도 같은 규칙으로 확인한다.
- 캐시는 최대 2GiB, 마지막 사용 뒤 24시간에 지운다. 풀 때와 보존 작업 때 정리한다(오래 안 쓴 것부터). 풀기는 한 번에 하나, 임시 디렉터리에 다 푼 뒤 이름을 바꾼다. 수집을 지우면 그 캐시도 지운다.

### 7.4 파서 (`internal/diag/parse`)

입력은 `io.Reader`, 셸 실행 없음. 원본 모델의 함수(12.1)를 옮겼다. **v2.0에서는 받을 때 ClickHouse 행을 만드는 데 쓴다**(화면의 `view` 응답은 지움). 아래 표에서 ~~지운 줄~~은 해석용이라 D6에서 지우고, OS 파일을 행으로 바꾸는 `OSMetrics`(`procstat`·`meminfo`·`procvmstat`·`diskstats`·`netdev`·`netsnmp`·`loadavg` → `diag_os`)를 더한다.

| 함수 | 입력 | 결과 |
|---|---|---|
| `ReadBundle`, `ValidName`, `SplitName` | 수집 묶음 tar.gz | 파일마다 콜백. 7.3의 거부 규칙과 한도(`DefaultLimits`). `tar -C dir .`의 `./`는 받아 RainGauge 묶음도 읽는다 |
| `SplitPages`, `ParseTS` | 반복 파일 | `TS` 줄로 나눈 페이지(시각, 줄). 원본 `get_file_pages`가 빠뜨리던 마지막 페이지도 넣는다 |
| `Mysqladmin` | `mysqladmin` | 변수별 시계열(`Series`, → `diag_status`). 행은 `| `로 시작하고 `|`로 끝나는 줄만이라 여러 줄 값(`Rsa_public_key`)은 통째로 빠진다. 표 머리마다 한 샘플 |
| ~~`Delta`, `MySQLGauge`, `MySQLPresets`, `Preset.Resolve`~~ (지움) | 시계열 | 카운터 차이(첫 값·감소는 빈 값), 9.3 프리셋. 프리셋 항목 `a|b`는 버전마다 다른 이름 중 있는 것 |
| `Vertical` | `processlist`·`innodbstatus`·`innodb-trx`·`lock-waits`·`replica-status` | 행 목록(processlist·innodb-trx·lock-waits → `diag_sessions`). 열 이름은 같은 폭으로 오른쪽 정렬된 줄만, 열은 순서대로만 인정해 여러 줄 값 안의 `Buffer: x` 같은 줄이 열이 되지 않는다. 행이 하나인 파일은 열 목록을 준다(`ColumnsInnoDBStatus`) |
| ~~`MutexDeltas`~~ (지움) | `mutex-status1`·`2` | 이름별 차이, 큰 순(원본은 줄 위치로 맞췄고 이것은 이름으로 맞춘다) |
| ~~`Lsof`~~ (지움) | `lsof` | 전체·삭제된 파일 수, 종류별·디렉터리별 개수. lsof 출력과 `ls -l /proc/<pid>/fd` 둘 다 |
| `Grep` | 모든 텍스트 파일 | 고정 문자열, 대소문자 무시, 앞뒤 줄(최대 20), 결과 줄 수 상한 |
| `EJSONPages` | MongoDB 반복 파일 | 페이지별 문서. 깨진 페이지는 빈 문서로 두고 나머지는 읽는다 |
| `ServerStatusSeries` (→ `diag_status`), ~~`MongoPresets`, `MongoCounter`~~ (지움) | `serverstatus` | 숫자 잎마다 점 경로 시계열(최대 2만 개). `$numberLong`·`$date` 등을 읽는다 |
| `CurrentOps` | `currentop` | 작업 표(→ `diag_sessions`)(opid, 클라이언트, 사용자, 실행 시간, plan, 잠금 대기, 명령 4KiB). 드라이버 필드(`lsid`·`$clusterTime` 등)는 뺀다. 내부 스레드와 기다리는 `hello`는 `Background` |

시험: `testdata`의 실측 샘플 3개를 `ReadBundle`로 읽어 파서 결과를 `testdata/golden/*.json`과 비교한다(`go test -run Sample -update`로 다시 만든다). fuzz 4개(`FuzzReadBundle`·`FuzzText`·`FuzzEJSON`·`FuzzGrep`)는 실패 없이 각 45초, 합계 약 970만 번 돌렸다(2026-12-22).

### 7.5 보존

- 보존은 ClickHouse TTL이 한다(6.3): 받을 때 정책의 `keep_days`(정책이 없으면 30일, `failed`는 7일)로 `expire_at`을 정한다. 정책의 `keep_days`를 바꿔도 이미 들어간 수집에는 적용되지 않는다.
- 전체 상한(6.3)은 받을 때 확인한다. controller 보존 작업은 진단 캐시만 정리한다.
- 감사 로그 `diag.delete`(사람이 지운 것).

### 7.6 알림·감사

- Slack(`notify: info`): 트리거 수집이 기록되면 info(prod는 warning). 같은 서버는 첫 수집부터 10분 동안 모아 한 메시지로 보낸다(“db-prod-01 진단 수집 3건: mysql threads_running 182 (<id>), …”, 파일백업 알림과 같은 방식). 수동 수집은 알리지 않는다.
- 감사 로그: `diag.policy`(정책 변경), `job.create`(수동 수집), `diag.delete`, **`diag.view`**(prod 수집의 상세·검색·다운로드를 처음 열 때, 사람·수집마다 하루 1번).

### 7.7 코드와 시험

- 코드: `internal/controller/store/diag.go`·`memdiag.go`·`mysqldiag.go`(정책만, 마이그레이션 `0022_diag.sql`·`0030_diag_clickhouse.sql`), `internal/controller/server/diag_handlers.go`(API)·`diag_records.go`(기록·묶음·행 store: ClickHouse `chDiag`, 테스트용 메모리 `memDiag`)·`diag_store.go`(받기 확인, 전체 상한, Slack, 캐시, `expire_at`), `internal/diag/parse/rows.go`(행 만들기), `deploy/clickhouse/0003_diag.sql`, `internal/opclient`, `cmd/dbactl/diag.go`. Job 권한은 `policy.JobDiagCapture`(5.6).
- store contract(메모리·MySQL 8.4): 정책, 수집 기록·묶음·필터·정렬, 묶음 지우기, 16MiB 묶음 저장(`max_allowed_packet`).
- server(`diag_test.go`): 실측 샘플 묶음으로 보고, 재전송, 다른 agent, sha256·파일 목록 불일치, 413, 잘못된 값 거부. 권한(prod viewer 상세 403, dev viewer 허용, 다른 env 404), `diag.view` 하루 1번, 파일 페이지·검색·다운로드, 삭제 권한(prod admin)과 캐시 정리, 삭제 뒤 404, 정책 목록·검증·감사·agent 조회, 수동 수집 Job, 전체 상한과 Slack 경고·묶음 알림, 수동·failed는 알리지 않음, `expire_at`(keep_days 기본 30일, failed 7일), ClickHouse 없으면 410. `diag_ch_test.go`(`DBA_TEST_CLICKHOUSE_URL`): relay 계정으로 다섯 표에 넣고 reader로 읽기·목록·묶음·합계, 행 수가 파싱 결과와 같음, 세션 digest가 `logparse`의 값과 같음, failed의 `expire_at`, 삭제가 다섯 표에서 모두 지움.
- e2e(`test/e2e/diag_test.go`): 실제 controller에 agent의 `diag.Capturer`가 mTLS로 보고 → opclient로 목록·다운로드·페이지·검색 → 수동 수집 Job 처리기 실행 → 삭제와 감사.

## 8. 권한

| 동작 | dev·stg | prod |
|---|---|---|
| 목록, 트리거·크기·파일 목록 | viewer | viewer |
| 상세(파일 원문·검색·다운로드) | viewer | **operator**(감사 `diag.view`) |
| 수동 수집 | operator | operator |
| 정책 변경 | operator | operator |
| 수집 삭제 | operator | admin |

## 9. 화면

### 9.1 메뉴

상단 메뉴 **서버진단**(`/diag`). 위 버튼 `수집 목록` · `정책`. 기존 `layout.html`·`app.css`·화면 JS(`monitor.js`)를 쓴다. v2.0에서 그래프·요약·증상 안내·이전/다음 비교를 지웠다(Q8). ClickHouse가 없으면 "진단 저장소(ClickHouse)가 설정되지 않아 서버진단이 꺼져 있습니다(controller.yaml의 log.clickhouse_url)."만 보인다.

화면은 다른 화면처럼 운영자 API를 같은 사람으로 호출해 읽는다(웹 허용 목록 `webAPI`에 진단 API 10개, `view`는 지움). 웹에서 수동 수집은 `POST /v1/diag/captures`로만 만들고 일반 `POST /v1/jobs`의 `diag_capture`는 막는다. dbactl은 둘 다 쓸 수 있다.

### 9.2 목록 (`/diag`)

- 왼쪽 필터: env, 서버, 엔진, 트리거, 기간(24시간·7일·**30일**(기본)·전체), 최대 500건. 표: 시각, 서버, 엔진, 트리거(값), 크기, 상태, 메모. (서버별 수집 타임라인 막대는 v2.0에서 지움)
- operator 이상인 서버가 있으면 `지금 수집`(서버·엔진·시간·메모) → 만든 Job 화면으로 간다.

### 9.3 상세 (`/diag/{id}`)

- 위: 서버·엔진·트리거·값·시각·크기·멈춘 이유·뺀 파일, `내려받기 (.tar.gz)`(`/api/v1/diag/captures/{id}/download`), `삭제…`(서버 이름을 입력해 확인).
- 탭 둘: `파일`(묶음의 파일 목록 → 원문. 반복 파일은 `TS` 1초 페이지로 넘기고 시각을 고름. 2MiB에서 자름) · `검색`(문자열, 대소문자 무시, 앞뒤 줄).
- 해석해서 보여 주는 것(요약, processlist·currentOp 표, status·serverStatus·OS 그래프, InnoDB·mutex·lock 대기 표, Sleep 숨기기, 이전/다음 수집)은 없다. 같은 자료는 ClickHouse 행 표(6.2)에 있고, 보는 화면은 분석 시스템이 만든다.
- 묶음에 없는 파일은 목록에 없다. 상세 권한이 없으면(prod viewer) 트리거 값과 파일 목록, "operator 이상만 볼 수 있습니다" 안내만 보인다.

### 9.4 정책 (`/diag?tab=policy`, `/diag/policy?host=&engine=`, 서버 상세 "진단" 카드)

- 목록: 서버·엔진별 상태, 트리거, 수집, 제한, 보존, 바꾼 사람.
- 수정: 켬·끔, 수집 시간, 쉬는 시간, 시간당 최대, 보존, 알림, 선택 수집, 트리거 표(지금 것 + 빈 줄, 10줄까지, 이름을 비우면 지움: 이름·출처·변수·조건·값·초당·연속 횟수). 권한이 없으면 읽기 전용. 검증은 API(`api.DiagPolicy.Validate`)가 하고 오류를 폼에 적는다.
- 이름 칸은 추천 트리거 목록(`api.DiagTriggerPresets`: 기본 트리거 + MySQL `threads_connected`·`row_lock_waits`·`qps`·`slow_queries`·`aborted_connects`·`tmp_disk_tables`, MongoDB `connections`·`queue_readers`·`queue_writers`·`qps`·`page_faults`)이 펼쳐지는 입력이고, 빈 줄에서 고르면 변수·초당·조건·기준·연속 횟수가 채워진다(기준은 예시). 변수 칸은 자주 쓰는 status 변수·serverStatus 경로 목록(`api.DiagVars`)이 펼쳐진다. 둘 다 목록에 없는 것을 직접 쓸 수 있다. 목록의 변수는 실측 샘플에 있는지 시험한다(`parse` `TestDiagPresetVars`).
- 서버 상세 "진단" 카드(DB 엔진이 있는 서버만): 정책 상태, 최근 수집 3건, `지금 수집`. 그대로 둔다.

### 9.5 코드와 시험

- D6에서 `web_diag.go`의 SVG 그래프·요약·보기 탭과 `diagcapture.html`의 해당 부분을 지우고, `web_diag_test.go`를 파일·검색 탭 기준으로 고친다. 아래는 v1.1 기준이다.

- 코드: `internal/controller/server/web_diag.go`(목록·상세·정책 화면, SVG 그래프, 서버 카드), 템플릿 `diag.html`·`diagcapture.html`·`diagpolicy.html`·`server.html`("진단" 카드), `static/monitor.js`(수집·삭제·정책 저장), `app.css`(그래프 색 `ln0`~`ln7`).
- `web_diag_test.go`(샘플 묶음 두 개로 모든 탭을 그려 보고 오류 없음, prod viewer는 내용·삭제 없음, operator는 prod 삭제 없음·admin은 있음, 정책 수정 읽기 전용, 서버 카드), `web_perm_test.go`(진단 API: 웹과 소켓이 같은 답, 웹 `POST /v1/jobs` diag_capture는 403), 스크린샷(두 역할 × 두 테마, 정책 저장·지금 수집 흐름, CSP·스크립트 오류 없음).

### 9.6 분석 방법 (v2.0에서 지움)

트리거 파일 → 요약 → 원인 쪽 파일로 좁히는 방법과 증상별로 먼저 볼 곳은 해석의 일이라 이 문서에서 지우고, 분석 시스템의 설계로 넘긴다([log-collection.md](log-collection.md) 16장). v1.1의 내용은 git 이력(`docs/diag.md`, 2026-12-22)에 있다. 원문은 `파일`·`검색` 탭과 `dbactl diag show·search·download`로 계속 볼 수 있다.

## 10. dbactl

```
dbactl diag list [--env] [--host] [--engine] [--trigger] [--status] [--since 24h] [--limit 200]
dbactl diag show <capture-id> [--file <이름|종류>] [--page N]
dbactl diag search <capture-id> <문자열> [--file <이름|종류>] [--context 3]
dbactl diag download <capture-id> [-o 파일|-]
dbactl diag capture <host> --engine mysql|mongodb|postgresql [--run-time 30] [--note ...]
dbactl diag delete <capture-id> --confirm <host>
dbactl diag policy get [<host>]
dbactl diag policy set <host> --engine mysql [--enable|--disable] [--run-time] [--cooldown] [--max-per-hour] [--keep-days] [--notify off|info]
                       [--trigger 'threads_running:status:Threads_running>150x5'] [--drop-trigger <이름>] [--clear-triggers] [--lsof] [--pmap]
```

- `--file`은 파일 이름 전체나 종류(`processlist`, `mysqladmin`, `serverstatus` …)를 받는다.
- 트리거 형식 `이름:source:변수[/s]>값[xN]`. `/s`는 초당 비율(delta), `xN`은 연속 횟수(기본 1). 예: `qps:status:Questions/s>20000x3`, `lag:replica_lag:>300x3`, `cpu:cpu:>90x5`, `conns:server_status:connections.current>5000x3`. 같은 이름은 바꾸고 없으면 더한다.
- `delete`는 `--confirm <host>`가 있어야 한다(묶음은 되돌릴 수 없음).
- `show`는 원문만 보여 준다. v1.1의 `--file` 종류 별칭은 그대로 둔다.

## 11. 시험

- 단위: 트리거 판정(연속·delta·재시작), 안전장치, 파일 이름 규칙, 파서 골든·fuzz, 캐시 풀기 거부 규칙.
- store contract test, 권한 표(8장)를 `web_perm_test.go`에.
- e2e: 수동 수집 Job → 보고 → 기록·묶음 → 상세·검색·다운로드, prod viewer 거부, 보존 삭제, 전체 상한.
- 스크린샷(v2.0): 목록, 상세(파일·검색), 정책 목록·수정, prod viewer 화면, ClickHouse 없음 화면, 정책 저장·지금 수집 흐름.
- D6: 받기 → ClickHouse 다섯 표에 행이 들어감(실측 묶음 3개 골든), 같은 묶음 다시 보내기는 합쳐짐, ClickHouse 정지 중 503과 outbox 재전송, 삭제가 다섯 표에서 모두 지움, `expire_at`, 세션의 digest가 같은 쿼리의 slow log digest와 같음.
- 실습(D5): MySQL 9.7·26.10, MongoDB 8.3·9.0에서 부하로 트리거 → 수집 → 화면, 수집 부하(CPU, 묶음 크기) 측정(11.1). MySQL 8.4는 Go 시험(`mysql_test.go`)으로 확인한다.

### 11.1 실습 결과 (D5, 2026-12-22)

`lab.sh deploy`로 지금 소스를 실습(16코어 Docker VM을 모든 컨테이너가 나눠 씀. 처음 6GB, 도중에 10GB로 늘림)에 올리고 `dbactl`로 수집했다. CPU는 `/proc/<pid>/stat`의 utime+stime 차이(한 코어 기준 %).

| 서버 | 엔진 | 수집 | 시간 | 파일 | 묶음 | agent CPU | DB CPU |
|---|---|---|---|---|---|---|---|
| db1 | MySQL 9.7.4 | 수동 | 30초 | 25 | 188KB(압축 전 2.6MB, `mysqladmin` 1.7MB) | 1.4% | 3.5% |
| db2 | MySQL 26.10.0 | 수동 | 30초 | 25 | 192KB | 1.0% | 3.5% |
| db2 | MySQL 26.10.0 | 트리거 `Threads_running>8x3` | 20초 | 25 | 140KB | 0.5% | 0.6% |
| db1 | MongoDB 8.3.17 | 수동 | 30초 | 20 | 872KB | 1.8% | 2.9% |
| db3 | MongoDB 9.0.8 | 수동 | 30초 | 20 | 1.0MB(압축 전 `serverstatus` 4.7MB) | 1.9% | 1.4% |
| db1·db3 | MongoDB 8.3·9.0 | 수동(`mongotop` 고친 뒤) | 10초 | 21 | 329·374KB | - | - |
| db3 | MongoDB 9.0.8 | 트리거 `connections.current>30x3` | 20초 | 21 | 703KB | 1.4% | 1.6% |
| db2 | MySQL 26.10.0 | 트리거, controller 멈춘 동안 | 20초 | 25 | 130KB | - | - |

- 기준(수집 없음): agent 0.3%, mysqld 0.4%, mongod 0.9%. 정책을 켜 트리거 루프만 돌 때도 agent 0.3%, mysqld 0.5%로 차이가 없다.
- 트리거: db2에 `SELECT SLEEP(40)` 12개 → Threads_running 2→14, 세 번째 확인(04:40:43)에 수집 시작. trigger 파일에 앞 30초의 모든 트리거 값이 있다. cooldown 120초 안이라 두 번째 수집은 없었다. db3은 mongosh 하나에서 연결 30개를 열어 connections.current 6→70, 세 번째 확인(05:45:33)에 수집 시작.
- controller가 멈춘 동안(05:47:01~05:47:47) db2에서 트리거 수집: 묶음이 `outbox-diag`에 남아 있다가 controller를 켠 뒤 약 37초에 보고돼 목록에 나왔고 outbox는 비었다(유실 없음).
- 화면: 실습 묶음 6개(MySQL 9.7·26.10, MongoDB 8.3·9.0, 트리거 수집 2개 포함)를 `TestDiagWebBundles`(`DBA_DIAG_BUNDLES=<dbactl diag download 폴더>`)로 모든 탭·OS 종류·파일을 그려 오류 없음, 요약 처음→끝·1초 페이지·그래프·InnoDB가 채워짐을 확인했다.
- MySQL 8.4는 실습에 없다(메이저 업그레이드 실습으로 9.7·26.10이 됨). 수집기는 Go 시험 MySQL 8.4(`mysql_test.go`)에서 확인한다.
- 실습에서 고친 것:
  - MongoDB `top` 명령과 OS `top -bn1`이 같은 `top` 파일에 섞였다. MongoDB 쪽을 `mongotop`으로 바꿨다(5.3). 웹 `top` 탭은 `mongotop`, 없으면 2장 샘플의 `top`.
  - `dbactl diag show`가 트리거 값을 자릿수 그대로(`cpu=0.37453183520599254`), map 순서로 찍었다. 웹과 같이 정수 또는 소수 둘째 자리, 이름순으로 바꿨다.
- 부하를 만들 때 주의: MongoDB 연결을 늘리려고 `mongosh` 15개(각각 Node 프로세스)를 띄우자 6GB Docker VM의 메모리와 swap이 바닥나 Docker 엔진이 응답하지 않았고, Docker Desktop을 재시작했다(VM 메모리 10GB로 늘림). agent 수집이 아니라 부하 도구 문제다. 연결 부하는 mongosh 하나에서 `new Mongo(uri)`로 여러 연결을 여는 방식으로 만들었다.
- 기본값(4.3): 바꾸지 않는다. 트리거 루프는 재지 못할 만큼 가볍고(1초 확인, 연결 1개), 30초 수집은 agent 2% 이하·DB 4% 이하, 묶음은 MySQL 약 0.2MB·MongoDB 약 1MB로 6.2의 추정(0.4~1MB)과 전체 상한(당시 20GiB) 안이다. MongoDB 묶음의 대부분은 1초마다 `serverStatus` 전체(약 155KB/초, 압축 전)라서, `run_time_sec` 300초면 압축 약 10MB로 묶음 상한 16MiB 아래다.

## 12. 원본 RainGauge

RainGauge 서버(PHP)의 역할은 controller가, 에이전트(Bash + pt-stalk)의 역할은 agent가 맡는다. 인증·비밀·배포·보존·알림은 dbaagent에 있던 것을 쓰고, 트리거·수집기·파서·화면만 새로 만들었다.

| 원본 구성요소 | 파일 | 하는 일 | dbaagent |
|---|---|---|---|
| 웹 컨트롤러 | `index.php`, `lib/RainGauge.php` | action: index, server, sample, prevtime/nexttime, search_sample, download, upload, api(list_samples) | 운영자 API(7.2), 웹 진단 메뉴(9장) |
| 모델 | `lib/RainGaugeModel.php` | `collected/<host>:<port>/`의 tar.gz 목록·압축 해제·파싱 | ClickHouse `diag_captures`·`diag_bundles`(v2.0, v1.1은 메타DB), 파서(7.4) |
| 설정 | `conf/config.inc.php` | `non_delta_status_vars`, `status_presets` | v1.1 그래프 프리셋, v2.0에서 지움 |
| 화면 | `views/*.php` | Bootstrap 2, jQuery 1.7, Flot | 기존 웹 스타일(v1.1 서버 SVG 그래프는 v2.0에서 지움) |
| 데몬 | `scripts/raingauge_service`, `raingauge_rc` | init.d로 `pt-stalk-raingauge --daemonize`. 비밀번호가 rc 파일 평문과 `-p` 인자에 있음 | agent 안의 루프(5.1), `dba_agent`·`dba_admin` 계정 비밀 파일 |
| 트리거 | `scripts/raingauge_triggers.sh` | `trg_plugin`이 `triggered\|threshold\|name` 줄 출력. 델타는 파일 `saved_trigger_values`에 보관 | 서버·엔진별 정책(4장), 델타는 메모리 |
| 수집 | `scripts/pt-stalk-raingauge` | pt-stalk 수정본(`--exec-after-sleep`, 트리거별 연속 횟수) | Go 수집기(5.3) |
| 전송 | `scripts/raingauge_package_and_send.sh` | tar.gz로 묶어 `curl -F file=@... index.php?action=upload` | outbox + mTLS(5.5) |
| cron 정리 | | | controller 보존 작업(7.5) |

### 12.1 옮긴 모델 함수

| PHP | 내용 | dbaagent |
|---|---|---|
| `list_samples`, `get_collection_graph`, `get_server_list` | 파일 이름 `YYYY_MM_DD_HH_MM_SS`에서 시각, `-trigger-` 파일에서 트리거 이유 | `diag_captures` 조회(v1.1 서버별 타임라인은 v2.0에서 지움) |
| `get_sample` | `tar -zxf`로 /tmp에 풀고 파일 목록 | `ReadBundle`(`archive/tar` + `compress/gzip`, 이름 검증, 크기 제한), 캐시(7.3) |
| `get_file_pages` | `^\s*TS\s*\d+\.\d+` 줄로 페이지 분할 | `SplitPages` |
| `parse_mysqladmin` | `\| name \| value \|` 표 파싱, `non_delta_status_vars` 외에는 델타 | `Mysqladmin`, `Delta` |
| `parse_rows_to_result_set` | `\G` 형식(processlist) → 행, 화면에서 Sleep 제외 | `Vertical` |
| `get_mutex_deltas` | mutex-status1/2 차이, 큰 순 | `MutexDeltas` |
| lsof 요약 | 1열·5열별 개수 | `Lsof` |
| `search_sample` | `grep -h -ri -C<n>` | `Grep` |
| `pmp_summary`, `sift` | awk로 스택 묶기, 외부 `pt-sift` | 옮기지 않음(13장). 파일 형식을 pt-stalk와 같게 두어 나중에 쓸 수 있게 했다 |

### 12.2 옮기지 않은 원본의 보안 문제

- `download`·`get_file`·`get_sample`: 파라미터로 경로 조작이 된다(코드 주석에도 "horribly insecure"). → 이름 규칙과 그 묶음의 파일 목록으로 확인(7.3).
- `search_sample`(grep), `get_sample`·`extract_trigger`(tar), `pmp_summary`(awk): 사용자 입력이 셸 명령에 그대로 들어간다. → 셸을 실행하지 않는다(7.3, 7.4).
- `upload`: 인증이 없고 `hostname`으로 저장 경로를 바꿀 수 있다. → agent mTLS, 기록의 서버는 인증서의 agent로 정한다(7.2).
- 비밀번호가 rc 파일 평문과 프로세스 인자에 보인다. → agent의 비밀 파일(0600)과 Go 드라이버 접속.

## 13. 2차로 미룬 것

- gdb 스택(pmp)·strace·tcpdump·oprofile 수집(gdb 패키지 없음, 대상 프로세스를 멈춤).
- MySQL error log·mongod log 꼬리(2차 로그 분석과 함께).
- Alertmanager webhook으로 수집 Job 자동 생성.
- 진단 해석(요약·그래프·증상 안내·수집 간 비교·평소 수집과 견주기), 알림 원인 분석에 진단 포함: 분석 시스템([log-collection.md](log-collection.md) 16장).
- pt-sift 같은 요약 보고서(분석 시스템).

## 14. 단계

| 단계 | 내용 | 끝났다는 기준 |
|---|---|---|
| D0~D5 | v1.1 구현(메타DB 저장, 화면 전부) | **됨**(2026-12-22) |
| D6 | 저장을 ClickHouse로(Q6·Q7): 스키마 `deploy/clickhouse/0003_diag.sql`(env마다 다섯 표, `all` 뷰, 계정 권한), controller 받기·파싱·넣기, 읽기·내려받기·삭제를 ClickHouse에서, 메타DB `diag_blobs`·`diag_captures` 지움(Q10), ClickHouse 없으면 꺼짐(Q9). 화면·API·파서에서 해석 기능 지움(Q8) | 실습에서 트리거 수집이 다섯 표에 보이고 원문·검색·내려받기가 되며 메타DB에 진단 행이 없음. 수집 부하는 11.1과 같음. **구현함**(2026-12-24): 시험(`diag_test.go`, `diag_ch_test.go`, e2e) 통과. 실습 확인(2026-12-24): 수집·저장·CLI 검색·내려받기, 웹 수집 목록·상세의 파일 탭(목록·원문 보기)·검색 탭(앞뒤 줄·강조). 파일 원문이 목록 아래로 떨어지던 배치를 오른쪽 칸으로 고침 |

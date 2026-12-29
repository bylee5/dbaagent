# 설정 적용 (`config_apply`) 설계

- 판: v1.3 (2026-12-26, MSSQL 재시작 옵션 9.1). v1.2(2026-12-26): 웹에서 설정 롤아웃 10.1. v1.1(2026-12-25): PostgreSQL 7장·MongoDB 8장·MSSQL 9장·웹 10장·롤아웃 11장
- 관련: [DESIGN.md](DESIGN.md) 8.2(설정 파일 이력), 11.2 로드맵 3번, [log-collection.md](log-collection.md) 11.2(MySQL audit), [conf-backup-redesign.md](conf-backup-redesign.md) 13(파일 복원)

## 1. 목표와 범위

| 들어가는 것 | 빠지는 것(이 판) |
| --- | --- |
| MySQL `my.cnf`의 `[mysqld]` 옵션을 바꾸고 실행 중인 서버에 반영(`SET GLOBAL`, 필요하면 재시작) | SQL Server 장애 조치 클러스터(FCI)의 재시작(클러스터 관리자가 함) |
| PostgreSQL 설정을 `conf.d/zz-config-apply.conf`에 쓰고 reload 또는 재시작으로 반영(v1.1, 7장) | 설정 지우기(지금은 값 바꾸기만) |
| MongoDB `mongod.conf`의 키를 쓰고 명령(`setParameter`·`profile`) 또는 재시작으로 반영(v1.1, 8장) | |
| MSSQL `sp_configure` 옵션 중 바로 반영되는 것(v1.1, 9장) | |
| 바뀐 파일을 파일백업 이력에 이 Job이 바꾼 것으로 남김 | |
| 웹 화면 `/config/apply`(v1.1, 10장) | |
| 프리셋: `mysql-audit`(log-collection.md 11.2), `mysql-audit-off` | |
| 웹에서 여러 서버에 롤아웃(v1.2, 10.1. MSSQL 제외) | |
| 여러 서버에 한 번에: change 동작 `config`와 롤아웃(v1.1, 11장) | |

사본으로 파일을 통째로 되돌리는 것은 1차 `conf_restore`(파일 복원)가 한다. `config_apply`는 옵션 몇 개를 값으로 바꾸는 일이다.

## 2. Job

```json
{"engine": "mysql", "set": {"server_audit_logging": "ON", "server_audit_events": "CONNECT,QUERY_DDL,QUERY_DCL"}, "restart": false}
```

- 옵션 이름: `a-z 0-9 _ -`. 파일이 이미 `loose-` 형태로 쓰고 있으면 그 줄을 바꾼다(rpmbuilder는 플러그인 옵션을 `loose-server_audit_*`로 씀). 없으면 준 이름 그대로 `[mysqld]` 끝에 붙인다.
- 값: 줄바꿈·따옴표·역슬래시·`#`는 받지 않는다(파일과 `SET GLOBAL` 문장을 깨지 않게).
- 막는 옵션: agent가 기대는 경로·PITR 설정(`datadir`, `socket`, `port`, `log_error`, `log_bin`·`disable_log_bin`·`skip_log_bin`, `gtid_mode`, `enforce_gtid_consistency`, `server_id`, `init_file`, `skip_grant_tables`, `skip_networking`, `plugin_load`·`plugin_load_add`).
- 권한: operator. prod는 admin과 `confirm`. `restart: true`면 모든 env에서 `confirm`.

## 3. 순서

1. 사전 확인: MySQL을 agent가 관리한다, 옵션을 파일에 쓸 수 있다(`[mysqld]`가 하나), 서버에 접속된다.
2. 인스턴스 잠금. 파일과 실행 중인 값을 읽어 결과에 `old`·`running`으로 남긴다.
3. 파일을 쓴다(소유자·권한 유지, 줄 끝에 `# dba-agent config_apply <Job ID>`).
4. 옵션마다 `SET GLOBAL`.
   - 읽기 전용 변수(오류 1238)나 아직 없는 변수(1193, 플러그인이 안 올라온 경우)는 재시작이 필요하다고 표시한다.
   - 그 밖의 오류: 이미 바꾼 값을 되돌리고 파일을 원래대로 쓴 뒤 실패.
5. 재시작이 필요한 옵션이 있으면:
   - `restart`가 없으면: 실행 중인 값을 되돌리고 파일을 원래대로 쓴 뒤 실패("restart로 다시 실행").
   - 있으면: `mysqld` 재시작. 뜨지 않으면 파일을 원래대로 쓰고 다시 띄운 뒤 실패.
6. 실행 중인 값을 다시 읽어 바란 값과 같은지 본다(`ON`=`1`, 숫자는 값으로 비교, 쉼표 뒤 공백 무시). 다르면 실패(파일은 바뀐 채, 메시지에 실행 중인 값).
7. 결과: 옵션마다 `name`(파일의 이름), `old`, `new`, `running`, `applied`(`live`·`restart`), `restarted`.

- `SET PERSIST`는 쓰지 않는다. 값이 파일백업이 보는 my.cnf 밖(`mysqld-auto.cnf`)에 남기 때문이다.
- 파일 변경은 Job 동안 configwatch의 Hold로 이 Job에 붙는다. 파일백업 정책이 켜져 있으면 이력에 실행자(Job ID)와 바뀐 옵션이 나온다.

## 4. dbactl

```bash
dbactl conf apply db-stg-01 --preset mysql-audit --wait
dbactl conf apply db-stg-01 --engine mysql --set long_query_time=2 --set slow_query_log=ON
dbactl conf apply db-prod-01 --engine mysql --set table_open_cache_instances=8 --restart --confirm db-prod-01
```

## 5. MySQL audit 켜기 (log-collection.md 11.2)

- 프리셋 `mysql-audit`: `server_audit_logging=ON`, `server_audit_events=CONNECT,QUERY_DDL,QUERY_DCL`. 둘 다 동적 변수라 재시작이 없다.
- rpmbuilder mysql 패키지가 `server_audit` 플러그인을 넣고 my.cnf에 `loose-server_audit_*` 줄을 둔 서버여야 한다. 플러그인이 없는 서버는 `SET GLOBAL`이 1193으로 실패하고, `restart` 없이 실행하면 파일까지 원래대로 돌아간다. 이때는 패키지부터 확인한다.
- 켠 뒤 로그 수집 정책에서 `mysql_audit` 출처를 켜면 `query_events`(audit)에 들어간다. 상태는 `dbactl log status --audit`.

## 6. 시험

| 시험 | 결과 (2026-12-25) |
| --- | --- |
| 단위: 파일 이름(`loose-` 유지), 변수 이름, 값 인용, 값 비교, 읽기 전용 판정, 막는 옵션·잘못된 값 거부 | 통과 |
| 단위 `policy`: dev operator, `restart`는 `confirm`, prod admin+`confirm` | 통과 |
| 실습 db-stg-01(MySQL 26.10): `long_query_time=3` live 적용 | 통과(첫 시도에서 `3.000000`과 `3`을 다르게 본 것을 고침) |
| 실습 db-stg-01: `table_open_cache_instances=8`을 `restart` 없이 → 거부, my.cnf 원복 | 통과 |
| 실습 db-stg-01: 같은 값을 `--restart` → 재시작 후 8, 다시 16·`long_query_time=2`로 되돌림 | 통과 |

실습 서버의 mysql 26.10 rpm에는 `server_audit` 플러그인이 없어 프리셋 `mysql-audit`의 실제 적용은 플러그인이 든 패키지에서 다시 본다.

## 7. PostgreSQL (v1.1)

```json
{"engine": "postgresql", "set": {"log_min_duration_statement": "500", "work_mem": "8MB"}, "restart": false}
```

- 파일: `conf.d/zz-config-apply.conf` 하나에 모은다. include_dir 파일은 이름 순으로 읽으므로 `postgresql.conf`·`dba-agent.conf`(설치 때 씀)보다 나중에 읽혀 이긴다. 앞 Job이 쓴 설정은 남기고 이번 값만 바꾼다. `/etc/postgresql/conf.d/*.conf`라 파일백업 대상이다.
- 이름: `a-z 0-9 _ .`(확장 설정 `pg_stat_statements.max` 포함). 값은 줄바꿈만 받지 않고 따옴표로 감싸 쓴다.
- 막는 설정: 경로(`data_directory`, `hba_file`, `ident_file`, `config_file`, `include*`, `port`, `unix_socket_directories`), WAL 보관·복구(`archive_*`, `restore_command`, `wal_level`, `primary_*`, `recovery_target*`), 로그 수집이 읽는 로그(`logging_collector`, `log_directory`, `log_filename`, `log_line_prefix`, `log_destination`).
- 권한은 MySQL과 같다.

순서:

1. 사전 확인: agent가 관리하는 서버, 설정 이름이 `pg_settings`에 있음(점이 든 확장 설정은 예외).
2. 인스턴스 잠금. 파일의 값과 실행 중인 값(`current_setting`)을 결과의 `old`·`running`에 남긴다.
3. 파일을 쓴다.
4. **reload 전에** 서버가 새 파일을 읽은 결과(`pg_file_settings`)를 본다. 이때는 아무것도 반영되지 않았다.
   - 오류가 있는 값(어느 파일이든): 서버는 오류가 하나라도 있으면 reload 전체를 건너뛰므로 실패, 파일 원복.
   - 이 파일의 값을 뒤에서 다시 정하는 곳(`postgresql.auto.conf`, ALTER SYSTEM): 실패, 파일 원복. 그쪽을 먼저 `ALTER SYSTEM RESET`한다.
   - postmaster 설정(`shared_buffers`, `max_connections` 등)의 값이 바뀜: 재시작 필요. `restart`가 없으면 실패, 파일 원복.
5. `pg_reload_conf()`, 또는 재시작이 필요하고 허락되면 재시작. 뜨지 않으면 파일을 원래대로 쓰고 다시 띄운 뒤 실패.
6. 실행 중인 값과 `pending_restart`를 다시 읽어 비교한다. 단위가 없는 숫자는 그 설정의 단위로 본다(`log_min_duration_statement=500`은 `500ms`, `shared_buffers=1024`는 8kB 1024개). `8MB`=`8192kB`, `1s`=`1000ms`, `on`=`true`.

```bash
dbactl conf apply db-dev-01 --engine postgresql --set log_min_duration_statement=500 --set work_mem=8MB --wait
dbactl conf apply db-dev-01 --engine postgresql --set max_connections=300 --restart --confirm db-dev-01 --wait
```

시험(2026-12-25):

| 시험 | 결과 |
| --- | --- |
| 단위: 이름·막는 설정·줄바꿈 거부, 파일 쓰기(따옴표, 앞 Job 값 유지), `pg_file_settings` 분류(재시작·오류·ALTER SYSTEM에 가려짐·다른 파일의 남은 재시작), 값 비교(단위) | 통과 |
| 실습 db-dev-01(PostgreSQL 19): `log_min_duration_statement=500`, `work_mem=8MB` live | 통과(첫 시도에서 `500`과 `500ms`를 다르게 본 것을 고침: 설정 단위를 붙여 비교) |
| `max_connections=120`을 `restart` 없이 → 거부, 파일 원복 | 통과 |
| `work_mem=8XB` → 서버가 거부, reload 없이 파일 원복 | 통과 |
| 없는 설정, 막는 설정(`archive_command`) → 사전 확인에서 거부 | 통과 |
| `max_connections=120` `--restart` → 재시작 뒤 120 | 통과. 시험 뒤 파일을 지우고 재시작해 원래 값(200)으로 되돌림 |

## 8. MongoDB (v1.1)

```json
{"engine": "mongodb", "set": {"setParameter.cursorTimeoutMillis": "900000", "operationProfiling.slowOpThresholdMs": "250"}}
```

- 키: `mongod.conf`의 점 표기(`net.maxIncomingConnections`, `setParameter.<이름>`). 주석은 지키고 없는 절은 더하며, 바꾼 값 옆에 `# dba-agent config_apply <Job ID>`를 단다(설치·비밀번호 교체가 쓰는 `EditConf`). 값은 YAML이 읽는 대로(숫자·true/false·문자열) 쓴다. 줄바꿈과 `#`는 받지 않는다.
- 막는 키: `storage.dbPath`, `storage.engine`, `net.port`, `net.unixDomainSocket.*`, `replication.*`, `security.*`(keyFile·authorization), `processManagement.*`, `systemLog.path`·`destination`·`logAppend`·`logRotate`(로그 수집), `auditLog.*`, `sharding.*`.
- 실행 중 반영:
  - `setParameter.<이름>`: `setParameter` 명령. mongod가 시작 때만 바꿀 수 있다고 하면(`enableLocalhostAuthBypass` 등) 재시작 필요로 본다. 없는 파라미터는 실패.
  - `systemLog.verbosity`: `setParameter logLevel`.
  - `operationProfiling.slowOpThresholdMs`: `profile: -1, slowms`.
  - 그 밖의 키: 재시작 필요.
- 순서와 되돌림은 MySQL과 같다(3장): 파일을 쓰고 실행 중 반영, 오류면 바꾼 값을 되돌리고 파일 원복, 재시작 필요인데 `restart`가 없으면 되돌리고 실패, 재시작해 뜨지 않으면 과거 파일로 다시 띄움. 끝에 실행 중인 값(`getParameter`, `profile`, `getCmdLineOpts`)을 비교한다.

시험(2026-12-25, 실습 db-dev-01):

| 시험 | 결과 |
| --- | --- |
| 단위: 키·막는 키·값 거부, 반영 방법 분류, 값 형 변환·비교 | 통과 |
| `setParameter.cursorTimeoutMillis=900000`, `operationProfiling.slowOpThresholdMs=250` live | 통과(파일에 주석과 함께 절 추가) |
| `net.maxIncomingConnections=5000`을 `restart` 없이 → 거부, 파일 원복 | 통과 |
| `setParameter.enableLocalhostAuthBypass=false`(시작 때만) → 재시작 필요로 거부 | 통과 |
| `setParameter.noSuchParam` → mongod 오류로 실패, 파일 원복 | 통과 |
| `security.authorization` → 사전 확인에서 거부 | 통과 |
| `net.maxIncomingConnections=5000` `--restart` → 재시작 뒤 5000 | 통과. 시험 뒤 원래 `mongod.conf`로 되돌리고 재시작 |

## 9. MSSQL (v1.1)

```json
{"engine": "mssql", "set": {"cost threshold for parallelism": "30", "max server memory (MB)": "8192"}}
```

- 옵션: `sys.configurations`의 이름(대소문자 무관), 값은 정수. 범위(`minimum`~`maximum`)를 넘으면 거부.
- 바로 반영되는 옵션(`is_dynamic = 1`): `sp_configure` 뒤 `RECONFIGURE`.
- 재시작이 필요한 옵션(`is_dynamic = 0`)의 값을 바꾸려 하면 `restart`가 없을 때 사전 확인에서 거부한다. `restart`가 있으면 9.1처럼 서비스를 재시작한다.
- 고급 옵션은 `show advanced options`가 0이면 잠깐 1로 켜고 끝에 0으로 되돌린다.
- 막는 옵션: `show advanced options`(agent가 켜고 끔), 외부 코드를 여는 `xp_cmdshell`, `ole automation procedures`, `ad hoc distributed queries`, `clr enabled`, `clr strict security`, `external scripts enabled`, `cross db ownership chaining`, `remote admin connections`, `allow polybase export`, `contained database authentication`.
- 실패하면 먼저 바꾼 옵션을 원래 값으로 되돌린다. 끝에 `value_in_use`를 비교한다.
- 파일이 없어 결과의 `file`은 가상 파일 `mssql-config.txt`(windows-mssql.md 5.4)다. 파일백업이 다음 확인 때 바뀐 값을 이력에 남긴다.

```bash
dbactl conf apply db-win-01 --engine mssql --set "cost threshold for parallelism=30" --wait
```

시험(2026-12-25):

| 시험 | 결과 |
| --- | --- |
| 단위: 이름·값·막는 옵션, 범위·재시작 필요·없는 옵션 판정 | 통과 |
| 시험 컨테이너(SQL Server 2022, `TestLabConfigApply`): `cost threshold for parallelism` 5 → 37 → 5, `show advanced options` 원복 | 통과 |
| 같은 서버: `user connections`(재시작 필요) → 사전 확인에서 거부 | 통과 |

### 9.1 재시작이 필요한 옵션 (v1.3, DESIGN v0.5.82)

```bash
dbactl conf apply db-win-01 --engine mssql --set "user connections=500" --restart --confirm db-win-01 --wait
```

- 조건: agent가 Windows 서비스 관리자로 인스턴스의 서비스(`MSSQLSERVER` 또는 `MSSQL$<인스턴스>`)를 안다. agent.yaml `mssql.server`로 붙는 시험 서버·원격 서버는 서비스가 없어 사전 확인에서 거부한다.
- 순서:
  1. 모든 옵션을 `sp_configure`로 쓰고 `RECONFIGURE`. 재시작이 필요한 옵션은 결과의 `applied`가 `restart`다.
  2. SQL Server Agent(`SQLSERVERAGENT` 또는 `SQLAgent$<인스턴스>`)가 돌고 있으면 먼저 멈춘다. Agent는 SQL Server 서비스에 딸려 있어 그대로 두면 서비스가 멈추지 않는다.
  3. SQL Server 서비스를 재시작한다(멈춤 60초, 시작 60초 기다림).
  4. 멈췄던 Agent를 다시 시작한다. SQL Server 재시작이 실패해도 Agent 시작은 해 본다.
  5. 연결을 다시 맺는다. 데이터베이스 복구 동안은 붙지 않으므로 최대 3분 동안 2초마다 다시 해 본다.
  6. `value_in_use`를 비교한다. 결과에 `restarted: true`.
- 실패: 재시작 전 `sp_configure` 실패는 앞의 옵션을 되돌린다. 재시작이 실패하면 값은 이미 써져 있으므로 "다음 시작 때 반영"이라고 알리고 실패로 끝낸다(되돌리려면 원래 값으로 다시 config_apply).
- 권한: 다른 엔진의 재시작과 같다. 모든 env에서 확인 입력(서버 이름), prod는 admin(policy의 config_apply restart 규칙).
- Agent가 돌던 작업(SQL Server Agent job)은 재시작 동안 멈춘다. 유지관리 시간에 하는 것이 좋다.

시험(2026-12-26):

| 시험 | 결과 |
| --- | --- |
| 단위(`TestCheckConfigs`): `restart`가 있으면 재시작 필요 옵션을 돌려주고, 없으면 거부 | 통과 |
| 단위(`TestConfigRestart`): Agent가 돌면 멈춤 → SQL Server 재시작 → Agent 시작, Agent가 안 돌면 재시작만, 재시작 실패에도 Agent 시작 후 "next start" 오류, 서비스 관리자·서비스 이름 없으면 거부 | 통과 |
| Windows 실제 재시작(`TestWinConfigRestart`, 관리자 권한, 개발 PC의 SQL Server Express `MSSQL$SQLEXPRESS`): `user connections` 0 → 200을 `sp_configure`로 쓰고 재시작 전에는 사용 중 값이 0인 것을 확인 → `restart`(Agent는 꺼져 있어 SQL Server만) → 200 → 0으로 되돌려 다시 재시작 → 0, 서비스 실행 중. 18.7초 | 통과 |
| agent 계정(dba_agent)으로 `config_apply` Job 전체를 Windows 서버에서 실행 | 안 함(개발 PC SQLEXPRESS에는 agent 계정을 만들지 않음). 접속·되돌리기는 시험 컨테이너의 `TestLabConfigApply`, 재시작은 위 시험으로 나눠 확인 |

## 10. 웹 화면 (v1.1)

`/config/apply`(서버 상세의 안내문 `설정 적용`에서 `?host=`로 온다). 수동 DB백업 화면과 같은 꼴이다.

- 서버: agent가 관리하는 MySQL·PostgreSQL·MongoDB·MSSQL마다 한 줄.
- 프리셋: 고른 엔진의 것만(`mysql-audit`, `mysql-audit-off`). 고르면 아래 칸을 채운다.
- 바꿀 값: 한 줄에 `이름=값`, `#`로 시작하는 줄은 무시. 엔진마다 쓰는 법을 한 줄로 보여 준다.
- 재시작 허락: 켜면 모든 env에서 확인 입력(서버 이름)이 필요하다. prod는 admin과 확인 입력.
- 같은 dbactl 명령을 보여 주고, 확인 창에서 값 목록·재시작 여부·시작 시각을 보인 뒤 `POST /v1/jobs`. controller가 권한을 다시 본다.

### 10.1 여러 서버: 웹에서 롤아웃 (v1.2, DESIGN v0.5.81)

- 설정 적용 화면에서 서버를 고르면 같은 엔진의 다른 서버가 "다른 서버에도 (롤아웃)" 목록에 나온다. 하나라도 고르면 버튼이 "다음: 롤아웃 확인 (N대)"가 되고, 패키지 롤아웃과 같은 확인 화면(`/packages/<엔진>/review?a=config&h=…&s=이름=값&restart=1`)으로 간다.
- 확인 화면은 바꿀 값과 재시작 여부를 위에 보이고, 서버 순서(dev → stg → prod)·시작 시점(즉시 또는 각 서버의 유지관리 시간)·동시 대수·실패 시 처리·prod 확인을 패키지 롤아웃과 똑같이 받아 `POST /v1/rollouts`(동작 `config`, 11장)를 만든다. "다시 고르기"는 설정 적용 화면으로 돌아간다.
- 롤아웃에서는 시작 칸(not_before)을 쓰지 않는다(확인 화면의 시작 시점으로 고름).
- MSSQL은 목록을 내놓지 않는다(change 엔진 목록에 없음, Windows 서버의 change는 아직 없음).
- 시험: `TestConfigRolloutReview`(값·재시작·돌아가기 링크·요청 JSON, 설정 적용 화면의 목록 자리). 브라우저로 끝까지 누르는 시험은 실습 웹에 로그인해서 할 일로 남는다(e2e의 가짜 agent는 관리하는 MySQL을 보고하지 않음).

시험: 웹 테스트(`TestConfigApplyPage`: 화면·프리셋·규칙, 관리하지 않는 엔진은 목록에 없음, 서버 상세 링크), `TestConfigRules`(dev는 operator, 재시작은 확인, prod는 admin+확인). 실제 브라우저 확인은 실습 웹에 로그인해서 할 일로 남는다.

## 11. 여러 서버에 한 번에: change 동작 `config`와 롤아웃 (v1.1)

change 항목에 동작 `config`를 더했다(`ChangeItem.settings`에 바꿀 값, `restart`). 단계는 `config_apply` Job 하나이고, 대상 화면의 "TO"에는 `이름=값` 목록이 나온다. 그래서 롤아웃([package-view.md](package-view.md) 6)이 그대로 쓰인다: 동시 대수(기본 1), dev → stg → prod 순서, 한 대가 실패하면 시작 안 한 서버 취소, 서버마다 정비 시간(`--at maintenance`), prod 확인.

```bash
dbactl rollout plan  --program mysql --action config --set long_query_time=2 --env dev,stg,prod --at now
dbactl rollout apply --program mysql --action config --set long_query_time=2 --env dev,stg,prod --at maintenance --confirm prod
dbactl rollout apply --program postgresql --action config --set max_connections=300 --restart --hosts db-a,db-b --at maintenance
```

- `config`는 agent가 관리하고 돌고 있는 엔진에만 있다(Windows의 SQL Server는 `config`만). 엔진이 없거나 멈춘 서버는 계획에서 빠진다.
- `--set`은 `--action config`와 같이만 쓴다. 권한·확인은 단계마다 `config_apply` 규칙(2장)이다.
- 한 change에서 같은 엔진에 업그레이드와 설정 적용을 같이 고를 수 없다(프로그램마다 동작 하나).
- 웹의 서버 수정 화면과 패키지 화면의 동작 목록에는 `config`를 내놓지 않는다(값 입력란이 없음). 한 대도 여러 대도 설정 적용 화면에서 시작한다(10장, 여러 대는 10.1의 롤아웃 확인 화면으로).

시험: 단위 `TestPlanConfig`(단계·값·영향, 값 없음·설치 안 된 엔진 거부), `TestPrograms`. 실습: `rollout plan`(db-stg-01·db-prod-01 참여, MySQL 없는 db-dev-01 빠짐, prod 확인 요구), `rollout apply --hosts db-stg-01`로 `long_query_time` 2 → 3 성공 뒤 2로 되돌림.

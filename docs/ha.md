# 이중화 연동 설계

- 상태: v1.5 (2026-12-26, DESIGN v0.5.83: PostgreSQL standby 만들기 6.4·전환 7.7). 1단계(복제 상태 보기·알림) 구현. 2단계는 MySQL replica 만들기·MongoDB 멤버 추가·제거·PostgreSQL standby 구현. 3단계는 MySQL·MongoDB·PostgreSQL 전환, MySQL·MongoDB 순차 메이저 업그레이드 구현. v1.4(v0.5.82): MongoDB 순차 메이저 업그레이드. v1.3(v0.5.81): MongoDB 전환·멤버 제거, replica에서 DB백업, MySQL 순차 메이저 업그레이드. v1.2(v0.5.80): MySQL replica·MongoDB 멤버 추가·MySQL 전환
- 관련: DESIGN 8.1(큰 DB의 RTO, Q10)·11.2 5번, [major-upgrade.md](major-upgrade.md) 11.3(새 서버 전환·순차 업그레이드를 여기로 넘김), DESIGN 3.5.4(비밀은 서버마다)

## 1. 목표와 범위

- 큰 DB(1TB 넘음)는 DB백업으로 복구하면 몇 시간이 걸린다(8.1). replica를 승격하면 분 단위로 줄어든다. 이 문서는 dba-agent가 **이미 운영 중인 복제를 보고 알리는 것**부터 시작해, 복제를 **만들고**, 계획된 **전환**을 돕는 순서로 넓힌다.
- 대상: MySQL 비동기 복제(GTID, 채널 하나), MongoDB replica set(다중 멤버), PostgreSQL 스트리밍 복제(상태·알림, standby 만들기 6.4, 전환 7.7, [postgresql.md](postgresql.md) 14장). MSSQL Always On은 범위 밖이다.

## 2. 결정 사항

| 항목 | 결정 |
|---|---|
| 자동 failover | **하지 않는다.** 장애 시 승격은 운영자가 판단한다. 자동 승격은 split-brain 위험과 응용 접속 전환(DNS·프록시)이 dba-agent 밖에 있어서다 |
| 단계 | 1단계 보기·알림(구현) → 2단계 구성(replica 만들기, 멤버 추가) → 3단계 계획된 전환(switchover)과 복제본 순차 업그레이드 |
| 상태 수집 | agent가 인벤토리(5분, 바뀌었을 때만 전송)에 복제 상태를 넣는다. 별도 수집 주기를 두지 않는다 |
| 알림 | 컨트롤 서버가 인벤토리를 받을 때 직전 값과 비교해 바뀔 때만 보낸다(4장). Prometheus 경보는 두지 않는다 |
| 클러스터 묶음 | 1단계는 서버마다 자기 시점의 상태만 본다(MySQL은 source·replica 이름, MongoDB는 멤버 목록). 서버들을 하나의 클러스터로 묶어 보는 화면은 2단계 |
| 환경 | 한 복제 묶음은 한 env 안에 있어야 한다(2단계에서 검사). prod 원본의 replica를 stg에 두지 않는다 |

## 3. 복제 상태 (1단계, 구현)

인벤토리 `instances[].replication`(`api.Replication`). agent가 DB에 접속할 수 있을 때만 채우고, 못 읽으면 비운다(서버가 멈췄거나 agent가 관리하지 않는 서버).

| 항목 | MySQL | MongoDB |
|---|---|---|
| 읽는 곳 | `SELECT @@read_only, @@super_read_only`, `SHOW REPLICA STATUS`, `SHOW REPLICAS` | `replSetGetStatus` |
| `role` | replica 상태가 있으면 `replica`, 없고 `SHOW REPLICAS`에 줄이 있으면 `primary`, 둘 다 없으면 `standalone` | 멤버가 둘 이상일 때 자기 상태가 PRIMARY → `primary`, SECONDARY → `replica`, 그 밖 → `other`. 멤버 하나(기본 설치, DESIGN D7)는 `standalone` |
| `source`, `io`, `sql`, `error` | `Source_Host:Source_Port`, `Replica_IO_Running`, `Replica_SQL_Running`, `Last_SQL_Error`(없으면 `Last_IO_Error`, 300자) | — |
| `lag_seconds` | `Seconds_Behind_Source`(NULL이면 -1) | SECONDARY 중 PRIMARY보다 가장 뒤처진 초(optimeDate 차이) |
| `replicas` | `SHOW REPLICAS`의 `Host:Port`(replica가 `report_host`를 주지 않으면 `Server_Id`) | — |
| `set_name`, `members` | — | 이름, 멤버별 이름·상태·health·지연·자기 자신 여부. 멤버 하나면 `members`는 비움 |
| 권한 | `dba_agent`(ALL) | `dba_admin` |

- PostgreSQL은 `pg_is_in_recovery()`, `pg_stat_wal_receiver`, `pg_is_wal_replay_paused()`, `pg_stat_replication`을 쿼리 한 번으로 읽는다(`dba_agent`). standby가 `replica`(`io`: WAL receiver streaming, `sql`: 재생 중 또는 `No (replay paused)`), standby가 붙은 서버가 `primary`. 자세한 것은 [postgresql.md](postgresql.md) 14장.
- 채널이 여럿인 MySQL replica는 첫 채널만 본다. 다중 소스 복제는 범위 밖이다.
- `lag_seconds`가 바뀌면 인벤토리가 바뀐 것이므로 replica는 5분마다 인벤토리를 보낸다.

## 4. 알림 (1단계, 구현)

컨트롤 서버가 인벤토리를 받을 때 엔진마다 직전 인벤토리와 비교한다. 직전이나 이번 값이 비어 있으면(못 읽음) 건너뛴다. 서버가 멈춘 것은 기존 알림이 맡는다.

| 바뀜 | 등급 | 문구 예 |
|---|---|---|
| 이상이 생기거나 내용이 바뀜 | Warning(prod는 Critical) | `복제에 이상이 있습니다. / 서버: db-stg-01 (mysql) / 내용: replication from db-prod-01:3306 stopped: IO No, SQL No` |
| 이상이 없어짐 | Info | `복제가 회복됐습니다. / 서버: … / 이전 내용: …` |
| 지연이 300초(`api.ReplLagWarn`) 이상이 됨 | Warning(prod는 Critical) | `복제가 늦습니다. / 서버: … / 지연: 900s (경고 기준 300s)` |
| 지연이 300초 아래로 | Info | `복제 지연이 기준 아래로 돌아왔습니다. / 서버: … / 기준: 300s (이전 지연 900s)` |

(` / `는 Slack에서 줄이 바뀌는 곳)

이상의 판정(`Replication.Problem`):

- MySQL replica: `Replica_IO_Running`이나 `Replica_SQL_Running`이 `Yes`가 아님(`Connecting` 포함).
- MongoDB: health가 0이거나 상태가 PRIMARY·SECONDARY·ARBITER가 아닌 멤버가 있음. 멤버가 둘 이상인데 PRIMARY가 없음.
- 같은 이상이 계속되면 다시 보내지 않는다. 알림은 일반 알림처럼 알림 이력에 남고 Slack 규칙(글자만)을 따른다.

## 5. 화면 (1단계, 구현)

- **서버 목록**: 기능 칩에 `replica ← db-prod-01:3306`, `primary · replica 2`, `rs0 3멤버 (SECONDARY)`. 문제 칩 `mysql 복제 이상`(빨강, 마우스를 올리면 이유)·`mysql 복제 지연 900초`(노랑). 문제 필터에 `복제 이상`.
- **서버 상세**: 엔진마다 `복제` 카드(역할·read_only·이상·source와 IO/SQL·지연·replica·멤버). 복제가 없는 서버(standalone, 멤버 하나)에는 카드를 보이지 않는다.
- dbactl은 `dbactl agent get <host> --json`의 `inventory.instances[].replication`으로 본다.

## 6. 구성 작업 (2단계)

### 6.1 MySQL replica 만들기 (구현, v0.5.80)

`POST /v1/replicas` `{engine: mysql, source, replica, backup_id?, confirm?}`(`?dry_run=1`은 점검만), `dbactl replica setup --source <host> --replica <host> [--backup <id>] [--confirm <replica>] [--plan] [--wait]`.

컨트롤 서버가 점검한 뒤 Job 3개를 만든다. 뒤 Job은 앞 Job이 끝나야 시작한다(`Job.after`, 6.3).

| 순서 | Job | 서버 | 하는 일 |
|---|---|---|---|
| 1 | `repl_account` | 원본 | `CREATE USER IF NOT EXISTS 'dba_repl'@'%' ... REQUIRE SSL`, `ALTER USER`(비밀번호 맞춤), `GRANT REPLICATION SLAVE, REPLICATION CLIENT`. binlog에 남겨 replica에도 계정이 생긴다(승격 뒤에도 쓸 수 있음) |
| 2 | `restore` (new-host) | replica | 원본의 DB백업을 기존 DB복구 기능으로 넣는다. 애플리케이션 스키마가 있는 서버는 agent가 거절한다(새로 설치한 서버만) |
| 3 | `replica_start` | replica | my.cnf에 `server_id`(호스트 이름에서 만든 값, 0·1이 아님), `read_only`, `super_read_only`, `report_host`. 물리 DB복구가 원본의 `server_uuid`(auto.cnf)를 가져왔으면 auto.cnf를 지우고 다시 시작해 새로 만든다. `RESET REPLICA ALL` → `CHANGE REPLICATION SOURCE TO SOURCE_HOST=<원본 이름>, SOURCE_USER='dba_repl', SOURCE_AUTO_POSITION=1, SOURCE_SSL=1, GET_SOURCE_PUBLIC_KEY=1` → `START REPLICA` → IO·SQL이 `Yes`가 될 때까지 기다림(2분). 실패하면 설정은 둔 채 원인을 알린다 |

점검(`dry_run`, dbactl `--plan`):

| 점검 | 내용 |
|---|---|
| 서버 | 두 서버 모두 agent가 관리하고 실행 중. 원본은 binlog 켜짐(이미 replica이면 이어진 복제 경고). replica는 standalone. 같은 env, 같은 MySQL 메이저 |
| job key | 두 agent가 인벤토리에 job key를 보냄 |
| DB백업 | 지정한 것 또는 원본의 가장 새 물리 DB백업·일관성 있는 덤프. 원본 서버의 것이어야 함. 나머지는 DB복구 계획과 같다(사본, 체인, 대상 버전, 도구). 같은 env라 마스킹 규칙이 걸리면 오류 |
| binlog | 원본에 DB백업 시점 이후 binlog가 남아 있어야 한다는 경고(지워졌으면 `replica_start`가 실패) |
| 권한 | 세 Job 중 가장 높은 것: stg·dev operator, prod admin + replica 호스트 이름 확인 |

- **복제 계정 비밀번호**: vault에 원본 서버의 `mysql.dba_repl`로 둔다. 처음 요청할 때 만들고(32자 영문·숫자), 다음 replica부터 다시 쓴다. Job params에는 그 Job agent의 job key(age, windows-mssql.md 5.1)로 암호화한 값만 넣는다. 그 agent만 풀 수 있고, 응답과 감사 기록에는 넣지 않는다.
- **계정 호스트는 `%`**: replica 주소가 바뀌거나 늘어도 원본에 계정 하나로 쓴다. 대신 `REQUIRE SSL`이고, 3306 접근은 보안그룹으로 막는다(dba-agent 밖).
- 두 Job은 `POST /v1/jobs`로 따로 만들 수 없다(`/v1/replicas`만).
- 복제가 시작된 뒤 상태·알림은 1단계(3·4장) 그대로다.

### 6.2 MongoDB 멤버 추가 (구현, v0.5.80)

같은 요청에 `engine: mongodb`: `POST /v1/replicas {engine: mongodb, source: <PRIMARY>, replica: <새 멤버>}`, `dbactl replica setup --engine mongodb --source <primary> --replica <host>`.

agent가 설치한 MongoDB는 서버마다 멤버 하나짜리 replica set `rs0`이고 keyFile과 agent 계정 비밀번호도 서버마다 따로다(DESIGN D7, 3.5.4). 그래서 새 멤버는 원본의 keyFile·비밀번호를 받고 데이터를 비운 뒤 initial sync로 원본의 데이터(계정 포함)를 받는다.

| 순서 | Job | 서버 | 하는 일 |
|---|---|---|---|
| 1 | `rs_join` | 새 멤버 | 원본 vault의 `mongodb.keyfile`·`mongodb.dba_admin`·`mongodb.dba_backup`·`mongodb.dba_exporter`를 받아(이 agent의 job key로 봉인) 먼저 자기 이름으로 escrow → mongod 멈춤 → 데이터 디렉터리를 `<dbPath>.before-join-<시각>`으로 옮기고 빈 디렉터리 → keyFile·비밀 파일·exporter 접속 정보를 씀 → mongod 시작(멤버로 더해지기를 기다림). 애플리케이션 DB가 있거나 이미 멤버가 여럿이면 거절(precheck) |
| 2 | `rs_member_add` | PRIMARY | `replSetReconfig`로 `priority: 0, votes: 0`, 태그 `dba_agent: joining`으로 더함 → `SECONDARY`가 될 때까지 기다림(initial sync, 최대 24시간, 진행 상태를 Job 진행에 남김) → 투표 멤버가 홀수로 남는 만큼 태그 붙은 멤버에 `votes: 1, priority: 1`을 하나씩 줌(MongoDB는 한 번에 투표 멤버 하나만 바꿀 수 있음) |

- **투표는 홀수로**: 멤버 1개에 하나를 더하면 투표 멤버가 2개가 되고, 둘 중 하나만 멈춰도 PRIMARY가 물러나 쓰기가 멈춘다. 그래서 두 번째 멤버는 투표 없이(priority 0) 두고, 세 번째 멤버를 더할 때 둘 다 올린다. 점검 `votes`가 미리 알려 준다. 최대 7개.
- 점검: 같은 env, 두 서버 모두 agent가 관리·실행 중, 원본은 PRIMARY(또는 멤버 하나), 새 멤버는 멤버 하나, 같은 메이저, job key, 원본 vault에 위 비밀 넷. 권한은 6.1과 같다.
- 새 멤버의 과거 데이터 디렉터리는 지우지 않는다. 필요 없으면 수동으로 지운다.
- 멤버 제거(`rs_member_remove`)는 아직 없다.

### 6.3 Job 순서 (`after`)

- `api.Job.after`(jobs `after_job`, migration 0032): 이 Job ID가 끝나야 가져간다. 그 Job이 실패·취소·만료되었거나 없으면 이 Job은 `canceled`(사유에 앞 Job ID와 상태)가 된다.
- 권한: operator, prod는 admin + 확인. 같은 env의 서버끼리만. 복제 연결은 TLS(`SOURCE_SSL=1`)와 보안그룹이 전제다.

### 6.4 PostgreSQL standby 만들기 (구현, v0.5.83)

같은 요청에 `engine: postgresql`: `POST /v1/replicas {engine: postgresql, source, replica, restart?}`, `dbactl replica setup --engine postgresql --source <원본> --replica <host> [--restart]`. DB백업을 쓰지 않고 `pg_basebackup`으로 원본을 바로 복사한다.

| 순서 | Job | 서버 | 하는 일 |
|---|---|---|---|
| 1 | `repl_account` | 원본 | `wal_level=replica`·`max_wal_senders` 2 이상 확인. role `dba_repl`(`REPLICATION LOGIN NOSUPERUSER`, 비밀번호는 SCRAM verifier로)을 만들거나 맞춤. `pg_hba.conf` 맨 위 표시 줄 사이에 replica 이름을 풀어 얻은 IP/32의 `replication dba_repl scram-sha-256`. 물리 slot `dba_<replica 이름>`. `conf.d/dba-agent-replication.conf`에 `max_slot_wal_keep_size = 20GB`(없을 때만). reload |
| 2 | `replica_start` | replica | 원본의 `dba_agent`·`dba_exporter` 비밀번호를 받아(이 agent의 job key로 봉인) 확인 → PostgreSQL 멈춤 → 데이터 디렉터리를 `<datadir>.before-replica-<시각>`으로 옮김 → `pg_basebackup -X stream -S <slot> -c fast` → `primary_conninfo`(passfile `/etc/postgresql/dba-agent-repl.pgpass`, `application_name`=자기 이름)·`primary_slot_name`, `standby.signal` → 시작 → WAL receiver가 `streaming`이 될 때까지(2분) → 받은 비밀번호를 자기 이름으로 escrow, 비밀 파일과 postgres_exporter 접속 정보를 바꿈. 애플리케이션 DB가 있으면 거절(precheck) |

- **listen_addresses**: 패키지 기본값은 `localhost`라 replica가 붙을 수 없다. 1번이 이를 보면 `--restart` 없이는 아무것도 바꾸지 않고 실패한다. `--restart`이면 `conf.d/dba-agent-replication.conf`에 `listen_addresses = '*'`를 쓰고 원본을 한 번 재시작한다(5432 접근은 보안그룹으로 막는다). 점검이 경고로 알린다.
- **비밀번호**: vault `postgresql.dba_repl`(원본 것, 없으면 만듦)을 두 서버에 같이 둔다(전환을 위해). replica의 pg_hba에도 원본 주소를 넣어 둔다(전환 뒤 과거 원본이 붙음).
- **standby는 원본의 role을 그대로 쓴다**: 물리 복제라 `dba_agent`·`dba_exporter`의 비밀번호도 원본과 같다. 그래서 2번이 원본 비밀번호를 받아 쓴다. 비밀번호 교체는 원본에서만 하고(standby에 요청하면 거절), 원본의 교체가 끝나면 컨트롤 서버가 standby vault에 새 값을 넣고 `secret_restore`를 만든다([credential-rotate.md](credential-rotate.md) 4.4.1).
- **실패하면**: 2번이 `pg_basebackup`이나 시작에서 실패하면 복사본을 치우고 과거 데이터 디렉터리를 되돌려 시작한다(메시지에 경로). slot은 원본에 남는다(다시 요청하면 그대로 씀). slot이 남은 채 replica를 버리면 원본 WAL이 최대 20GB까지 쌓이니 `SELECT pg_drop_replication_slot('dba_…')`로 지운다.
- 점검: 같은 env, 두 서버 모두 agent가 관리·실행 중, 원본은 standby가 아님(이어진 복제 미지원), replica는 standalone, 같은 PostgreSQL 메이저, job key, 원본 vault에 `postgresql.dba_agent`·`postgresql.dba_exporter`. 권한은 6.1과 같다.

## 7. 계획된 전환과 순차 업그레이드 (3단계)

### 7.1 MySQL 전환 (switchover, 구현 v0.5.80)

`POST /v1/switchovers` `{engine: mysql, primary, replica, confirm?}`(`?dry_run=1`), `dbactl replica switchover --primary <host> --replica <host> [--confirm <primary>] [--plan] [--wait]`. replica가 새 원본이 되고 과거 원본은 그 replica가 된다. 응용 접속 전환(DNS·프록시)은 운영자 몫이고, 그 사이 쓰기가 멈춘다.

| 순서 | Job | 서버 | 하는 일 |
|---|---|---|---|
| 1 | `switchover_demote` | 과거 원본 | `super_read_only=ON` → 자기 `gtid_executed`를 읽고, replica에 `dba_repl`로 접속(TLS)해 `GTID_SUBSET`이 참이 될 때까지 기다림(기본 60초). 따라잡지 못하면 **스스로 쓰기를 다시 열고** 실패. 따라잡으면 my.cnf에도 `read_only`·`super_read_only` |
| 2 | `switchover_promote` | replica | 과거 원본에 `dba_repl`로 접속해 `super_read_only=1`과 GTID를 확인 → `WAIT_FOR_EXECUTED_GTID_SET` → `STOP REPLICA` → (여기부터 되돌리지 않음) `RESET REPLICA ALL` → `read_only=OFF`, `super_read_only=OFF`(my.cnf에도) |
| 3 | `replica_start` | 과거 원본 | 6.1의 Job 그대로: 새 원본을 가리켜 복제 시작 |

- **되돌리기**: 2번이 승격 전에 실패하면 컨트롤 서버가 과거 원본에 `switchover_revert`를 자동으로 만든다(Critical 알림). 이 Job은 replica에 `dba_repl`로 접속해 replica가 아직 `read_only=1`일 때만 과거 원본의 쓰기를 연다(두 서버가 모두 쓰기를 받는 split-brain 방지). replica에 닿지 않으면 열지 않는다. 2번이 승격 뒤에 실패했으면 되돌리지 않고 Critical 알림만 보낸다.
- **복제 비밀번호**: 두 서버 중 vault에 `mysql.dba_repl`이 있는 쪽의 값을 쓰고, 없는 쪽에도 같은 값을 넣는다(다음 전환을 위해).
- 점검: 같은 env, 과거 원본은 `primary`이고 replica가 이 서버 하나뿐(다른 replica가 남지 않게), replica는 과거 원본을 source로 IO·SQL Yes·지연 60초 이하, job key, vault 비밀번호. 권한은 6.1과 같고, prod 확인 이름은 과거 원본.

### 7.2 MongoDB 전환 (구현 v0.5.81)

`dbactl replica switchover --engine mongodb --primary <PRIMARY 서버> --replica <SECONDARY 서버>` (`POST /v1/switchovers`, `engine: mongodb`). PRIMARY 서버에서 Job `rs_stepdown` 하나.

- 사전 확인(컨트롤 서버): 두 서버가 같은 환경·같은 복제 세트, 지정한 PRIMARY가 inventory에서 PRIMARY, 대상이 SECONDARY이고 지연 60초 이하.
- `rs_stepdown`:
  1. 대상이 SECONDARY이고 투표권(votes 1)과 priority가 있는지 본다. 투표권 없는 멤버(6.2의 joining)는 PRIMARY가 될 수 없어 거절.
  2. 대상의 priority를 나머지 멤버 가운데 가장 큰 값 + 1로 올린다(`replSetReconfig`). 그냥 `replSetStepDown`은 아무 SECONDARY나 뽑힐 수 있어, 원하는 서버로 가게 하고 전환 뒤에도 그 서버가 PRIMARY로 남게 한다.
  3. `replSetStepDown` (stepDownSecs 60, secondaryCatchUpPeriodSecs 30): 대상이 따라잡을 때까지 쓰기를 받고, 따라잡으면 물러난다. priority를 올린 순간 대상이 먼저 선거를 열어 이미 물러났으면 그대로 넘어간다.
  4. 2분 안에 대상이 PRIMARY가 되는지 본다. 다른 멤버가 되면 실패로 남기고(데이터는 안전, 드라이버가 따라감) 알림.
- 응용: 복제 세트 연결 문자열을 쓰는 드라이버는 새 PRIMARY를 스스로 찾는다. MySQL과 달리 되돌리기 Job이 없다(쓰기를 멈추는 단계가 MongoDB 안에서 끝남).
- priority는 전환할 때마다 1씩 오른다(실습: 두 번 전환 뒤 3과 2). 1000에 닿으면 agent가 거절하니 그 전에 `rs.reconfig`로 낮춘다.

### 7.3 MongoDB 멤버 제거 (구현 v0.5.81)

`dbactl replica remove --primary <PRIMARY 서버> --member <host:port>` (`POST /v1/replicas/remove`). PRIMARY 서버에서 Job `rs_member_remove` 하나.

- 거절: PRIMARY 자신(먼저 전환), 복제 세트에 없는 멤버, 빼면 투표 멤버가 과반을 잃는 경우(살아 있는 투표 멤버가 빼고 난 뒤의 과반보다 적음).
- 투표 멤버를 빼서 투표 수가 짝수가 되면, 동기화를 마친 joining 멤버(6.2)가 있으면 투표권을 주고, 없으면 결과 note에 남긴다(투표 멤버가 짝수면 하나가 멈춰도 과반이 남아야 PRIMARY를 뽑음).
- 빠진 서버의 mongod는 그대로 돌며 `REMOVED` 상태가 된다. 그 서버를 쓰지 않으면 agent 등록 해제는 운영자가 한다.
- 빠진 서버를 다시 넣을 때는 `dbactl replica setup --engine mongodb`(6.2) 그대로. `REMOVED` 서버는 읽기를 거절해(`replSetGetStatus` 코드 93) 애플리케이션 DB 확인을 할 수 없지만, 같은 이름의 복제 세트에서 빠진 서버의 데이터는 그 세트의 사본이고 `rs_join`은 데이터 디렉터리를 지우지 않고 옆으로 옮기므로 받아들인다.

### 7.4 MySQL replica에서 DB백업 (구현 v0.5.81)

DESIGN 7.4의 "이중화 이후(근본 해결)". 따로 켜는 설정은 없다: replica 서버에 DB백업 정책을 두거나 `dbactl backup run --host <replica>`로 돌리면 된다.

- 논리 DB백업이 복제가 도는(IO·SQL Yes) replica에서 돌면 agent가 `STOP REPLICA SQL_THREAD` → 그 서버의 `gtid_executed`·binlog 위치를 읽고 → `consistent: false`로 덤프(전역 잠금·긴 스냅샷 트랜잭션 없음) → `START REPLICA SQL_THREAD`. 덤프가 실패해도 SQL 스레드는 다시 켠다.
- 덤프 전후 `gtid_executed`가 같으면 manifest `consistent: true`. 위치는 replica 자신의 것이고 `replica_of`에 원본(host:port)을 남긴다. 이 DB백업으로 PITR을 하려면 replica에도 binlog 수집을 켠다(`log_replica_updates`가 기본 ON이라 replica binlog에 원본의 트랜잭션이 들어 있음).
- 알림: inventory의 복제 상태에 `paused: backup <id>`를 붙이고, 컨트롤 서버는 그동안 SQL 멈춤과 지연을 알리지 않는다. SQL 스레드를 다시 켠 뒤 지연이 `ReplLagWarn` 아래로 내려오면 표시를 지운다. IO가 멈추거나, 다시 켠 뒤 SQL이 다른 이유로 멈추면 평소처럼 알린다. agent가 덤프 중에 죽으면 SQL 스레드는 멈춘 채로 남고 표시도 사라져 알림이 간다.
- `--inconsistent`, 물리 DB백업(XtraBackup은 잠금 없이 복사), MongoDB는 그대로.
- replica의 SQL 스레드가 멈춘 동안 전환(7.1) 계획은 "복제가 돌지 않습니다"로 거절한다.

### 7.5 MySQL 순차 메이저 업그레이드 (구현 v0.5.81)

`dbactl replica upgrade --primary <원본> --replica <replica> --repo <저장소> [--version] [--confirm <원본>]` (`POST /v1/rolling-upgrades`). [major-upgrade.md](major-upgrade.md) 11.3에서 넘겨받은 것.

Job 5개를 앞 Job이 끝나면 차례로(6.3 `after`):

| 순서 | Job | 서버 | 하는 일 |
|---|---|---|---|
| 1 | `major_upgrade` | replica | 새 메이저로(복제는 원본이 과거 메이저여도 계속: 한 메이저 위 replica는 지원) |
| 2 | `switchover_demote` | 원본 | 쓰기를 멈추고 replica가 따라잡기를 기다림(7.1) |
| 3 | `switchover_promote` | replica | 새 메이저의 새 원본 |
| 4 | `major_upgrade` | 과거 원본 | 읽기 전용, 복제하지 않는 채로 새 메이저로 |
| 5 | `replica_start` | 과거 원본 | 새 원본의 replica |

- 과거 원본은 새 메이저가 된 뒤에야 복제를 시작한다. 7.1의 전환을 그대로 쓰면 과거 메이저 replica가 새 메이저 원본을 따라가는 구간이 생기는데, MySQL은 그것을 지원하지 않는다.
- 사전 확인: 7.1 전환의 확인 전부, 두 서버가 같은 메이저, `--repo`가 `MajorPaths`의 다음 단계, 두 서버의 `major_upgrade` 권한(실습·운영 모두 확인 필요). 업그레이드 검사는 각 `major_upgrade` Job의 PRECHECK가 다시 한다(막히면 그 Job부터 멈추고 뒤는 취소).
- 실패: 1이 실패하면 아무것도 바뀌지 않은 채 뒤가 취소된다(replica는 1의 결과대로 되돌리거나 새 메이저). 3 승격 전 실패는 7.1처럼 `switchover_revert`. 4가 실패하면 새 원본은 쓰기를 받고, 과거 원본은 읽기 전용으로 멈춰 있다(Job 실패 알림, major-upgrade.md 3의 되돌리기·DB백업 DB복구).
- 변경 시간대(window)를 보지 않고 바로 시작한다. 응용 접속은 3이 끝나면 새 원본으로 옮긴다.
- MongoDB는 7.6.

### 7.6 MongoDB replica set 순차 메이저 업그레이드 (구현 v0.5.82)

`dbactl replica upgrade --engine mongodb --primary <PRIMARY> --replica <먼저 PRIMARY가 될 SECONDARY> --repo mongodb90 [--confirm <PRIMARY>]` (`POST /v1/rolling-upgrades`, `engine: mongodb`).

Job을 앞 Job이 끝나면 차례로(6.3 `after`):

| 순서 | Job | 서버 | 하는 일 |
|---|---|---|---|
| 1 | `major_upgrade` | `--replica` | SECONDARY인 채로 새 메이저로 |
| 2… | `major_upgrade` | 다른 SECONDARY마다(복제 세트 멤버 순서) | 같음 |
| 다음 | `rs_stepdown` | PRIMARY | `--replica`에게 PRIMARY를 넘김(7.2) |
| 끝 | `major_upgrade` | 과거 PRIMARY(이제 SECONDARY) | 새 메이저로 |

- agent: MongoDB `major_upgrade`가 SECONDARY에서도 돈다. 업그레이드 검사 `replset`은 PRIMARY 또는 SECONDARY면 통과(복구 중·시작 중은 BLOCK). 멈추기 전 역할을 읽어, 새 mongod가 같은 역할(PRIMARY면 다시 PRIMARY, SECONDARY면 SECONDARY)이 될 때까지 기다린다. 전에는 언제나 PRIMARY를 기다려 SECONDARY에서는 2분 뒤 실패했다.
- 같은 이유로 MongoDB `update`(같은 메이저 안)도 SECONDARY에서 돈다. postcheck는 `replSetGetStatus`의 첫 멤버가 아니라 이 멤버 자신의 역할을 본다.
- featureCompatibilityVersion은 그대로 둔다. 섞인 메이저(새 바이너리, 과거 FCV)는 MongoDB가 지원하는 순차 업그레이드 구간이고, 실패한 멤버는 혼자 과거 빌드로 돌아간다(major-upgrade.md 5.2). 다 끝나고 잘 돌면 `mongodb_fcv`로 올린다.
- 사전 확인: PRIMARY가 agent 관리이고 PRIMARY 역할, `--replica`가 같은 복제 세트 멤버, **모든 멤버가 agent 관리**(관리하지 않는 멤버가 있으면 거절: 그 멤버만 과거 메이저로 남음), 모든 SECONDARY가 건강하고 같은 env·같은 메이저, `--repo`가 `MajorPaths`의 다음 단계, 멤버마다 `major_upgrade` 권한과 PRIMARY의 `rs_stepdown` 권한.
- `--replica`에 투표권이 없으면 `rs_stepdown`에서 agent가 거절한다(인벤토리에 투표권이 없어 계획에서는 경고만). 그때는 앞서 올린 SECONDARY만 새 메이저로 남고 PRIMARY는 그대로다.
- 끝나면 `--replica`가 PRIMARY로 남는다(priority가 가장 높음). 되돌리려면 7.2 전환.
- 변경 시간대(window)를 보지 않고 바로 시작한다. 전환 동안 몇 초 쓰기가 실패할 수 있다.

### 7.7 PostgreSQL 전환 (구현 v0.5.83)

`dbactl replica switchover --engine postgresql --primary <원본> --replica <standby>` (`POST /v1/switchovers`, `engine: postgresql`). MySQL(7.1)처럼 Job 3개.

| 순서 | Job | 서버 | 하는 일 |
|---|---|---|---|
| 1 | `switchover_demote` | 과거 원본 | `pg_stat_replication`에서 standby의 지연이 16MB 아래가 될 때까지 기다림(60초, 넘으면 아무것도 바꾸지 않고 실패) → `CHECKPOINT` → 서비스를 멈춤 → `pg_controldata`가 `shut down`이고 마지막 checkpoint LSN을 읽음 → standby에 `dba_repl`로 replication 접속해 `IDENTIFY_SYSTEM`의 xlogpos가 그 LSN을 넘을 때까지 기다림(60초). 넘지 못하면 **다시 시작하고** 실패 |
| 2 | `switchover_promote` | standby | WAL receiver가 끊기고(과거 원본이 멈춤) 재생이 받은 데까지 갈 때까지 기다림 → (여기부터 되돌리지 않음) `pg_promote(true, 60)` → `primary_conninfo`·`primary_slot_name` 지움 → 과거 원본 주소의 pg_hba 줄과 slot `dba_<과거 원본>` → reload |
| 3 | `replica_start` (rejoin) | 과거 원본 | 데이터를 복사하지 않고 standby 설정(`primary_conninfo`·slot·`standby.signal`)만 써서 시작 → streaming까지 기다림 → 원본 시절의 slot 지움. 깨끗이 멈춘 원본은 새 원본의 timeline 분기점보다 앞서 있지 않아 `pg_rewind` 없이 붙는다 |

- **되돌리기**: 2번이 승격 전에 실패하면 컨트롤 서버가 과거 원본에 `switchover_revert`를 만든다(7.1과 같음, Critical 알림). PostgreSQL에서는 과거 원본에 `standby.signal`이 없을 때만 다시 시작한다. 2번이 승격한 뒤 3번이 실패하면 과거 원본은 **멈춘 채로 둔다**(새 원본 옆에서 쓰기를 받지 않게). 그때는 `replica setup --engine postgresql`로 다시 복사한다.
- 점검: 같은 env, 과거 원본은 `primary`이고 standby가 이 서버 하나(`application_name`이 standby 이름), standby는 과거 원본을 source로 streaming·재생 중·지연 60초 이하, job key, vault `postgresql.dba_repl`. 권한은 7.1과 같다.
- 응용 접속은 운영자가 바꾼다. 쓰기는 demote의 멈춤부터 promote까지 멈춘다(실습 약 10초).

### 7.8 MySQL 수동 승격 뒤 정리 (failover backfill, 구현 v0.5.92)

자동 failover는 하지 않는다(2장). 원본이 죽어 운영자가 replica를 **수동으로** 승격하면, 과거 원본에는 replica가 받지 못한 트랜잭션이 남을 수 있다. 과거 원본을 다시 띄웠을 때 이 트랜잭션을 찾아 새 원본에 옮긴다. 도구는 pt-binlog-backfill이다(테이블 시점 DB복구와 같은 도구, [mysql-ops.md](mysql-ops.md) 4).

`dbactl replica backfill --old <과거 원본> --new <새 원본> [--include ...] [--exclude ...] [--execute [--confirm <새 원본>]]` (`POST /v1/failover-backfills`, `?dry_run=1`). Job은 새 원본의 `failover_backfill` 하나다.

1. 과거 원본에 `dba_repl`로 접속한다(TLS, 7.1과 같은 비밀번호를 vault에서 봉인해 넘김). 과거 원본은 `super_read_only=ON`이어야 하고, 새 원본은 replica가 아니며 쓰기를 받는 상태여야 한다.
2. `GTID_SUBTRACT(과거 원본 gtid_executed, 새 원본 gtid_executed)`가 과거 원본에만 있는 트랜잭션이다. 비어 있으면 할 일이 없다.
3. `mysqlbinlog --read-from-remote-source=BINLOG-DUMP-GTIDS --exclude-gtids=<새 원본> --raw --to-last-log`로 과거 원본의 binlog를 받는다. 로그인 정보는 임시 옵션 파일에 두고 argv에 넣지 않는다.
4. `pt-binlog-backfill conflicts --include-gtids <차이>`: 바뀔 행이 새 원본에서 기대한 상태인지 본다(CHANGED 승격 뒤에 바뀜, MISSING 없음, EXISTS 키가 다른 행으로 있음, SAME 이미 있음). 결과 표는 Job 결과의 `report`에 남는다.
5. `--execute`일 때만, 그리고 **충돌이 하나도 없을 때만** `to-sql` → `apply --stop-on-error` → `verify`를 실행한다. 평범한 INSERT·UPDATE·DELETE로 적용하므로 새 원본에서 새 GTID를 받고, 새 원본의 replica로도 간다. 충돌이 있으면 아무것도 적용하지 않고 실패하며, 메시지에 합계가 나온다.

- 먼저 `--execute` 없이 실행해 차이와 충돌 보고서를 본다. 충돌한 행은 운영자가 판단해 직접 고친 뒤 다시 실행하거나 `--include`·`--exclude`로 범위를 줄인다.
- DDL과 statement 형식 변경은 다시 적용하지 않는다.
- 끝난 뒤에도 과거 원본에는 새 원본에 없는 GTID(원래 트랜잭션)가 남는다. 과거 원본은 `dbactl replica setup`(DB복구)으로 새 원본의 replica로 다시 만든다.
- 권한: 찾고 비교만 하면 operator, `--execute`는 operator(prod에서는 admin과 새 원본 이름 확인). 새 원본에 `pt-binlog-backfill`(서버 편집 → 도구 설치), job key, 두 서버 중 하나의 vault에 `mysql.dba_repl`이 있어야 한다.
- 실습(2026-12-29, MySQL 9.7): replica를 멈추고 과거 원본에 INSERT·UPDATE·DELETE 3건 → `super_read_only` → replica 수동 승격 → 새 쓰기 1건. 비교 결과는 충돌 0, 행 변경 3건이었고, `--execute` 결과 3건이 적용되고 verify가 통과했으며 새 쓰기는 그대로 남았다. 같은 명령을 다시 실행하면 CHANGED·MISSING·SAME이 나와 적용하지 않았다.

## 8. 시험

| 수준 | 내용 | 결과 |
|---|---|---|
| 단위 | `api` `TestReplicationProblem`: 판정·요약·지연 경계 | 통과 |
| 단위 | `mongodb` `TestReplicationOf`: 3멤버 지연·역할, 1멤버 standalone | 통과 |
| e2e | `TestReplicationWatch`: 멈춤 알림 1번(같은 이상 반복 시 다시 안 보냄)·복구·지연 알림, 서버 목록 칩, 서버 상세 카드 | 통과 |
| 실습 | 새 agent·컨트롤러 배포 뒤 db-prod-01(mysql·mongodb), db-stg-01(mysql), db-dev-01(mongodb)이 standalone으로 보고. db-stg-01에서 `CHANGE REPLICATION SOURCE TO SOURCE_HOST='db-prod-01'`(START 하지 않음) → 인벤토리 `role: replica, io: No, sql: No`, 알림 이력에 `replication from db-prod-01:3306 stopped: IO No, SQL No`(stg Warning). `RESET REPLICA ALL`로 되돌림 | 통과 |

- PostgreSQL(v0.5.78): 단위 `TestParseReplication`(standalone·primary·standby·재생 멈춤) 통과, 실습 db-dev-01이 `standalone`으로 보고.
- MySQL replica 만들기(v0.5.80):

| 수준 | 내용 | 결과 |
|---|---|---|
| 단위 | `mysql` `TestReplicaServerID`, `TestReplicaParams`(다른 agent 키로 못 풂, 따옴표·짧은 비밀번호, 호스트 이름, 포트) | 통과 |
| 단위 | `server` `TestCreateReplica`: 같은 서버·다른 env·다른 메이저·이미 replica·MongoDB·DB백업 없음·다른 서버의 DB백업 거절, dry run은 Job 없음, Job 3개 순서와 `after`, 봉인한 비밀번호를 각 agent 키로만 풂, vault 값과 같음, 두 번째에 다시 씀, 앞 Job이 끝나기 전 replica가 가져가지 않음, prod admin·확인 | 통과 |
| 단위 | `store` `TestContractJobAfter`(mem): 기다림·성공 뒤 가져감·실패 시 취소 | 통과 |
| 실습 | 실습 컨테이너 `dbaagent-lab-db4`(db-stg-02, stg)를 더해 MySQL 26.10 설치. 점검이 mysql-shell 없음을 잡음 → 도구 설치 → `dbactl replica setup --source db-stg-01 --replica db-stg-02 --wait`: 세 Job 성공(논리 DB백업 12-17). IO·SQL Yes, 지연 311359초에서 0으로 따라잡음, 원본에 넣은 행이 replica에 들어옴, replica 쓰기는 `super-read-only`로 거절, 인벤토리 db-stg-02 `replica`(source db-stg-01:3306)·db-stg-01 `primary`, 다시 요청하면 "이미 복제에 들어 있습니다", vault `mysql.dba_repl` v1, `dba_repl@%` ssl_type ANY. 실습 metadb(MySQL 저장소)의 jobs `after_job`: 앞 Job이 끝난 1초 안에 다음 Job 시작 | 통과 |

- MongoDB 멤버 추가(v0.5.80): 단위 `mongodb` `TestVotersAfter`·`TestAddAndPromote`·`TestRSJoinParams`, `server` `TestCreateMember`(vault 비밀 없음·다른 메이저·이미 여럿·PRIMARY 아님 거절, 짝수 경고, Job 순서, 새 멤버 키로만 풂) 통과. 실습: 컨테이너 `dbaagent-lab-db5`(db-dev-02, dev)를 더해 MongoDB 9.0.8 설치 → `dbactl replica setup --engine mongodb --source db-dev-01 --replica db-dev-02 --wait`: 두 Job 성공(STARTUP → STARTUP2 → SECONDARY, 약 1분). rs.conf는 db-dev-02 `votes 0, priority 0, tags {dba_agent: joining}`(투표 멤버 1개 유지, 결과 note), 원본에 넣은 문서가 새 멤버에서 읽힘, db-dev-02 agent가 넘겨받은 비밀번호로 접속해 인벤토리 `replica`(멤버 2개), mongodb_exporter `mongodb_up 1`, 과거 데이터는 `/data/mongodb/data.before-join-…`에 남음.
- MySQL 전환(v0.5.80): 단위 `mysql` `TestSwitchoverParams`, `server` `TestSwitchover`(비밀번호 없음·역할 반대·SQL 멈춤·MongoDB 거절, Job 3개 순서와 params, 양쪽 job key로 풂, 새 원본 vault에 복사, 승격 전 실패 → `switchover_revert` 1개, 승격 뒤 실패 → 만들지 않음) 통과. 실습(db-stg-01 ↔ db-stg-02): 전환 성공(db-stg-02 쓰기 받음, db-stg-01은 db-stg-02의 replica로 IO·SQL Yes·쓰기 거절, my.cnf 양쪽 맞음, 새 원본에 쓴 행이 과거 원본에 들어옴) → 반대로 다시 전환(db-stg-02 vault에 복사된 비밀번호 사용) → 원래 배치. 실패 경로: replica의 SQL 스레드를 멈추고 전환 → demote가 60초 뒤 "did not apply … this server writes again"으로 실패, db-stg-01 `read_only 0`·my.cnf OFF, promote는 `after`로 취소, SQL 스레드를 다시 켜 따라잡음.
- MongoDB 전환·멤버 제거(v0.5.81): 단위 `mongodb` `TestRaisePriority`(가장 큰 값 + 1, 이미 가장 높음, 투표권 없음·없는 멤버·1000 거절), `TestRemoveMember`(투표 멤버 제거, 없는 멤버, 과반 잃음·마지막 투표 멤버 거절, 투표권 없는 멤버), `server` `TestRSStepDownAndRemove`(PRIMARY 아님·지연·동기화 중 거절, prod operator 거절·확인, Job 하나와 대상 host:port, PRIMARY 제거·없는 멤버 거절, agent 등록 경고) 통과. 실습(db-dev-01·db-dev-02): 투표권 없는 db-dev-02로 전환 → agent가 "has no vote"로 거절. 실습에서 수동으로 투표권을 준 뒤 전환 성공(8초, db-dev-02 priority 2) → 반대로 전환 성공(db-dev-01 priority 3). PRIMARY 제거는 계획에서 거절, db-dev-02 제거 성공(투표 멤버 1). 다시 넣기는 처음에 `rs_join` 사전 확인이 REMOVED 서버의 `listDatabases` 거절로 실패해 고침(7.3) → 두 Job 성공, 원래 배치(db-dev-02 투표 없음, joining)로 돌아옴.
- replica에서 DB백업(v0.5.81): 단위 `mysql` `TestPausedFor`(멈춤 표시, 따라잡는 동안 유지, 따라잡으면·다른 이유로 멈추면 지움), `api` `TestReplicationProblem`(멈춤 표시 중 SQL No는 문제 아님, IO도 멈추면 문제, 지연 알림 없음) 통과. 실습: `dbactl backup run --host db-stg-02 --wait` → 진행 "replica of db-stg-01:3306: SQL thread stopped for the dump" → "SQL thread started again", manifest `consistent: true`·`replica_of: db-stg-01:3306`·db-stg-02의 binlog 위치와 GTID, 끝난 뒤 IO·SQL Yes·지연 0, 복제 알림 없음. 덤프가 35초로 짧아 inventory가 멈춤 표시를 실은 보고는 실습에서 보지 못함(단위만).
- 순차 메이저 업그레이드(v0.5.81): 단위 `server` `TestRollingUpgrade`(repo 없음·경로 아님·다른 메이저·역할 반대·MongoDB 거절, 확인, Job 5개 순서·`after`·params, promote의 after가 demote), `mysql` `TestPluginLibs`, `TestEditServerTwoSections`, `pkgjobs` `TestServiceStartWaitsForEngine` 통과. 실습: 컨테이너 `dbaagent-lab-db6`(db-stg-03, stg)를 더하고 db-stg-02의 MySQL 26.10을 지운 뒤 두 서버에 9.7.4.1 설치 → db-stg-02 원본, db-stg-03 replica.
  - 첫 시도: 1번 `major_upgrade`(db-stg-03)가 첫 기동의 `[ERROR] Can't open shared library server_audit.so`로 실패하고 뒤 4개는 취소, 원본은 그대로. 9.7 패키지 `my.cnf`의 감사 플러그인 블록을 26.10 패키지가 갖고 있지 않음 → 업그레이드 검사에 `plugin` BLOCK을 더함(major-upgrade.md 4). db-stg-03을 9.7로 다시 만들고 두 서버 `my.cnf`의 감사 플러그인 줄을 주석으로 막음.
  - 두 번째: 다섯 Job 성공(replica 업그레이드 11분 23초 → 전환 9초 → 과거 원본 업그레이드 10분 49초 → 복제 시작 9초). 둘 다 26.10.0, db-stg-03 원본(쓰기 받음), db-stg-02는 db-stg-03의 replica(IO·SQL Yes, 지연 0, super_read_only 1), 업그레이드 전 행과 뒤에 새 원본에 넣은 행이 과거 원본에 있음.
  - 함께 찾아 고친 것: 9.7 패키지 `my.cnf`에 `[mysqld]` 섹션이 둘(감사 플러그인 블록)이라 9.7 새 설치가 "more than one [mysqld] section"으로 실패 → my.cnf 편집이 여러 `[mysqld]`를 다룸(옵션은 mysqld가 마지막으로 읽는 줄에서 바꾸고, 새 옵션은 첫 섹션에). 엔진 `service start`가 mysqld가 접속을 받기 전(복구 37초)에 성공으로 끝나 바로 뒤 Job이 소켓 없음으로 실패 → 시작은 agent 계정으로 접속될 때까지 기다림.
- MongoDB 순차 메이저 업그레이드(v0.5.82): 단위 `server` `TestMongoRollingUpgrade`(repo 없음·한 메이저 건너뜀·PRIMARY 아님·관리하지 않는 멤버 거절, 확인, Job 4개 순서 `--replica` → 다른 SECONDARY → `rs_stepdown` → 과거 PRIMARY, params), `mongodb` 패키지 통과. 실습: db-stg-02(db4)·db-stg-03(db6)에 MongoDB 8.3.17 설치(MySQL과 함께) → `replica setup --engine mongodb`로 db-stg-03을 멤버로(두 Job 성공) → 실습에서 수동으로 db-stg-03에 투표권 → 문서 1개 → `replica upgrade --engine mongodb --primary db-stg-02 --replica db-stg-03 --repo mongodb90 --wait`: 세 Job 성공, 4분(db-stg-03 업그레이드 2분, 전환 9초, db-stg-02 업그레이드 1분 35초). 둘 다 9.0.8(`mongodb-9.0.8-3.DBA`), db-stg-03 PRIMARY(priority 2)·db-stg-02 SECONDARY, FCV 8.3 그대로, 문서 남음.
- PostgreSQL standby·전환(v0.5.83): 단위 `postgresql` `TestSlotName`·`TestHBAWith`·`TestLocalOnly`·`TestParseLSN`·`TestControlData`·`TestReplicaStartParse`·`TestPGSwitchoverParse`, `server` `TestCreatePGReplica`(다른 메이저·standby 원본·이미 복제·vault 비밀 없음 거절, Job 2개 순서·`after`·params, 두 agent 키로 같은 비밀번호, 원본 비밀번호 묶음은 replica 키로만, 두 vault에 `postgresql.dba_repl`), `TestPGSwitchover`(비밀번호 없음·다른 standby 거절, Job 3개 순서, rejoin params, 새 원본 vault 복사, 승격 전 실패 → `switchover_revert` engine postgresql·포트 5432) 통과. 실습: db-dev-02(db5)에 PostgreSQL 19.0 설치 → `--restart` 없이 setup → 1번이 "listen_addresses is localhost … run again with --restart"로 precheck에서 실패(conf.d·pg_hba 그대로) → `--restart`로 두 Job 성공. `pg_stat_replication` db-dev-02 streaming, slot `dba_db_dev_02` active, 원본에 넣은 행이 standby에 보임, standby inventory `replica`(source db-dev-01:5432, 지연 0), standby의 postgres_exporter `pg_up 1`(넘겨받은 비밀번호). 전환 db-dev-01 → db-dev-02 세 Job 성공(약 10초), 새 원본에 쓴 행이 과거 원본에 들어오고 과거 원본의 slot이 지워짐 → 반대로 다시 전환해 원래 배치.
- 실패 경로 실습(2026-12-26, 실습 컨트롤 서버의 저장소는 MySQL metadb):
  - PostgreSQL 되돌리기: db-dev-02(standby)에서 `pg_wal_replay_pause()` 뒤 전환 → demote 성공(받기는 계속) → promote가 60초 뒤 "did not finish the old source's WAL … not promoted"로 실패 → 컨트롤 서버가 db-dev-01에 `switchover_revert`(성공, Critical "db-dev-01 writes again through job …"), 3번 `replica_start`는 `after`로 취소. db-dev-01 원본으로 다시 쓰기 받음, `pg_wal_replay_resume()` 뒤 db-dev-02 다시 streaming.
  - MySQL 되돌리기: db-stg-02(replica) agent를 멈추고 전환 → demote 성공 → 실습에서 수동으로 db-stg-03 `super_read_only`·`read_only`를 OFF → agent 시작 → promote가 precheck에서 "db-stg-03:3306 still takes writes (super_read_only is off): not promoting"으로 실패 → `switchover_revert` 성공(replica가 read_only라 열어도 됨을 확인, my.cnf `read_only`·`super_read_only = OFF`). 쓰기는 수동으로 먼저 열었으니 되돌리기가 실제로 바꾼 것은 my.cnf. 복제는 db-stg-02 ← db-stg-03 그대로 IO·SQL Yes.
  - MongoDB 세 번째 멤버: db-stg 세트(db-stg-03 PRIMARY)에서 실습에서 수동으로 db-stg-02를 `votes 0, priority 0, joining`으로 되돌림(투표 멤버 1) → db-stg-01(db2)에 MongoDB 9.0.8 설치 → `replica setup --engine mongodb --source db-stg-03 --replica db-stg-01 --wait` 두 Job 성공 → db-stg-02·db-stg-01 모두 `votes 1, priority 1`(투표 멤버 3). 투표권을 받은 뒤에도 태그 `dba_agent: joining`은 남는다(투표 판단은 votes로 하므로 동작에는 영향 없음).
  - 앞 Job 실패 뒤 취소: 위 두 되돌리기와 PostgreSQL `--restart` 없는 setup에서 다음 Job이 MySQL 저장소에서 `canceled`.
- 시험하지 않은 것: PostgreSQL demote가 standby의 checkpoint 수신을 확인하지 못해 다시 시작하는 경로(단위만), PostgreSQL standby 둘 이상, 물리 DB백업에서 MySQL replica 만들기(실습 stg에 XtraBackup 없음, `server_uuid` 다시 만들기 경로 포함), prod 실행, 원본 binlog가 지워진 경우.

## 9. 코드 위치

| 부분 | 위치 |
|---|---|
| 상태 형식·판정 | `internal/api/replication.go` (`Replication`, `Problem`, `Lagging`, `Summary`) |
| MySQL 읽기 | `internal/agent/engine/mysql/replication.go` (`Detect`에서 부름) |
| MongoDB 읽기 | `internal/agent/engine/mongodb/replication.go` |
| PostgreSQL 읽기 | `internal/agent/engine/postgresql/replication.go` (`TestParseReplication`) |
| 알림 | `internal/controller/server/agent_handlers.go` (`replicationAlerts`) |
| 화면 | `internal/controller/server/web_servers.go`(칩·필터), `internal/controller/web/templates/server.html`(복제 카드) |
| replica 만들기·멤버 추가 | `internal/controller/server/replica_handlers.go`(`POST /v1/replicas`, `memberPlan`, `createMember`), `internal/agent/engine/mysql/replica.go`(`ReplAccount`, `ReplicaStart`), `internal/agent/engine/mongodb/member.go`(`RSJoin`, `RSMemberAdd`, `votersAfter`), `internal/api/replica.go`, `cmd/dbactl/replica.go` |
| 전환 | `internal/controller/server/switchover_handlers.go`(`POST /v1/switchovers`, `switchoverEnded`), `internal/agent/engine/mysql/switchover.go` |
| 순차 메이저 업그레이드 | `internal/controller/server/rolling_handlers.go`(`POST /v1/rolling-upgrades`, `rollingPlan`), `internal/controller/server/rolling_mongo.go`(`mongoRollingPlan`), `internal/agent/engine/mongodb/major.go`·`update.go`(`isPrimary`, `waitRole`은 `mongodb.go`), `internal/controller/server/switchover_handlers.go`(`switchoverJobs`, `createChain`), `internal/agent/engine/mysql/major.go`(`pluginLibs`) |
| replica에서 DB백업 | `internal/agent/engine/mysql/replica_backup.go`(`pauseReplica`, `pausedFor`), `internal/agent/engine/mysql/backup.go`(`do`), `internal/api/replication.go`(`Paused`) |
| MongoDB 전환·멤버 제거 | `internal/controller/server/rs_handlers.go`(`stepDownPlan`, `POST /v1/replicas/remove`), `internal/agent/engine/mongodb/stepdown.go`(`RSStepDown`, `raisePriority`, `RSMemberRemove`, `removeMember`) |
| PostgreSQL standby·전환 | `internal/controller/server/replica_pg.go`(`pgReplicaPlan`, `createPGReplica`, `pgSwitchoverChecks`, `pgSwitchoverJobs`), `internal/agent/engine/postgresql/replica.go`(`ReplAccount`, `ReplicaStart`, `SwitchoverDemote`, `SwitchoverPromote`, `SwitchoverRevert`), `internal/agent/enginemux.go`(엔진별 Job 나눔) |
| 수동 승격 뒤 정리 | `internal/controller/server/failover_backfill.go`(`POST /v1/failover-backfills`, `failoverBackfillPlan`), `internal/agent/engine/mysql/failover_backfill.go`(`FailoverBackfill`, `fetchPeerBinlogs`, `conflictTable`), `internal/agent/engine/mysql/backfill.go`(`backfillStatus`) |
| Job 순서 | `internal/controller/store/memstore.go`(`afterBlocks`), `internal/controller/store/mysql.go`(`ClaimNextJob`), migration `0032_job_after.sql` |

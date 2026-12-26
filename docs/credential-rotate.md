# 비밀번호 교체 (`credential_rotate`) 설계

- 판: v1.1 (2026-12-26, PostgreSQL standby 4.4.1)
- 관련: [DESIGN.md](DESIGN.md) 3.5(비밀 관리), 5.x(Job), [windows-mssql.md](windows-mssql.md) 5.1, [postgresql.md](postgresql.md)
- 2차 로드맵의 첫 항목. DESIGN 3.5.5 "교체" 줄과 4장 Job 목록의 `credential_rotate`를 구현한다.

## 1. 목표와 범위

| 들어가는 것 | 빠지는 것(이 판) |
| --- | --- |
| agent가 만든 DB 계정의 비밀번호를 새 무작위 값으로 바꾸기: escrow → DB → 로컬 파일 → exporter 재시작 → 확인 | 분실 시 재설정·비밀 파일 복원: [credential-reset.md](credential-reset.md)(v0.5.73) |
| MySQL `dba_agent`·`exporter`·`root`, MongoDB `dba_admin`·`dba_backup`·`dba_exporter`, MSSQL `dba_agent`·`dba_exporter`, PostgreSQL `dba_agent`·`dba_exporter` | MongoDB keyFile(멤버 전체 재시작이 필요해 이중화 연동 때), Datadog 계정(만들지 않음) |
| 수동 실행(웹 서버 화면, `dbactl credential rotate`), 주기 교체(선택, 기본 꺼짐) | 애플리케이션 계정(사람이 관리) |
| 실패하면 이전 비밀번호로 되돌림, agent가 중간에 죽어도 이어서 끝냄 | controller 메타DB 계정 `dba_controller`(escrow 밖, 3.5.5) |

## 2. 원칙

1. **escrow 최신 버전 = DB에 걸린 비밀번호.** Job이 끝났을 때(성공이든 실패든) 이 규칙이 지켜져야 한다. 실패해서 되돌리면 이전 값을 새 버전으로 다시 escrow한다(버전은 줄지 않는다).
2. **escrow를 먼저, DB는 그다음**(3.5.1 그대로). escrow가 안 되면 DB를 건드리지 않는다.
3. **비밀번호는 Job 결과·이벤트·로그·명령 인자에 남지 않는다.** 결과에는 계정과 escrow 버전만 남는다.
4. **인스턴스 잠금**(5.2)을 잡는다. 백업·복구·업데이트와 겹치지 않는다. PITR 로그 전송(binlog·oplog·로그 백업)은 잠금 밖에서 계속 돌며, 새 연결부터 새 비밀번호를 쓴다(아래 4.3).
5. **서버 안에서만 바꾼다.** MySQL은 `SET sql_log_bin = 0`으로 binlog에 남기지 않는다(계정은 서버마다 escrow가 따로라서 복제본에 같은 값을 퍼뜨리면 안 됨). 이중화 연동(2차 4번)에서 다시 본다.

## 3. Job

### 3.1 매개변수와 권한

```json
{"engine": "mysql", "accounts": ["dba_agent", "exporter"]}
```

- `engine`: `mysql` | `mongodb` | `mssql` | `postgresql`. 서버에 관리 중인 그 엔진이 있어야 한다.
- `accounts`: 비우면 그 엔진에서 교체할 수 있는 모든 계정(1장 표).
- 권한: operator. **prod는 admin과 `confirm`(호스트 이름 다시 입력)**. 비밀번호가 바뀌는 순간 exporter가 몇 초 끊길 수 있고, 잘못되면 agent가 DB에 못 붙기 때문이다.
- 결과: `{"engine":"mysql","accounts":[{"account":"dba_agent","secret":"mysql.dba_agent","from":3,"to":4}]}`.

### 3.2 계정마다 순서

| 단계 | 하는 일 | 실패하면 |
| --- | --- | --- |
| 1. 지금 값 | 로컬 파일(agent·exporter 계정) 또는 escrow 최신(MySQL `root`)에서 지금 비밀번호를 읽고, 그 값으로 실제 접속되는지 본다 | 아무것도 안 바뀜. "지금 비밀번호로 접속 안 됨: `dbactl secret get`으로 확인" |
| 2. 새 값 | 32자 무작위(엔진이 허용하는 글자) | — |
| 3. escrow | `PUT /v1/agents/{id}/secrets/<엔진>.<계정>` → 버전 N. 체크포인트에 (계정, N-1, N) 기록 | 아무것도 안 바뀜 |
| 4. DB 반영 | 엔진별(4장). MySQL은 이전 값을 함께 살려 둠 | 이전 값을 N+1로 다시 escrow. 끝 |
| 5. 로컬 파일 | `/etc/dba-agent/secrets/<엔진>.cnf`(agent 계정), exporter 설정 파일(exporter 계정). 원래 소유자·권한 유지. MySQL `root`는 파일이 없다 | 4를 되돌림(이전 값으로 다시 바꿈) + 파일 원복 + 이전 값을 N+1로 escrow |
| 6. 확인 | 새 값으로 새 연결. exporter 계정이면 exporter 재시작 후 `*_up 1` | 5와 같음 |
| 7. 마무리 | MySQL만: `ALTER USER … DISCARD OLD PASSWORD` | 경고만(이전 값이 하루 더 살아 있을 뿐). 다음 교체 때 지워짐 |

- 여러 계정이면 하나씩 끝내고 다음으로 간다. 앞 계정이 성공한 뒤 뒤 계정이 실패하면 앞 계정은 그대로 두고(이미 일관됨) Job은 실패로 끝낸다. 결과에 계정마다 성공·실패가 남는다.
- agent 자신의 계정(`dba_agent`, `dba_admin`)도 같은 순서다. 바꾼 뒤 agent의 공유 연결(MSSQL `LogDB` 등)은 다음 사용 때 다시 연결된다.

### 3.3 agent가 중간에 죽으면

`credential_rotate`는 `Resumer`다(agent_update와 같은 장치). 다시 뜬 agent가 체크포인트를 읽고:

1. escrow 버전 N(새 값)으로 접속되면 → 5·6·7을 이어서 한다.
2. 안 되고 N-1(이전 값)으로 접속되면 → 4부터 다시 한다(같은 값을 다시 거는 것은 문제없음).
3. 둘 다 안 되면 → 실패. "escrow 버전 N-1·N 모두 접속 안 됨: runbook(3.5.3)". 사람이 본다.

## 4. 엔진별 DB 반영

### 4.1 MySQL

- `SET sql_log_bin = 0; ALTER USER '<u>'@'localhost' IDENTIFIED BY '<새 값>' RETAIN CURRENT PASSWORD;` (8.0.14+ 이중 비밀번호). 이전 값도 계속 받으므로 5·6 사이에 exporter·mysqlsh가 끊기지 않는다.
- 되돌리기: `ALTER USER … IDENTIFIED BY '<이전 값>'` 후 `DISCARD OLD PASSWORD`.
- 마무리: `ALTER USER … DISCARD OLD PASSWORD`.
- 문장은 0600 임시 옵션 파일 + stdin으로 `mysql` 클라이언트에 넘긴다(명령 인자에 비밀번호 없음). agent의 `dba_agent` 연결로 실행한다(`root`도 `dba_agent`가 바꾼다. `dba_agent`는 `WITH GRANT OPTION`).
- `root` 확인: 새 값으로 소켓 접속.

### 4.2 MongoDB

- `db.getSiblingDB("admin").updateUser("<u>", {pwd: "<새 값>"})`. 이중 비밀번호가 없어서 5까지 짧게 이전 값이 안 받아진다. mongodump는 Job마다 임시 설정을 새로 만들기 때문에 잠금 때문에 겹치지 않는다. oplog 전송은 다음 주기에 새 값을 읽는다(실패한 한 주기는 다시 시도).
- mongosh에는 stdin으로 스크립트를 넘기고 접속 정보는 임시 설정 파일로 준다.
- `rs0`은 서버마다 하나뿐이라 지금은 이 서버에만 적용된다.

### 4.3 MSSQL

- `ALTER LOGIN [<u>] WITH PASSWORD = N'<새 값>'` (`dba_agent`는 sysadmin). `CHECK_POLICY`는 만들 때 값을 그대로 둔다.
- agent의 로그 백업 연결(공유 `LogDB`)은 다음 사용 때 핑이 실패하면 새 비밀번호로 다시 연다.
- `dba_exporter`: `sql_exporter.yml`의 `data_source_name`을 고치고 `sql_exporter` 서비스를 다시 시작.

### 4.4 PostgreSQL

- `ALTER ROLE <u> WITH PASSWORD '<새 값>'`(scram-sha-256). 문장은 `psql`에 stdin으로, 접속 비밀번호는 0600 임시 `PGPASSFILE`로 준다. `log_statement`가 켜져 있어도 비밀번호가 로그에 남지 않게 문장을 `SET log_statement = 'none'` 뒤에 둔다.
- `dba_exporter`: `/etc/postgres-exporter/postgres-exporter.env`의 `DATA_SOURCE_NAME`을 고치고 `postgres_exporter` 재시작.

#### 4.4.1 standby (v0.5.83)

standby([ha.md](ha.md) 6.4)는 원본의 물리 사본이라 role과 비밀번호가 원본 것이고, 읽기 전용이라 바꿀 수 없다.

- standby에 `credential_rotate`·`credential_reset`(engine `postgresql`)을 요청하면 컨트롤 서버가 거절한다(HTTP 400, "Run … on <원본>"). 주기 교체(5장)도 standby의 PostgreSQL은 건너뛴다.
- 원본에서 두 Job 중 하나가 끝나면(성공이든 실패든) 컨트롤 서버가 그 원본을 source로 하는 standby마다: 원본 escrow 최신 값이 standby escrow와 다른 계정만 standby vault에 넣고(만든 사람 `controller`, 감사 `secret.create`) → standby에 `secret_restore`(그 계정들)를 만든다. `secret_restore`는 새 값으로 접속되는지 보고(원본의 `ALTER ROLE`이 WAL로 이미 와 있음) 파일과 exporter를 고친다([credential-reset.md](credential-reset.md) 2).
- 복사나 Job 만들기가 실패하면 standby에 Warning 알림. 그동안 standby의 agent·exporter는 접속하지 못한다.

## 5. 주기 교체 (선택)

- controller 설정 `credential.rotate_days` (기본 `0` = 끔). 0보다 크면 controller가 하루 한 번, 관리 중인 엔진마다 교체 대상 계정의 escrow 최신 버전이 이 날수보다 오래됐는지 본다.
- 오래됐으면 그 서버의 **다음 유지관리 시간**(maintenance window)을 `not_before`로 `credential_rotate` Job을 만든다. 만든 사람은 `scheduler`. 같은 서버·엔진에 대기·실행 중인 교체 Job이 있으면 만들지 않는다.
- prod도 confirm 없이 만든다(사람이 정한 설정이 근거). 감사로그에 남는다.
- 실패하면 기존 Job 실패 알림(prod critical)을 그대로 탄다.

## 6. controller·dbactl·웹

- `dbactl credential rotate <host> --engine mysql [--account dba_agent,...] [--confirm <host>] [--not-before ...]`
- `dbactl credential status [<host>]`: 서버·엔진·계정마다 escrow 최신 버전과 마지막으로 바뀐 날(값은 없음).
- `GET /v1/credentials?host=`: 위 상태. viewer 이상.
- 웹 서버 상세에 **DB 계정** 칸: 계정, escrow 버전, 마지막 교체(며칠 전), 주기 교체 설정 시 다음 교체 예정. "비밀번호 교체" 버튼 → 확인 화면(prod는 호스트 이름 입력) → Job. 운영자 이상에게만 버튼이 보인다.
- 알림: 성공은 알림 없음(감사로그·실행이력). 실패는 기존 Job 실패 알림.

## 7. 안전장치 정리

| 위험 | 막는 방법 |
| --- | --- |
| escrow와 DB가 달라짐 | 2.1 규칙: 되돌릴 때 이전 값을 새 버전으로 escrow. 체크포인트로 중간 crash도 수렴 |
| 비밀번호 노출 | 결과·로그에 없음, 임시 파일 0600 후 지움, stdin으로 전달, MySQL·PG는 문장 로그 끔 |
| 복제본에 퍼짐 | MySQL `sql_log_bin=0`. MongoDB·PG·MSSQL은 이중화 연동 때 |
| 교체 중 백업과 겹침 | 인스턴스 잠금 |
| exporter 끊김 경보 | MySQL 이중 비밀번호, 나머지는 재시작 몇 초(경보 `for` 시간 안) |

## 8. 시험

- 단위: 계정 순서, 실패 단계마다 되돌리기와 escrow 버전, 체크포인트 이어가기(가짜 Rotator).
- lab: MySQL 컨테이너(`dbaagent-test-mysql`), MSSQL 컨테이너, PostgreSQL 컨테이너에서 실제 교체 → 새 값 접속·이전 값 거부 확인.
- e2e: controller + agent로 `credential_rotate` Job, `GET /v1/credentials`, 주기 교체가 Job을 만드는지.
- 실습 환경: db-dev-01(MongoDB)·db-stg-01(MySQL) 교체.

### 8.1 결과 (2026-12-25)

| 시험 | 결과 |
| --- | --- |
| 단위 `credrotate`(전부 성공, DB 실패, 파일 실패, escrow 끊김, 이어가기, 잘못된 계정, 비밀번호 생성) | 통과 |
| 단위 `TestCredentialTick`(끔, 유지관리 시간의 Job 하나, 하루 한 번, 대기 중이면 안 만듦, 새 비밀번호면 안 만듦) | 통과 |
| lab `TestLabRotate`(MSSQL 2022 컨테이너): `dba_exporter`·`dba_agent` 교체, 이전 값 거부 | 통과 |
| e2e `TestCredentialRotate`(MSSQL, dev): 계정 하나, 전체, `sa` 거부, `GET /v1/credentials` 버전 | 통과 |
| 실습 db-stg-01 MySQL: `exporter`·`root`·`dba_agent` 1 → 2, 새 root로 접속, 남은 이전 비밀번호 없음, `mysql_up 1` | 통과 |
| 실습 db-dev-01 MongoDB: `dba_exporter`·`dba_backup`·`dba_admin` 1 → 2, `mongodb_up 1` | 통과 |
| 실습 db-prod-01: `confirm` 없이 요청하면 HTTP 428 | 통과 |

PostgreSQL 교체는 [postgresql.md](postgresql.md)에서 엔진과 함께 시험한다.

- standby(v0.5.83): 단위 `server` `TestPGStandbyCredentials`(standby의 교체 거절·원본 교체와 standby `secret_restore`는 받음, 원본 교체가 끝나면 다른 값만 standby vault에 복사하고 `secret_restore` 하나, 다시 불러도 새 Job 없음, standalone 원본이면 아무것도 안 함) 통과. 실습: `dbactl credential rotate db-dev-02 --engine postgresql` → HTTP 400. `dbactl credential rotate db-dev-01 --engine postgresql --wait` 성공(v3) → 1초 뒤 db-dev-02에 `secret_restore`(만든 사람 controller) 성공, 두 계정 `restored`, db-dev-02 escrow v3, standby postgres_exporter `pg_up 1`.

# 메이저 업그레이드 (1차·2차 설계)

- 상태: 1차 구현 완료 (2026-12-17). 2차(변경 전 DB백업, dba-agent 메이저 교체) 구현 (2026-12-25, DESIGN v0.5.75, 11장). PostgreSQL 엔진(`pg_upgrade --link`)은 DESIGN v0.5.78, [postgresql.md](postgresql.md) 15장. 코드 위치와 실습 결과는 10장, 하지 않은 것은 9장·11.3
- 관련: DESIGN D15(DB백업 도구 호환)·D20(패키지를 지우고 새 메이저 설치)·5.1·6.1·11.2 4번, [server-edit.md](server-edit.md), [conf-backup-redesign.md](conf-backup-redesign.md)

## 1. 결정 사항 (1차)

| 항목 | 결정 |
|---|---|
| 방식 | **기존 서버에서 바로 올린다**(in-place). 새 서버에 설치하고 DB복구한 뒤 전환하는 방식은 2차 |
| 범위 | **엔진**(MySQL, MongoDB)과 **도구**(mysql-shell, mongodb-tools, mongosh, mysqltop, mongodbtop)·**exporter**(node_exporter, mysqld_exporter, mongodb_exporter, datadog-agent). dba-agent 자신의 메이저 교체는 2차(11.2) |
| 엔진 경로 | MySQL **8.4 → 9.7**, **9.7 → 26.10**. MongoDB **8.3 → 9.0**. 작업 한 번에 한 단계만(8.4 → 26.10은 두 번) |
| 사전 점검 | 서버를 바꾸지 않고 점검만 하는 **`upgrade_check`** 작업을 둔다. `major_upgrade`도 시작 전에 같은 점검을 한다 |
| 변경 전 수동 DB백업 | 변경(change)에 **선택 항목**으로 둔다. **기본은 끔**. 켜면 엔진 단계 앞에 그 엔진의 수동 DB백업 단계가 들어간다(2차, 11.1) |
| 되돌리기 | 새 버전이 데이터를 바꾸기 전에 실패하면 이전 메이저로 되돌린다. 새 버전이 데이터를 바꾼 뒤에는 되돌리지 않고 **직전 DB백업으로 DB복구**한다(다운그레이드 없음) |

## 2. 저장소와 경로

### 2.1 엔진

저장소 ID 끝 숫자가 메이저다(`mysql84`, `mysql97`, `mysql2610`, `mongodb83`, `mongodb90`). 허용 경로는 코드(`catalog.MajorPaths`)에 둔다.

| 지금 저장소 | 갈 수 있는 저장소 | 근거 |
|---|---|---|
| mysql84 | mysql97 | LTS → 다음 LTS |
| mysql97 | mysql2610 | LTS → 다음 LTS |
| mongodb83 | mongodb90 | 바로 다음 메이저만 |

- 목록에 없는 경로(예: 8.4 → 26.10, 9.0 → 8.3)는 계획 단계에서 막는다.
- 경로를 늘릴 때는 이 표와 `catalog.MajorPaths`만 고친다.

### 2.2 도구·exporter

- 같은 계열이고 끝 숫자가 지금보다 큰 저장소면 갈 수 있다(`mongosh2` → `mongosh3`, `mysqld-exporter0` → `mysqld-exporter1`). 데이터가 없어서 엔진처럼 경로를 좁히지 않는다.
- 갈 저장소는 운영자가 고른다. 화면에는 끝 숫자를 하나 올린 저장소를 기본으로 보여 주고, 저장소에 없으면 사전 점검이 막는다.
- `mysqlsh`처럼 끝 숫자가 없는 저장소는 메이저 교체 대상이 아니다. 엔진을 올릴 때 D15 규칙으로 함께 올라간다.
- 메이저 업그레이드 뒤의 일반 업데이트·인벤토리는 **설치된 메이저의 저장소**를 본다(`catalog.RepoOfInstalled`: `mongosh` 3.x는 `mongosh3`에서 업데이트).

### 2.3 저장소 교체

같은 계열 저장소는 서버에 하나만 둔다(DESIGN 6.1). 그래서 메이저 업그레이드는 다음 순서로 저장소를 바꾼다.

1. 지금 저장소 파일(`/etc/yum.repos.d/mysql84.repo`)을 같은 디렉터리의 `mysql84.repo.major`로 이름을 바꿔 둔다(dnf가 읽지 않는 이름).
2. 새 저장소 파일(`mysql97.repo`)을 받는다.
3. 성공하면 `.major` 파일을 지운다. 되돌릴 때는 새 파일을 지우고 `.major`를 원래 이름으로 되돌린다.

`pkgmgr`의 `SwitchRepo(from, to)`가 한다. 일반 `EnsureRepo`가 계열 충돌을 거부하는 동작은 그대로 둔다(실수로 메이저를 넘는 `dnf update` 방지).

## 3. 작업 (Job)

| Job | 하는 일 | 권한 (dev / stg / prod) | 서버 변경 |
|---|---|---|---|
| `upgrade_check` | 사전 점검만 하고 결과를 보고 | operator / operator / operator, 확인 없음 | 없음 |
| `major_upgrade` | 사전 점검 → 메이저 교체 | operator+확인 / operator+확인 / **admin**+확인(서버 이름) | 있음 |
| `mongodb_fcv` | MongoDB featureCompatibilityVersion 올리기 | operator+확인 / operator+확인 / admin+확인 | 있음 |

- 세 Job 모두 params는 `{"program": "mysql", "repo": "mysql97", "version": ""}` 꼴이다(`version`을 비우면 그 저장소 최신). `mongodb_fcv`는 `{"version": "9.0"}`.
- `major_upgrade`와 `mongodb_fcv`는 예약(schedules)으로 만들 수 없다. `major_upgrade`는 서버 한 대씩 변경(change)의 단계로만 만든다(`POST /v1/jobs`는 400). `mongodb_fcv`와 `upgrade_check`는 Job으로 바로 만든다(웹에서도).

### 3.1 결과 형식

```json
{
  "program": "mysql", "from": "2:8.4.13-1.DBA", "to": "2:9.7.0-1.DBA",
  "from_repo": "mysql84", "to_repo": "mysql97",
  "ok": false,
  "findings": [
    {"level": "block", "code": "upgrade_checker", "message": "..."},
    {"level": "warn",  "code": "upgrade_checker", "message": "..."},
    {"level": "ok",    "code": "config", "message": "mysqld 9.7.0 --validate-config 통과"}
  ]
}
```

- `level`: `block`(진행 불가), `warn`(진행은 되지만 읽어 볼 것), `ok`.
- `ok`는 `block`이 하나도 없을 때 참이다.

## 4. 사전 점검 항목

서버를 바꾸지 않는다. 새 버전 프로그램이 필요한 점검은 대상 rpm을 **내려받아 임시 디렉터리에 풀어서** 실행하고 설치하지 않는다(`pkgmgr` `Extract`: `dnf install --downloadonly --downloaddir`(AL2023 dnf에는 `download` 명령이 없음) → `rpm -K`로 서명 확인 → `rpm -qlp`로 디렉터리를 먼저 만들고 `rpm2cpio | cpio`). 풀어서 실행할 수 없으면 `warn`으로 남기고, `major_upgrade`는 새 버전을 설치한 직후 같은 점검을 다시 한다.

### 4.1 공통

| 코드 | 확인 | 수준 |
|---|---|---|
| `path` | 허용 경로(2장)인가 | block |
| `target` | 갈 저장소가 있고 대상 빌드가 있는가 | block |
| `disk` | agent 임시 디렉터리에 2 GiB 이상 남았는가(`major.MinFree`) | block |
| `repo` | 패키지 관리자가 저장소 교체(엔진은 패키지 제거도)를 할 수 있는가 | block |
| `tool_compat` | (엔진) 대상 버전에 맞는 DB백업 도구가 저장소에 있는가(D15) | block |

다음 둘은 agent 점검이 아니라 controller의 변경 계획이 본다.

- **DB백업 시각**: 엔진 메이저 단계의 영향 칸에 "경고: 24시간 안에 성공한 전체 DB백업이 없습니다"를 붙인다. 막지 않는다. 실패하면 되돌리는 길이 DB복구뿐이다.
- **변경 전 수동 DB백업**: 켜면 계획이 막힌다(6.2).

### 4.2 MySQL

| 코드 | 확인 | 수준 |
|---|---|---|
| `upgrade_checker` | MySQL Shell `util check-for-server-upgrade --target-version=<대상> --output-format=JSON --config-path=my.cnf`(dba_agent 계정). 오류가 있는 검사는 block, 경고는 warn. 설치된 Shell이 대상보다 낮으면(D15로 새 Shell을 먼저 설치해야 하면) warn으로 남기고, `major_upgrade`가 새 Shell을 설치한 직후 다시 돌려 오류가 있으면 서버를 바꾸지 않고 멈춘다. Shell이 없으면 warn | block / warn |
| `config` | 대상 mysqld로 지금 `my.cnf`를 `--validate-config` 검사. 새 메이저에서 없어진 옵션을 기동 전에 찾는다 | block |
| `plugin` | (v0.5.81) `my.cnf`의 `plugin-load`·`plugin-load-add` 라이브러리가 대상 빌드의 `lib/plugin`에 있는지. `--validate-config`는 플러그인을 읽지 않아, 실습에서 9.7 패키지의 `server_audit.so`(26.10 패키지에는 없음)가 업그레이드 뒤 첫 기동에서야 `[ERROR]`로 드러났다 | block |
| `managed` | agent가 관리하는 엔진인가(비밀 파일이 있는가) | block |
| `running` | mysqld가 돌고 있고 agent 계정으로 접속되는가 | block |

### 4.3 MongoDB

| 코드 | 확인 | 수준 |
|---|---|---|
| `fcv` | featureCompatibilityVersion이 지금 메이저와 같은가(8.3). 낮으면 먼저 `mongodb_fcv` | block |
| `replset` | replica set이 정상이고 이 서버가 PRIMARY 또는 SECONDARY인가(v0.5.82부터 SECONDARY도, 순차 업그레이드 [ha.md](ha.md) 7.6). 다시 시작한 뒤 같은 역할이 될 때까지 기다린다 | block |
| `managed`·`running` | agent가 관리하는 엔진인가, mongod가 돌고 있고 접속되는가 | block |
| `config` | 지금 `mongod.conf`가 읽히는가. mongod에는 설정만 검사하는 옵션이 없어 대상 버전이 아는 옵션인지는 기동해 봐야 안다. 기동에 실패하면 FCV가 그대로라 이전 버전으로 되돌린다 | block |

### 4.4 도구·exporter

| 코드 | 확인 | 수준 |
|---|---|---|
| `tool_compat` | DB백업 도구(mysql-shell, mongodb-tools)를 올린 버전이 설치된 서버와 맞는가(D15). 그 서버 버전의 호환 규칙이 없으면 warn | block / warn |
| `service` | (exporter) 지금 서비스 상태. 돌고 있으면 업그레이드 뒤 다시 띄우고 응답을 확인한다 | ok |

## 5. 절차

### 5.1 MySQL

| 단계 | 내용 | 실패하면 |
|---|---|---|
| 0 | 사전 점검(4장). block이 있으면 아무것도 바꾸지 않고 끝 | 변경 없음 |
| 1 | 대상 버전에 맞는 mysql-shell 설치(D15) | 변경 없음(Shell만 바뀜) |
| 2 | binlog 수집 멈춤 | 수집 다시 시작 |
| 3 | `SET GLOBAL innodb_fast_shutdown = 0` 후 mysqld 정상 종료 | mysqld 다시 시작 |
| 4 | `my.cnf`를 Job 임시 디렉터리에 복사 | mysqld 다시 시작 |
| 5 | `mysql` 패키지만 제거(데이터 디렉터리 유지, `%preun`은 서비스 중지·자동 기동 해제만) | 이전 패키지 재설치 → 설정 복원 → 기동 |
| 6 | 저장소 교체(2.3) | 저장소 되돌림 → 이전 패키지 재설치 → 기동 |
| 7 | 대상 `mysql` 설치. 설정 파일 복원, 새 기본 설정은 `my.cnf.rpmnew`로 남김 | 새 패키지 제거 → 저장소 되돌림 → 이전 패키지 재설치 → 기동 |
| 8 | 새 mysqld로 `--validate-config` 다시 검사 | 7과 같음 |
| 9 | 자동 기동 켜고 mysqld 시작. 데이터 사전 업그레이드는 mysqld가 스스로 한다 | 이전 메이저로 되돌려 시작을 시도. 시작되지 않으면 FAILED + "DB복구 필요" |
| 10 | 사후 확인: 버전, 접속, 오류 로그에 `[ERROR]` 없음, binlog 수집 다시 시작, mysqld_exporter 응답 | FAILED(서버는 새 버전으로 떠 있음) |

- 단계 9에서 새 mysqld가 오류 로그에 데이터 사전·서버 업그레이드 시작(`MY-013381`, "Data dictionary upgrading", "Server upgrade from")을 남겼으면 데이터가 바뀐 것으로 보고 이전 메이저로 되돌리지 않는다. 결과에 `restore: true`, Slack은 Critical(빨강)이다.
- agent가 단계 2~9 사이에 재시작되면 Job은 "agent restarted while the job was in RUNNING"으로 FAILED가 된다. 자동으로 이어 가지 않는다. 서버를 수동으로 정리하는 방법은 [operations.md](operations.md) "메이저 업그레이드".

### 5.2 MongoDB

MySQL과 같은 순서다. 차이는 다음과 같다.

- 단계 2는 oplog 수집을 멈춘다. 단계 3은 `systemctl stop mongod`다. 단계 8(설정 검사)은 없다.
- 설정 파일은 `/etc/mongodb/mongod.conf`, keyfile은 패키지가 지우지 않으므로 그대로 둔다.
- **FCV는 올리지 않는다.** 바이너리만 바꾸고 FCV는 그대로 두므로, FCV를 올리기 전에는 이전 바이너리로 돌아갈 여지가 남는다. 며칠 지켜본 뒤 `mongodb_fcv`로 따로 올린다.
- 사후 확인: 버전, 멈추기 전과 같은 역할(PRIMARY 또는 SECONDARY), mongodb_exporter 응답. 새 mongod가 뜨지 않거나 버전이 다르면 이전 메이저로 되돌리고 시작한다(FCV가 그대로이므로 DB복구가 필요 없다).
- `mongodb_fcv`는 `setFeatureCompatibilityVersion: <실행 중 major.minor>, confirm: true`다. 실행 중인 버전보다 높거나 낮은 값, 이미 같은 값은 PRECHECK에서 거부한다.

### 5.3 도구·exporter

1. 사전 점검(4.4).
2. exporter면 서비스를 멈춘다.
3. 저장소 교체(2.3).
4. 같은 패키지 이름을 새 저장소에서 설치(dnf 트랜잭션 한 번). 설정 파일은 rpm의 `%config(noreplace)` 규칙대로 남는다. rpm이 메이저 교체를 막는 도구 rpm은 아직 없다. 생기면 엔진처럼 제거 후 설치로 바꾼다.
5. exporter면 다시 띄우고 응답을 확인한다.

실패하면 저장소를 되돌리고 이전 빌드를 다시 설치한다.

## 6. 변경(change)과 화면

### 6.1 변경 항목

- 동작 **`major`**("메이저 업그레이드")를 둔다. `--item mysql:major@mysql97`, `--item mongosh:major:3.0.1@mongosh3`처럼 갈 저장소를 붙인다.
- 엔진에 `major`를 고르면 그 엔진의 DB백업 도구는 Job 안에서 D15대로 맞추므로 따로 고르지 않아도 된다.
- XtraBackup(`percona-xtrabackup`)은 메이저마다 rpm 이름이 같고 저장소만 다르다(`xtrabackup84`, `xtrabackup97`). 그래서 도구 메이저 업그레이드는 없고, MySQL 메이저 업그레이드가 mysqld를 올린 뒤 XtraBackup을 다음 메이저 저장소에서 다시 설치한다. 사전 점검은 다음 메이저 저장소에 빌드가 없으면 warn을 낸다(물리 DB백업이 그동안 실패한다). 옮기기에 실패하면 mysqld는 새 메이저로 돌고 Job은 실패로 남는다: 서버 수정에서 XtraBackup을 업그레이드한다.
- 단계 순서: 변경 전 파일백업 → 변경 전 수동 DB백업(켰을 때, 엔진 단계 바로 앞) → 엔진 메이저 → 도구·exporter 메이저 → 나머지(기존 순서). dba-agent 메이저는 맨 뒤(11.2).
- 엔진 메이저는 유지보수 시간이 60분 이상 남아야 시작한다. 도구·exporter는 기존과 같이 5분.
- 엔진의 `update`와 `major`는 한 변경에서 함께 고를 수 없다.

### 6.2 변경 전 수동 DB백업 선택

- 변경 요청에 `db_backup`(기본 `false`)을 둔다. dbactl `--db-backup`, 화면 확인 단계에 체크박스(기본 해제).
- 켜면 엔진 업데이트·메이저 업그레이드 단계마다 그 앞에 수동 DB백업 단계가 들어간다(11.1). 엔진 단계가 없는 변경에서 켜면 계획이 막힌다.

### 6.3 화면

- 서버 수정 화면의 엔진·도구 줄에 **`메이저 업그레이드`** 동작을 둔다. 엔진은 `MajorPaths`에 다음 저장소가 있을 때, 도구·exporter는 저장소 이름에 끝 숫자가 있을 때 보인다(다음 메이저 rpm이 실제로 있는지는 사전 점검이 본다). 고르면 갈 저장소(2장)와 버전을 고른다.
- 서버 상세에 **`메이저 업그레이드 점검…`**을 둔다. `upgrade_check`를 만들고 결과를 실행 화면에서 block·warn·ok 표로 보여 준다. 변경 확인 화면에는 최근 점검 결과를 함께 보여 주지 않는다.
- 서버 수정의 버전 칸은 고른 저장소의 버전 목록이다(엔진은 미리 조회, 도구·exporter는 비우면 그 저장소 최신). 첫 항목은 "저장소 최신"이다.
- MongoDB가 설치된 서버 상세에 **`FCV 올리기…`**를 둔다. 서버 이름을 입력받아 `mongodb_fcv`를 만든다(이미 같으면 PRECHECK가 거부). 인벤토리가 FCV를 보고하지 않아 낮을 때만 보이게 하지는 못했다.

### 6.4 dbactl

```
dbactl upgrade check --host db-stg-01 --program mysql --repo mysql97     # 끝날 때까지 기다려 BLOCK/WARN/ok 표
dbactl change apply --host db-stg-01 --at maintenance --item mysql:major@mysql97 --confirm db-stg-01 [--db-backup]
dbactl change apply --host db-dev-01 --at now --item mongosh:major@mongosh3 --confirm db-dev-01
dbactl upgrade fcv --host db-dev-01 --confirm db-dev-01 [--version 9.0]
```

## 7. 감사·알림

- `upgrade_check`·`major_upgrade`·`mongodb_fcv` 생성과 결과는 기존 Job 감사 로그에 남는다.
- `major_upgrade`가 "DB복구 필요"(`restore: true`)로 끝나면 Slack 알림이 Critical(빨강)이다. 다른 실패는 기존 Job 실패 알림(Warning)과 같다.

## 8. 시험

| 수준 | 내용 |
|---|---|
| 단위 | 경로 규칙, 계획(동작·순서·막힘), 저장소 교체와 되돌리기, 사전 점검 판정 |
| e2e | 가짜 agent·가짜 패키지 관리자로 변경 → 단계 → 결과, 권한(prod admin), `db_backup` 단계(11.1), dba-agent 메이저 계획(11.2) |
| 실습(AL2023) | MySQL 8.4.13 → 9.7 → 26.10, MongoDB 8.3 → 9.0 → FCV 9.0, 실패 주입(없어진 옵션이 든 my.cnf) |

- 실습 시험은 rpmbuilder에 다음 메이저 rpm이 있는 것만 한다(mysql97, mysql2610, mongodb90). 도구·exporter의 다음 메이저 rpm은 아직 없으므로 실습 시험을 하지 않고 단위·e2e 시험(가짜 패키지 관리자)으로만 확인한다.

## 9. 1차에서 하지 않는 것

- 새 서버에 설치하고 DB복구해 전환하는 방식(큰 DB용): 2차에서도 기능으로 만들지 않고 절차로 둔다(11.3)
- ~~변경 전 수동 DB백업 기능 자체~~: 2차 구현(11.1)
- 복제·다중 멤버 replica set 순차 업그레이드: 이중화 연동(DESIGN 11.2 5번)으로 넘김(11.3)
- 데이터가 바뀐 뒤의 자동 되돌리기(DB복구로 대신)
- ~~dba-agent 메이저 교체(`dba-agent1` → `dba-agent2`)~~: 2차 구현(11.2)
- ~~PostgreSQL 엔진~~: v0.5.78 구현([postgresql.md](postgresql.md) 15장). MySQL·MongoDB와 달리 `MajorPaths`가 없고 같은 계열의 더 높은 메이저면 되며, 변경 전 DB백업이 필수다
- 변경 확인 화면에 최근 `upgrade_check` 결과 보이기, 인벤토리의 FCV 보고

## 10. 코드 위치

| 부분 | 위치 |
|---|---|
| 경로·저장소 규칙 | `internal/catalog/major.go` (`MajorPaths`, `RepoForVersion`, `CheckMajorPath`, `RepoOfInstalled`) |
| 저장소 교체, 풀어 보기 | `internal/agent/pkgmgr/major.go` (`SwitchRepo`, `Extract`) |
| 공통 점검·도구 교체 | `internal/agent/major/` (`Handler`: `upgrade_check`·`major_upgrade`, `Replace`: 설정 보관 → 제거 → 저장소 교체 → 설치 → 설정 복원) |
| 엔진 | `internal/agent/engine/mysql/major.go`, `internal/agent/engine/mongodb/major.go` (`mongodb_fcv` 포함) |
| 계획·화면 | `internal/controller/change/plan.go` (`major` 동작, `MajorRepos`, `MajorMinLeft`), 서버 수정·확인·상세, 실행이력의 점검 결과 표 |
| dbactl | `dbactl upgrade check`, `dbactl upgrade fcv`, `change --db-backup` |
| 변경 전 DB백업 (2차) | `internal/controller/server/change_handlers.go` (`dbBackupSteps`, `withBackupPolicy`, 메모는 `createChange`) |
| dba-agent 메이저 (2차) | `internal/agent/pkgjobs/agentupdate.go` (`repo` 매개변수, 저장소 교체·마무리), `internal/agent/pkgmgr/major.go` (`SettleSwitch`), `internal/controller/change/plan.go` (dba-agent `major` → `agent_update`), `internal/catalog/major.go` (dba-agent 0.x·1.x → `dba-agent1`) |

### 10.1 실습 결과 (2026-12-17, `lab.sh up` + `lab.sh majors`)

rpmbuilder 빌드 mysql-9.7.4.1-8, mysql-26.10.0.1-6, mongodb-9.0.8-3을 실습 저장소에 넣고 시험했다.

| 시험 | 결과 |
|---|---|
| 실패 주입: db-stg-01 my.cnf에 `mysql_native_password = ON`(8.4에서는 유효, 9.0에서 없어짐) | `upgrade_check`가 `config` BLOCK("unknown variable 'mysql_native_password=ON'"). 변경으로 건 `major_upgrade`는 PRECHECK에서 멈춤. 패키지·저장소·서버 그대로 |
| MySQL 8.4.13 → 9.7.4.1 (db-stg-01) | 약 5분(시작 후 데이터 사전·시스템 표 업그레이드 2분 40초). 시험 표 체크섬 같음, `my.cnf` 유지·`my.cnf.rpmnew`, 저장소는 `mysql97.repo`만, 오류 로그 `[ERROR]` 0, mysqld_exporter 동작, 업그레이드 뒤 DB백업 성공. 검사기 경고 19건(기본값 바뀐 변수) |
| MySQL 9.7.4.1 → 26.10.0.1 | 성공. 체크섬 같음, 오류 0, DB백업 성공. 검사기 경고 2건 |
| MongoDB 8.3.16 → 9.0.8 (db-dev-01) | 처음엔 `tool_compat` BLOCK: 실습에 MongoDB 9.0의 pkg_compat 규칙이 없었다(`dbactl compat set mongodb 9.0 ...`로 추가). 그 뒤 성공. 문서 5건 그대로, PRIMARY, FCV 8.3 유지, `mongod.conf.rpmnew` |
| `mongodb_fcv` | 확인 없이 428, 확인하고 8.3 → 9.0 성공, 다시 하면 PRECHECK "already 9.0". 업그레이드 뒤 DB백업 성공 |

실습에서 찾아 고친 것:

- 업그레이드 검사기에 4자리 버전(`9.7.4.1`)을 넘기면 거부한다: `MAJOR.MINOR.PATCH`로 자른다.
- 검사기 JSON의 목록 키는 `checksPerformed`다(`checks`가 아니다).
- agent unit에는 HOME이 없어 Shell이 비밀번호 저장소를 쓰려다 경고한다: `--credential-store-helper=<disabled>`.
- AL2023 dnf에는 `download` 명령이 없다(dnf-plugins-core 없음): `dnf install --downloadonly --downloaddir`로 받는다.
- rpm 안의 `/usr/local/bin` 심볼릭 링크는 상위 디렉터리 항목이 없어 cpio가 만들지 못한다: `rpm -qlp`로 디렉터리를 먼저 만든다.
- 서버 수정에서 메이저를 고르면 버전 칸 첫 항목이 지금 저장소의 최신을 보여 주던 것을 "저장소 최신"으로.

## 11. 2차 (v0.5.75)

### 11.1 변경 전 수동 DB백업

- 변경 요청의 `db_backup`을 켜면, 엔진 **업데이트**(`update`)나 **메이저 업그레이드**(`major`) 단계마다 바로 앞에 `backup` Job 단계("변경 전 DB백업")를 넣는다. 엔진 하나에 한 번만 받는다. 순서는 파일백업 → DB백업 → 엔진 단계다.
- 백업은 수동(`kind: manual`)이라 지울 때까지 보관한다. 메모는 `<변경 ID>: 변경 전 DB백업`이다.
- 방식(logical·physical)과 저장 위치(S3·local·both, 저장소, 로컬 경로)는 그 엔진의 **백업 정책**을 따른다. 정책이 없으면 수동 백업 기본값이다. 저장 위치 검사(`prepareStorageParams`)도 일반 수동 백업과 같다.
- DB백업 단계가 실패하면 뒤 단계는 모두 취소된다(변경의 일반 규칙). 엔진은 건드리지 않는다.
- 엔진 단계가 없는 변경(도구·exporter만)에서 켜면 계획이 막힌다: "변경 전 DB백업은 엔진 업그레이드·메이저 업그레이드가 있는 변경에만 씁니다".
- 권한은 그 단계의 `backup` Job 규칙을 따르고, 변경 전체의 권한은 단계 중 가장 높은 것이다.
- 데이터가 크면(3TB 등) 백업이 유지보수 시간을 다 쓸 수 있다. 큰 DB는 변경 전에 따로 DB백업을 받고 `db_backup`은 끄는 편이 낫다. 단계의 남은 시간 요건(`MinLeftMinutes`)은 엔진 단계에만 있다.

### 11.2 dba-agent 메이저 교체

- 서버 수정의 dba-agent 줄에 `메이저 업그레이드`가 생긴다(Linux만). `--item dba-agent:major@dba-agent2`. 저장소 규칙은 도구와 같다(끝 숫자가 더 큰 같은 계열 저장소). dba-agent 0.x·1.x는 `dba-agent1`에서 온 것으로 본다.
- `major_upgrade`(패키지를 지우고 설치)를 쓰지 않는다. agent가 자기 자신을 지우면 Job이 중간에 끊기기 때문이다. 대신 **`agent_update`에 `repo`**를 넘긴다.
  1. 체크포인트에 원래·새 저장소를 남긴다.
  2. `SwitchRepo(dba-agent1, dba-agent2)`: 원래 저장소 파일은 `dba-agent1.repo.major`로 비켜 둔다.
  3. 새 저장소에서 `dnf install`을 transient unit으로 돌린다(일반 업데이트와 같음). 패키지가 바뀌면 agent가 재시작된다.
  4. 새 agent가 Job을 이어받아 설치된 판과 실행 중인 판을 확인하고, 맞으면 비켜 둔 원래 저장소 파일을 지운다(`SettleSwitch keep`).
- 되돌리기: dnf가 실패하거나, 새 agent가 이어받았는데 설치된 판이 원래 판 그대로면 원래 저장소 파일을 되돌리고 새 파일을 지운다(`SettleSwitch put-back`). 새 판이 설치됐지만 agent가 뜨지 않는 경우는 자동으로 못 돌린다(운영자 매뉴얼 12장).
- 메이저 교체 뒤의 업데이트·인벤토리 최신 판은 설치된 메이저의 저장소(`dba-agent2`)를 본다.
- `POST /v1/jobs`로 `repo`가 든 `agent_update`를 만들면 400이다. 다른 메이저처럼 서버 한 대씩 변경의 단계로만 건다.
- Windows agent(zip 배포, `windows/dba-agent1/`)는 메이저 교체가 없다.
- 컨트롤 서버와 새 메이저 agent의 API 호환은 배포 판 관리의 문제로 보고 여기서 검사하지 않는다. 새 메이저를 내기 전에 컨트롤 서버를 먼저 올린다.

### 11.3 기능으로 만들지 않는 것

| 항목 | 결정 |
|---|---|
| 새 서버에 설치하고 DB복구해 전환 | 기능으로 만들지 않고 절차로 둔다. 새 서버에 새 메이저를 설치(변경 `install`)하고, 원본 DB백업을 새 서버로 DB복구(new-host, 같은 메이저만이므로 logical DB백업)한 뒤, 복제로 따라잡게 하고 응용 접속을 옮긴다. 복제로 따라잡기와 전환은 이중화 연동(DESIGN 11.2 5번)에서 다룬다 |
| 복제·다중 멤버 replica set 순차 업그레이드 | 이중화 연동(5번)으로 넘긴다. 복제본부터 한 대씩 올리고 마지막에 전환하는 순서는 토폴로지를 알아야 하기 때문이다. **MySQL 원본·replica 한 쌍은 v0.5.81에서 구현**([ha.md](ha.md) 7.5, `dbactl replica upgrade`). **MongoDB replica set은 v0.5.82**(7.6, `--engine mongodb`) |

### 11.4 시험

| 수준 | 내용 | 결과 |
|---|---|---|
| 단위 | `pkgjobs` `TestAgentUpdateMajor`: 점검(다른 계열·없는 저장소·판), 메이저 교체 뒤 새 agent에서 이어받아 원래 저장소 정리, dnf 실패 시 저장소 되돌림, 아무것도 설치되지 않은 채 이어받으면 되돌림, 일반 업데이트는 저장소를 바꾸지 않음 | 통과 |
| 단위 | `pkgmgr` `TestSettleSwitch`: 되돌림·정리 파일, 두 번 해도 됨, 잘못된 저장소 ID | 통과 |
| 단위 | `change` `TestPrograms`: dba-agent 줄에 `major` | 통과 |
| e2e | `TestMajorUpgrade`: `db_backup` 단계(순서·매개변수·메모), 엔진 단계 없는 변경 막힘, dba-agent 메이저 계획, `repo`가 든 `agent_update` 직접 생성 400 | 통과 |

- 실습: `dba-agent2` 빌드가 rpmbuilder에 없어 dba-agent 메이저 교체는 실습하지 않았다. 변경 전 DB백업은 기존 수동 DB백업 Job을 그대로 쓴다.

# 파일백업 재설계 (설정 이력 → conf 백업 → 파일백업)

- 상태: v0.2 결정 확정 (2026-12-15). 15장: D1은 **기본 꺼짐**으로 정했고, 나머지는 제안을 채택했다. **1단계 구현됨 (2026-12-16, DESIGN v0.5.29). 2단계 구현됨 (2026-12-16, DESIGN v0.5.31). 파일별 정책 구현됨 (2026-12-16, DESIGN v0.5.32, 5.5).** 구현과 다른 점은 14.1~14.3. 메뉴 이름은 **파일백업**이다(10.1).
- 용어: 기능 이름을 **파일백업**으로 정했다(2026-12-16, D9). 옛 이름 "conf 백업"은 화면·문서·dbactl 도움말에서 모두 바꿨고, 코드 식별자·dbactl 명령(`dbactl conf ...`)·API 경로(`/v1/conf/*`, `/v1/conf-policies`)·Job 이름(`conf_backup`)·지표(`dba_config_*`)는 그대로 둔다. 이 문서의 파일 이름도 그대로다(링크 유지).
- 관련: DESIGN 8.2(엔진 설정 파일 이력, M6), [backup-redesign.md](backup-redesign.md)(DB백업 종류·서버별 설정·저장 위치를 같은 틀로 맞춘다), [webui.md](webui.md) 6.5, [server-edit.md](server-edit.md)(change), [package-view.md](package-view.md)

## 1. 지금 문제

| 지금 | 불편 |
|---|---|
| 대상은 `my.cnf`·`mongod.conf` 두 파일뿐이다 | exporter, datadog-agent, dba-agent처럼 서버에 깔린 다른 프로그램의 설정은 바뀌어도 모르고, 되찾을 사본이 없다 |
| 설정이 없다. 엔진을 관리하는 서버라면 늘 켜져 있고, 주기는 agent.yaml `config_every`, 보존은 400일로 고정이다 | 서버마다 다르게 켜고 끌 수 없다. 화면에서는 볼 수도 바꿀 수도 없다 |
| 사람이 "지금 이 상태를 남겨 둔다"는 사본을 만들 수 없다 | 작업 전 설정을 따로 표시해 둘 방법이 없다. 400일이 지나면 그 사본도 지워진다 |
| 저장 위치는 S3 버킷 하나뿐이고, 버킷이 없는 agent는 아무것도 남기지 않는다 | DB백업 재설계(8장)에서 로컬 위치를 허용했는데, 파일백업만 S3가 꼭 필요하다 |
| 기록은 S3 목록에만 있다 | 로컬 사본은 controller가 목록을 볼 수 없다. 서버 여러 대를 걸러 보거나 개수를 셀 수 없다 |
| 되돌리기가 없다(2차 `config_apply`) | 사본을 보고 사람이 손으로 고쳐야 한다 |

## 2. 바꾸는 것 한눈에

| 항목 | 지금 | 바뀐 뒤 |
|---|---|---|
| 이름 | 설정 이력 | **파일백업** (메뉴, 화면 제목, 문서) |
| 대상 | 엔진 설정 파일 2개 | **서버에 설치된 모든 프로그램의 conf 파일**(카탈로그, 3장) + 서버별 추가 경로 |
| 종류 | 변경 사본 하나뿐 | **자동**(변경 감지, 보존 적용) / **수동**(사람이 남김, 보존 없음) |
| 설정 | 없음(늘 켜짐, agent.yaml) | **서버마다 파일백업 정책 하나**: 켜기, 대상, 주기, 위치, 보존, 알림 |
| 저장 위치 | S3 하나 | DB백업과 같이 **로컬 / S3(이름 붙인 저장소) / 로컬 + S3** |
| 기록 | S3 목록 | 메타DB `conf_copies` (위치와 상관없이 controller가 안다) |
| 보존 | 400일 고정 | 정책의 기간 + **파일마다 최소 개수** |
| 되돌리기 | 없음 | **파일 복원** Job (4단계, 13장) |
| 화면 | 이력 표 + diff | **전체 · 자동 · 수동** 버튼(DB백업과 같은 모양), 정책은 백업정책 메뉴의 `파일백업`, 서버 상세 카드, 일괄 적용 |

바꾸지 않는 것: 옵션 단위 diff, 비밀 가리기 원칙(가린 뒤 저장·비교), Job 귀속(그 Job이 바꾼 파일은 Job id로 남김), controller가 멈춰도 agent가 계속 남기는 것, 지표·알림 이름(`dba_config_*`, `DBAConfigCheckStale`). 대시보드와 알림 규칙을 고치지 않기 위해서다.

## 3. 대상 파일

### 3.1 카탈로그

대상은 controller가 정하지 않고 **공용 `internal/catalog`의 conf 목록**에 둔다(새 `catalog.ConfFiles`). agent는 인벤토리에서 **설치된 패키지**를 보고, 그 패키지의 파일만 본다. 패키지를 새로 깔면 다음 확인에서 `initial`로 첫 사본을 남기고, 지우면 `deleted`로 남긴다.

| 패키지 | 파일 | 형식 | 가리는 값 |
|---|---|---|---|
| mysql | `/etc/mysql/my.cnf` | ini | 이름에 `password` (지금 그대로) |
| mongodb | `/etc/mongodb/mongod.conf` | yaml | 점 경로 마지막 키에 `password` (지금 그대로) |
| mysqld-exporter | `/etc/mysqld-exporter/my.cnf` | ini | `password` |
| mysqld-exporter | `/etc/mysqld-exporter/mysqld-exporter.env` | env | 기본 규칙 |
| mongodb-exporter | `/etc/mongodb-exporter/mongodb-exporter.env` | env | `MONGODB_URI`의 userinfo 비밀번호(`mongodb://exporter:***@...`) |
| node-exporter | `/etc/node-exporter/node-exporter.env` | env | 기본 규칙 |
| datadog-agent | `/etc/datadog-agent/datadog.yaml`, `/etc/datadog-agent/conf.d/**/*.yaml` | yaml | `api_key`, `app_key`, `password`, `pass`, `token` |
| dba-agent | `/etc/dba-agent/agent.yaml` | yaml | `bootstrap_token` |
| prometheus (모니터링 서버) | `/etc/prometheus/prometheus.yml`, `/etc/prometheus/prometheus.env`, `/etc/prometheus/rules/*.yml` | yaml·env | `password`, `bearer_token`, `credentials` |
| alertmanager (모니터링 서버) | `/etc/alertmanager/alertmanager.yml`, `/etc/alertmanager/alertmanager.env` | yaml·env | `api_url`, `password`, `token`, `*_key` |
| grafana (모니터링 서버) | `/etc/grafana/grafana.ini`, `/etc/grafana/provisioning/**/*.yml` | ini·yaml | `password`, `secret_key`, `client_secret` |

- 경로는 rpmbuilder spec의 `%config` 파일(`conf_dir` = `/etc/<제품>`)과 이 저장소 `deploy/monitoring`의 배치를 기준으로 했다(2026-12-15 확인). datadog.yaml은 패키지에 없고 사람이 만든다(spec 주석).
- alertmanager는 지금 `catalog.TrackedPackages`에 없다. 2단계에서 인벤토리 보고 대상에 더한다.
- Grafana 대시보드 JSON(`/etc/grafana/dashboards/`)은 이 저장소에서 배포하므로 대상이 아니다.
- 시스템 설정 파일이 **없는** 프로그램은 대상이 아니다.
  - percona-xtrabackup: `my.cnf`의 `[xtrabackup]` 섹션을 읽으므로 mysql 대상에 포함된다.
  - mysql-shell·mongosh(사용자 홈의 `~/.mysqlsh`, `~/.mongoshrc.js`), mongodb-tools, mysqltop·mongodbtop: 서버 전체 설정 파일이 없다. 필요하면 추가 경로(3.2)로 넣는다.
- **절대 대상이 아닌 것**: `/etc/dba-agent/secrets/*`, mongodb keyFile, TLS 개인 키(`*.key`, `*.pem`), vault 파일, 비밀 값만 담은 파일(`/etc/alertmanager/*.url`의 Slack webhook, `/etc/prometheus/dba-sd.token`). 추가 경로로도 넣을 수 없다(agent가 거부한다).
- glob(`conf.d/**/*.yaml`)은 파일마다 따로 사본을 남긴다. 한 패키지에 파일은 최대 200개, 파일 하나는 1MiB까지 본다(지금 `maxSize`). 넘으면 건너뛰고 경고 칩을 남긴다.

### 3.2 서버별 추가 경로

- 정책에 경로를 더 넣을 수 있다. 예: `/etc/my.cnf.d/*.cnf`, `/etc/systemd/system/mysqld.service.d/*.conf`, `/etc/logrotate.d/mysql`.
- `/etc/` 아래 일반 파일만 받는다. 3.1의 금지 목록과 symlink는 거부한다.
- 형식은 확장자로 정한다(`.cnf`·`.ini` → ini, `.yaml`·`.yml` → yaml, `.env`·`/etc/sysconfig/*` → env, 그 밖은 text). text 형식은 옵션 단위 diff 없이 **줄 단위 diff만** 보여 준다.
- 가리는 키는 형식별 기본 규칙(이름에 `password`·`secret`·`token`·`api_key`가 들어간 키)을 쓰고, 정책에서 키를 더 넣을 수 있다. text 형식은 키를 알 수 없으므로 **가리지 않는다는 경고**를 저장 전에 보여 준다.

### 3.3 형식별 파서 (`internal/configfile`)

| 형식 | 옵션 키 | 지금 |
|---|---|---|
| ini | `[섹션] 키` | 있음 (my.cnf) |
| yaml | 점 경로 | 있음 (mongod.conf) |
| env | 변수 이름. 값이 URI면 userinfo만 가림 | 새로 |
| text | 없음 (줄 단위 diff만) | 새로 |

agent와 controller가 같은 파서를 쓰는 원칙은 그대로다.

## 4. 파일백업 종류

### 4.1 자동 파일백업

- 정책이 켜진 서버에서 agent가 주기(기본 5분)마다 대상 파일의 sha256(가린 뒤)을 비교하고, 바뀐 파일만 사본을 남긴다. 지금 configwatch 동작 그대로다.
- 바뀐 것은 `initial`·`modified`·`created`·`deleted`로 나눈다. 누가 바꿨는지는 Job id 또는 `hand`(수동 변경)로 남긴다.
- Job 귀속을 넓힌다. 엔진 Job(install·update·restore·restore_test)뿐 아니라 **패키지를 건드리는 모든 Job**(exporter_install·exporter_update, tool_update, datadog 설치, agent_update, change의 단계)이 끝날 때 그 패키지의 파일을 한 번 더 비교한다.
- 보존(9장)이 적용된다.
- 하루 1회 확인 기록(`current.json`)도 지금처럼 남긴다.

### 4.2 수동 파일백업

- 사람이 웹(`지금 파일백업`) 또는 dbactl(`conf backup`)로 만든다. 설정을 손으로 고치기 전, 이관 전처럼 지금 상태를 남겨 둘 때 쓴다.
- 서버의 **대상 파일 전부**를 한 번에 사본으로 남기고, 하나의 수동 파일백업 ID(`cb-<ts>-<host>`)로 묶는다. 파일을 골라 일부만 남길 수도 있다.
- 메모는 필수다. **보존이 없다.** 사람이 지울 때까지 남는다. 정책이 꺼진 서버에서도 만들 수 있다(위치는 정책이 있으면 정책의 위치, 없으면 S3 `default`).
- 내용이 직전 자동 사본과 같으면 새 객체를 올리지 않고 그 사본을 가리킨다(같은 sha256). 그 사본은 수동 파일백업이 남아 있는 동안 지워지지 않는다.
- server-edit의 change 요약에 `변경 전 파일백업` 체크를 둔다(기본 체크). change의 첫 단계가 수동 파일백업이 되고, 메모는 change ID와 내용으로 채운다. DB백업의 `변경 전 수동 DB백업 받기`와 같은 자리다.
- 삭제: dev·stg operator, prod admin. 감사 로그 `conf.backup.delete`.

### 4.3 DB백업과 연결

- DB백업 manifest의 `config_sha256`·`config_key`는 그대로 둔다(엔진 설정 파일). 여기에 **그 시점의 파일 묶음 키**(`conf_set`, 서버의 대상 파일별 최신 사본 목록)를 더한다.
- 그래서 DB백업 하나에서 그때의 my.cnf뿐 아니라 exporter·datadog 설정까지 볼 수 있다. DB백업이 보존 중이면 그 묶음이 가리키는 사본도 지우지 않는다(지금 규칙을 넓힘).
- 파일백업 정책이 **꺼진 서버**도 DB백업을 받을 때 agent가 그 엔진의 conf 파일(엔진과 그 exporter)만 그 자리에서 사본을 남겨 `conf_set`을 채운다(`kind=backup`). 이 사본의 보존은 DB백업을 따라간다. 그래야 기본이 꺼짐이어도 "그 DB백업을 뜰 때의 설정"을 찾을 수 있다(DESIGN 8.2의 목적).

## 5. 서버별 파일백업 정책

### 5.1 항목

| 항목 | 기본값 | 설명 |
|---|---|---|
| 파일백업 | **꺼짐** (15장 D1) | 켜야 자동 파일백업이 돈다. 끄면 멈추고, 이미 남긴 사본은 보존 규칙대로 남는다. 꺼져 있어도 수동 파일백업과 DB백업 때의 사본(4.3)은 남는다 |
| 대상 | 설치된 패키지 전부 | 패키지별로 끌 수 있다. 새로 설치한 패키지는 자동으로 들어간다 |
| 추가 경로 | 없음 | 3.2 |
| 추가로 가릴 키 | 없음 | 형식별 기본 규칙에 더한다 |
| 확인 주기 | 5분 | 1~60분. agent.yaml `config_every`를 대신한다 |
| 위치 | S3 `default` | 로컬 / S3 / 로컬 + S3 (8장) |
| 로컬 경로 | `/backup/conf` | |
| 보존 (자동) | 400일, 파일마다 최소 10개 | 9장 |
| 알림 | 수동 변경: prod warning, 그 밖 info | 끄기 / info / warning. Job 변경은 감사 로그만 |

- 키는 `hostname` 하나다. 백업정책은 `(hostname, engine)`이지만, 파일백업은 서버의 모든 프로그램을 덮으므로 서버 단위로 둔다.
- 처음 값은 controller 설정 `conf_backup.defaults.<env>`(틀)에서 온다. 화면에서는 틀을 바꾸지 않는다(DB백업과 같다).

### 5.2 어디서 바꾸나

- **서버 상세의 파일백업 카드** → `설정`. 카드에는 켜짐 여부, 대상 파일 수, 위치, 마지막 확인, 마지막 변경(누가), 사용 공간을 보인다.
- **백업정책 메뉴의 `파일백업` 버튼**(2026-12-16, 처음엔 파일백업 화면의 `정책` 탭이었다): 모든 서버를 표 하나로 보인다(켜짐, 대상 수, 주기, 위치, 보존, 알림). 여러 대를 골라 `일괄 적용`할 수 있다. 한 서버의 설정을 복사하거나 바꿀 항목만 고르고, 적용 전에 서버별 차이를 보여 준다. 추가 경로는 일괄 적용에서 빼거나(기본) 덧붙이기를 고른다.
- dbactl: `conf policy show|set|copy <host>`.

### 5.3 권한

- 정책 바꾸기: 그 env의 operator. prod에서 **끄기**나 대상 줄이기는 admin + 서버 이름 입력.
- 조회(이력·내용·diff): viewer 이상. 가린 내용만 보이므로 비밀 조회 권한은 필요 없다.

### 5.4 agent에 전달

- 백업정책처럼 agent가 controller에서 받아 `/var/lib/dba-agent/conf-policy.json`에 둔다. controller가 멈춰도 마지막 정책으로 계속 돈다.
- 정책 파일이 없는 agent(새로 등록해 controller에서 아직 받지 못함)는 **꺼짐**으로 본다. 이 기능 이전의 agent는 새 버전으로 바뀔 때까지 지금 동작(엔진 파일 두 개, S3, 5분)을 그대로 한다. 기존 서버는 이전 때 켜짐 정책을 받는다(14장).

### 5.5 파일별 정책

서버 정책 안에서 **파일마다** 따로 정한다(2026-12-16, D10). 규칙이 없는 파일은 서버 정책을 그대로 따른다.

| 항목 | 기본 | 설명 |
|---|---|---|
| 백업 (체크) | 켬 | 끄면 그 파일은 **자동·수동 파일백업 모두에서 빠진다**(DB백업의 파일 묶음도). 다시 켜면 다음 확인 때 `initial`부터 다시 남긴다. 이미 남긴 사본은 보존 규칙대로 지워진다 |
| 직접 수정 알림 | 서버 설정 | 끄기 / info / warning |
| 보존 일수 | 서버 설정 | 1~3650 |
| 파일마다 최소 개수 | 서버 설정 | 1~1000 |

- **규칙은 절대 경로로 묶는다**(`conf_policies.file_rules`, JSON 배열 `{path, off, notify, keep_days, keep_min}`). 바꾸는 것이 없는 규칙은 저장하지 않는다. 서버당 500개까지.
- **후보 파일 목록은 agent가 보고한다.** 인벤토리 `conf_files`에 관리하는 엔진의 파일, 설치된 패키지의 카탈로그 파일(glob은 펼침), 추가 경로를 담는다. 정책이 끈 파일도, 아직 사본이 없는 파일도 들어가고, 디스크에 없는 카탈로그 경로는 `missing`이다. 그래서 정책이 꺼진 서버에서도 미리 파일을 고를 수 있다.
- 패키지 끄기(`off`)는 그대로 둔다. glob처럼 나중에 생기는 파일까지 한꺼번에 빼는 데 쓴다. 패키지를 뺀 파일은 파일별 화면에서 체크를 바꿀 수 없다.
- 권한: operator. **prod에서 파일을 빼는 것**(새로 끄는 것)은 admin이다(5.3과 같다). 알림·보존만 바꾸거나 다시 켜는 것은 operator다.
- 일괄 적용(`POST /v1/conf-policies/apply`)의 `files` 항목으로 여러 서버에 같은 규칙을 넣을 수 있다. `dbactl conf policy apply --from`은 파일 규칙도 복사한다(경로가 같으면 같은 파일이다).
- 화면: 백업정책 메뉴 `파일백업` 버튼의 서버 행 `파일별…` → `/policies?tab=file&edit=<host>`. 서버 상세 파일백업 카드에도 `파일별 설정` 링크와 "백업 N / M개"가 있다.
- dbactl: `dbactl conf policy file <host> <path> [--off|--on] [--notify L] [--keep-days N] [--keep-min N] [--reset]`. `dbactl conf files --host`에 `RULE` 열이 있다.

## 6. 저장 형식

### 6.1 S3

```
backups/<env>/<host>/conf/<package>/<file-id>/history/<ts>-<sha8>.json
backups/<env>/<host>/conf/<package>/<file-id>/current.json
```

- `<file-id>`는 절대 경로의 `/`를 `%2F`로 바꾼 것이다(`etc%2Fmysql%2Fmy.cnf`). 같은 파일 이름(`my.cnf`가 mysql과 mysqld-exporter에 다 있음)이 겹치지 않는다.
- 추가 경로는 `<package>` 자리에 `_extra`를 쓴다.
- 객체 내용은 지금과 같고, 필드를 더한다: `package`, `format`, `kind`(auto·manual), `set_id`(수동 묶음).
- 지금 경로(`backups/<env>/<host>/<engine>/config/<file>/`)의 사본은 15장 D3.

### 6.2 로컬

- `<로컬 경로>/<package>/<file-id>/history/<ts>-<sha8>.json`, 파일 0600 root.
- "로컬 + S3"는 로컬에 쓰고 S3에도 올린다. 보존은 위치별로 따로다(9장).

### 6.3 메타DB 기록

agent가 사본을 남길 때마다 outbox로 controller에 보고하고(지금 `config-changes`를 넓힘), controller가 `conf_copies`에 기록한다. 화면과 dbactl은 S3 목록이 아닌 이 표를 읽는다. 내용은 그 위치에서 읽는다. S3는 controller가 읽고, 로컬은 agent에 요청한다(12장 `GET /v1/agents/{host}/conf/{copy}` 중계).

## 7. 변경 알림

- controller는 지금처럼 앞뒤 사본으로 옵션 단위 diff를 만들어 감사 로그 `config.changed`를 남긴다. 이름은 그대로 두고, `package`·`path`를 더한다.
- Slack은 정책의 알림 수준을 따른다. 한 서버에서 1분 안에 여러 파일이 바뀌면(패키지 설치 등) **한 메시지로 묶는다**.
- `initial`은 감사 로그만 남긴다(지금과 같다). 패키지를 새로 설치하면 initial이 한꺼번에 생기기 때문이다.

## 8. 저장 위치

- DB백업 재설계 8장의 위치 모델과 **S3 저장소(`storages`)를 그대로 쓴다**. 파일백업만의 저장소를 따로 두지 않는다.
- 로컬만 쓰는 서버에는 `파일 로컬만` 경고 칩을 붙인다. 서버 디스크를 잃으면 파일 사본도 잃는다.
- 로컬 사본은 그 서버에서만 복원할 수 있다. 다른 서버에서 내용을 보는 것은 된다(controller 중계).
- 버킷이 없는 agent도 로컬 위치로 파일백업을 남길 수 있다. 지금 "버킷이 없으면 남기지 않는다"는 규칙은 없어진다.

## 9. 보존

| 종류 | 규칙 |
|---|---|
| 자동 (S3) | 정책 기간(기본 400일)이 지난 사본을 지운다. 단 **파일마다 최근 N개**(기본 10)와 **가장 최근 사본**은 기간이 지나도 남긴다 |
| 자동 (로컬) | 파일마다 최근 N개(기본 10). 용량 상한(`local_max_mb`, 서버마다, 0=없음)을 넘으면 오래된 것부터 더 지운다. 파일마다 가장 최근 사본은 남긴다(14.7) |
| 수동 | 보존 없음. 사람이 지운다. 90일 넘으면 정리 후보(스토리지 화면) |
| 붙잡힘 | 수동 파일백업과 보존 중인 DB백업의 `conf_set`이 가리키는 사본은 지우지 않는다 |

- S3는 controller의 일일 보존 주기가 지우고(지금과 같음, 감사 로그 `retention.config`), 로컬은 agent가 확인할 때 스스로 지운다(보고 → `conf_copies.deleted_at`).
- 정책을 꺼도 바로 지우지 않는다. 기간이 지나면 지운다. 마지막 사본은 남긴다.
- `current.json`은 지우지 않고, 하루 1회 다시 쓴다(S3 Lifecycle 대비, 지금과 같음).

## 10. 화면

### 10.1 메뉴

- 상단 탭 이름: `파일백업`(2026-12-16: `conf 백업` → `파일` → `파일백업`). 기능 이름과 같다. URL `/config`는 바꾸지 않는다(공유된 링크 유지).
- DB백업 재설계의 메뉴(DB백업, DB복구, 스토리지, 일정)와 나란히 둔다.

### 10.2 파일백업 화면

- 위: `지금 파일백업`(서버 선택 → 파일 확인 → 메모).
- 위 버튼(2026-12-16, DB백업 화면과 같은 모양): `전체` · `자동` · `수동`. 정책은 백업정책 메뉴의 `파일백업` 버튼으로 옮겼다(5.2).
  - **전체**·**자동**: 감지 시각, 서버, 패키지, 파일, 변경(`initial`·`modified`·`created`·`deleted`), 누가(Job 링크 또는 `직접 수정`), 요약(`~ / + / -` 개수), sha, 위치.
  - **수동**: 파일백업 ID, 서버, 메모, 파일 수, 만든 사람, 나이(90일 넘으면 노랑), 위치. 여러 개 골라 `삭제`.
- 행을 누르면 오른쪽 비교 창이 열린다(지금과 같다): **옵션별** / **파일 diff** / **파일 전체**. 비교 대상은 직전 사본, 현재, 또는 고른 다른 사본(수동 묶음 포함).
- 왼쪽 필터: 서버, env, 패키지, 파일, 변경, 누가(Job·직접 수정), 종류, 위치, 기간.
- 서버 하나를 고르면 **파일 트리 보기**가 된다. 패키지 → 파일 → 사본 목록 순서이고, 파일마다 마지막 변경과 사본 수를 보인다.

### 10.3 서버 상세

- 파일백업 카드(5.2).
- 패키지 화면(package-view)의 패키지 행에 `conf` 링크를 단다. 누르면 그 패키지의 파일로 걸러진 파일백업 화면으로 간다.

### 10.4 DB백업 화면

- DB백업 행의 "설정 sha"(지금 my.cnf)를 **파일 묶음**으로 바꾼다. 누르면 그 시점의 파일 전체 목록을 보여 준다.

## 11. 감시

- 지표(이름 유지, 라벨 추가): `dba_config_last_check_timestamp_seconds`, `dba_config_last_change_timestamp_seconds` (라벨 `engine`은 두고 `package`·`path`를 더함). 새 지표: `dba_config_files{package}`(대상 파일 수), `dba_config_skipped_total{reason}`(크기·개수 초과, 읽기 실패).
- `DBAConfigCheckStale`은 그대로 쓴다. 정책이 켜진 서버에서 30분 넘게 확인하지 못하면 warning이다.
- 정책이 꺼진 서버는 서버 목록 기능 칩에 `파일백업 꺼짐`을 보인다.

## 12. 데이터·API

| 대상 | 바뀌는 것 |
|---|---|
| `conf_policies` (새) | `hostname`(키), `enabled`(기본 false), `packages_off`(끈 패키지), `extra_paths`, `extra_mask_keys`, `file_rules`(파일별 정책, 5.5), `interval`, `location`, `storage`, `local_path`, `keep_days`, `keep_min`, `local_keep`, `notify` |
| `conf_copies` (새) | `id`, `hostname`, `package`, `path`, `format`, `kind`(auto·manual), `set_id`, `change`, `job_id`, `sha256`, `size`, `detected_at`, `location`, `key`, `deleted_at` |
| `conf_sets` (새) | 수동 파일백업: `id`, `hostname`, `note`, `created_by`, `created_at`, `deleted_by`. DB백업의 `conf_set`도 같은 표(`kind=backup`, `backup_id`) |
| `backups` | manifest에 `conf_set` |
| API | `GET/PUT /v1/agents/{host}/conf-policy`, `POST /v1/conf-policies/apply`, `GET /v1/conf/copies?host=&package=&path=&kind=&since=`, `GET /v1/conf/show?copy=` 또는 `?host=&path=&at=`, `GET /v1/conf/diff?from=&to=[&unified=1]`, `POST /v1/conf/backups`(수동), `DELETE /v1/conf/backups/{id}`, `POST /v1/conf/restores`(13장). 지금 `/v1/config/history|show|diff`는 엔진 파일용 별칭으로 남긴다 |
| agent → controller | `POST /v1/agents/{id}/config-changes`에 `package`·`format`·`kind`·`set_id`·`location`. agent는 인벤토리에 정책 적용 상태와 대상 파일 목록을 보낸다 |
| Job | 새 `conf_backup`(수동, 파일 사본), `conf_read`(로컬 사본 읽기 중계, 기록 안 남김), `conf_restore`(13장) |
| agent | configwatch를 카탈로그·정책 기반으로 바꾼다(패키지별 파일, glob, 추가 경로, 형식별 가리기), 로컬 출력, 로컬 보존, 정책 파일 |
| dbactl | `conf history|show|diff`(지금 `config`는 별칭), `conf backup --host --note [--path]`, `conf backup delete`, `conf policy show|set|copy`, `conf restore` |

## 13. 파일 복원 (4단계)

DESIGN의 2차 `config_apply`를 파일 복원으로 당긴다. DB백업에 DB복구가 있듯이 파일백업에도 되돌리기를 둔다.

- 흐름: 사본 고르기 → 현재와 diff 확인 → 적용 방식 → 실행.
- **가린 값 다루기**: 사본에는 비밀이 `***`로 들어 있다. agent는 복원할 때 **지금 파일의 같은 키 값**을 넣는다. 지금 파일에 그 키가 없으면(비밀이 있는 옵션을 되살리는 경우) 복원을 거부하고 그 키를 보여 준다. text 형식은 가린 값이 없으므로 그대로 쓴다.
- 적용 방식: `파일만 쓰기` / `쓰고 서비스 재시작`(패키지의 unit, 예: `mysqld`, `mongod`, `mysqld_exporter`, `datadog-agent`). 엔진 재시작은 server-edit change로 돌려 **유지관리 시간 예약**을 고를 수 있게 한다.
- 쓰기 전에 지금 파일을 수동 파일백업으로 남긴다(메모 "복원 전: <copy id>"). 재시작 뒤 서비스가 뜨지 않으면 그 사본으로 되돌리고 다시 시작한다(롤백).
- 엔진 설정은 형식 검사를 먼저 한다. mysqld는 `mysqld --validate-config`, mongod는 YAML 파싱과 알려진 키 확인을 거친다. 실패하면 쓰지 않는다.
- 권한: operator, prod는 admin + 서버 이름 입력. 감사 로그 `conf.restore`. 복원 뒤 생긴 사본은 그 Job id로 남는다.
- 범위 밖: 다른 서버로 복원(복제), 여러 서버에 한 번에 복원.

## 14. 이전과 단계

0. **선행**: DB백업 재설계 2단계(`storages`)가 3단계 전에 있어야 한다. 패키지별 conf 경로는 확인했다(D2).
1. **1단계: 이름·정책·수동 파일백업** — 메뉴 이름(완료), 문서 용어 변경, `conf_policies`(기본 꺼짐), 정책 탭·서버 카드·일괄 적용, `conf_copies` 기록, 수동 파일백업과 삭제, 보존 규칙(기간 + 최소 개수), 정책이 꺼진 서버의 DB백업 때 엔진 파일 사본(4.3, 지금 manifest `config_key`가 비지 않게). 대상은 엔진 파일 두 개 그대로, 위치는 S3.
2. **2단계: 대상 확장** — `catalog.ConfFiles`, 패키지별 파일·glob, env·text 파서, 형식별 가리기, 추가 경로, Job 귀속 넓히기, Slack 묶기, DB백업 `conf_set`.
3. **3단계: 저장 위치** — 로컬 / 로컬 + S3, 로컬 보존, 로컬 사본 읽기 중계. (구현됨, 14.4)
4. **4단계: 파일 복원**. (구현됨, 14.5)

이전(1단계 배포 때)

- 서버마다 `conf_policies` 행을 만든다. **지금 설정 이력이 돌고 있는 서버(엔진을 관리하고 버킷이 있는 agent)는 켜짐으로 옮긴다.** 기본 꺼짐은 새 서버부터다. 이전 한 번으로 운영 중인 기록이 멈추지 않게 하려는 것이고, DB백업 재설계 D3과 같은 규칙이다. 그 밖의 서버는 꺼짐이다. 대상은 엔진 파일이다(2단계에서 넓어짐).
- agent.yaml `config_every` 값이 있으면 정책의 주기로 옮기고, 그 뒤로는 무시한다(경고 로그).
- 지금 S3 사본을 `conf_copies`에 적재한다(controller가 한 번 목록을 읽음). 경로 처리는 D3.

### 14.1 1단계 구현 메모 (설계와 다른 점)

- **수동 파일백업은 늘 새 객체를 쓴다.** 내용이 자동 사본과 같아도 그 객체를 다시 가리키지 않는다. 자동 사본의 보존과 엮이지 않게 하려는 것이다. 정책이 꺼진 서버의 DB백업 사본(`backup`)은 sha가 같으면 직전 `backup` 사본을 다시 쓴다.
- **S3 경로는 옛 경로 그대로**(`<engine>/config/<file>/history/`). 새 경로는 2단계에서 대상을 넓힐 때 쓴다. 수동·DB백업 사본은 `current.json`과 자동 감시 상태를 건드리지 않는다.
- **`conf_copies`에 옛 사본을 적재하지 않았다.** 1단계 배포 뒤 새로 생긴 사본만 행이 있다. 행이 없는 옛 사본은 보존에서 자동 사본으로 다룬다.
- **`config_every`는 지우지 않았다.** 0(기본)이면 정책 주기를 따르고, 값이 있으면 덮어쓴다(실험실·시험용). 옮기기·경고 로그는 하지 않는다.
- **"변경 전 파일백업" 체크박스**(설치·업데이트 Job과 엮기)는 미룬다.
- 자동 이력 탭은 지금처럼 서버·엔진을 골라 보는 화면이다(패키지 축은 2단계).
- Slack: 직접 수정(Job id 없음, `initial` 제외)만 보낸다. 수준은 정책 `notify`(기본: prod warning·그 밖 info, `off`·`info`·`warning`). Job 변경은 감사 로그만 남는다.
- 권한: 정책 바꾸기 operator, prod에서 끄기는 admin. 수동 파일백업 operator, 삭제는 dev·stg operator·prod admin.
- API: `GET /v1/agents/{id}/conf-policy`(agent), `GET·PUT /v1/conf-policies`, `POST /v1/conf-policies/apply`, `GET·POST /v1/conf/backups`, `GET·DELETE /v1/conf/backups/{id}`. `POST /v1/jobs`로 `conf_backup`을 만들 수 없다.

### 14.2 2단계 구현 메모 (설계와 다른 점)

- **파일 식별은 절대 경로다.** 상태·`conf_copies`·화면·API(`--path`, `?path=`) 모두 경로로 찾는다. 엔진 파일은 `--engine`으로도 찾는다.
- **엔진 파일(my.cnf·mongod.conf)은 옛 S3 경로를 그대로 쓴다**(`<engine>/config/<file>/`). 옛 사본·`current.json`·옛 감시 상태를 옮기지 않으려는 것이다. 그 밖의 파일은 `conf/<package>/<path의 /를 %2F로>/history/`이고, 추가 경로는 패키지 `_extra`다.
- **엔진 파일은 `password`만 가린다**(옛 sha가 그대로 이어지게). 카탈로그 항목은 자기 비밀 조각을 두고, 기본은 `password`·`secret`·`token`·`api_key`다. env 파일은 URI 안의 비밀번호도 가린다. **text 파일은 가리지 않고**, 옵션 비교 없이 줄 diff만 보여 준다(화면·`conf diff`에 안내).
- **추가 경로는 `/etc/` 아래만** 받는다. 비밀 디렉터리, `.key`·`.pem`·`.p12`, keyfile, vault, alertmanager의 `*.url`, `*.token`은 거부한다. 심볼릭 링크는 엔진 파일이 아니면 읽지 않는다. 서버당 200개·파일당 1 MiB까지.
- **정책 항목 셋을 더했다**: `off`(이 패키지는 빼기; prod에서 더하기는 admin), `extra_paths`, `extra_keys`(이 서버만 더 가릴 키 조각). 각 50개까지. `dbactl conf policy set --skip --extra-path --extra-key`(주면 통째로 바꾼다). `--from`은 다섯 항목과 `off`·`extra_keys`를 복사하고, 추가 경로는 `--with-paths`를 줄 때만 복사한다(서버마다 다른 경우가 많아서).
- **Job 귀속**: jobrunner가 모든 Job 앞뒤에 그 Job이 건드리는 패키지(엔진, exporter, tool, dba-agent)를 묶어 두고, 끝나면 그 패키지 파일을 한 번 더 비교해 Job id를 붙인다. change 단계별 귀속은 그 단계 Job으로 된다.
- **Slack 묶기**: 직접 수정은 서버별로 1분 모아 한 번 보낸다("N conf files changed by hand" + 파일 목록).
- **DB백업 `conf_set`**: manifest에 엔진과 그 exporter 패키지 파일의 사본 키를 남긴다. 정책이 켜져 있으면 지금 자동 사본을 가리키고, 꺼져 있으면 `backup` 사본을 새로 쓴다. 보존은 살아 있는 DB백업의 `conf_set`이 가리키는 사본을 지우지 않는다. `conf show --backup`은 경로로 찾는다.
- **파일 목록은 사본 기록으로 만든다.** agent가 감시 대상 목록을 따로 보고하지 않는다. 사본이 하나도 없는 파일은 목록에 없고, 엔진은 인벤토리에 있으면 사본이 없어도 보인다. 사라진 파일은 `deleted`로 한 번 기록한다.
- 위치는 아직 S3뿐이다(로컬은 3단계). "변경 전 파일백업" 체크박스는 여전히 미룬다.
- API: `GET /v1/conf/files?host=`, `conf history·show·diff`에 `path`. CLI: `dbactl conf files --host`, `--path`.

### 14.3 파일별 정책 구현 메모 (2026-12-16, DESIGN v0.5.32)

- 5.5대로 구현했다. 마이그레이션 0020(`conf_policies.file_rules`).
- 보존은 파일의 규칙이 있으면 그 파일의 버킷 경로(엔진 파일은 옛 경로, 그 밖은 `conf/<package>/<file id>/`)에 그 기간·개수를 쓴다.
- 알림은 Slack을 보낼지 고를 때 파일의 수준을 먼저 본다. 감사 로그 `config.changed`는 알림을 꺼도 남는다.
- 화면의 파일 칩(`전체`·`자동`)에는 agent가 보고한 파일도 나온다(사본이 아직 없으면 기록 없음).

### 14.4 3단계 구현 메모: 저장 위치 (2026-12-16, DESIGN v0.5.35)

- 정책 항목 넷을 더했다: `location`(`s3` 기본·`local`·`both`), `storage`(S3 이름 붙은 저장소, 비우면 기본 버킷; `local`이면 둘 수 없음), `local_path`(기본 `/backup/conf`), `local_keep`(파일마다 로컬에 남길 개수, 기본 10, 1~1000). 마이그레이션 0021(`conf_policies`·`conf_copies`에 위치 열, `conf_copies.local_copy`).
- **로컬 사본의 키는 S3 사본과 같다.** `<local_path>/backups/<env>/<host>/...` 아래에 같은 이름으로 남는다. `both`면 로컬에 먼저 쓰고 S3에도 쓴다.
- **로컬 사본 읽기 중계(`conf_read` Job)는 만들지 않았다.** agent는 한 번에 Job 하나만 돌기 때문에 읽기 Job이 긴 Job 뒤에 밀린다. 대신 **로컬에만 있는 사본은 agent가 변경 보고에 사본 내용(가린 것)을 함께 보내고**, controller가 `conf_copies.local_copy`에 두고 거기서 읽는다(화면·`conf show`·`diff`). S3 보존이 `both` 사본의 S3 쪽을 지울 때도 먼저 내용을 옮겨 둔다.
- **로컬 보존은 controller가 정하고 agent가 지운다.** 파일마다 `local_keep`개를 넘는 오래된 로컬 사본을 `conf_delete` Job(admin 권한 Job, controller만 만듦)으로 지운다. 수동·DB백업 사본은 24시간 유예, 살아 있는 DB백업이 가리키는 사본은 지우지 않는다. 끝나지 않은 `conf_delete`가 있으면 새로 만들지 않는다. agent는 자기 서버의 `/history/` 아래 `.json`만 지우고, 지금 파일을 설명하는 사본은 건너뛴다. 결과가 오면 controller가 `conf_copies`에 로컬 삭제를 기록한다.
- 수동 파일백업을 지울 때 S3 사본은 저장소별로 바로 지우고, 로컬 사본은 `conf_delete` Job을 만든다(응답 헤더 `X-Job-ID`, 감사 로그 `job_id`).
- **위치를 바꾸면 그 파일의 이력이 새 위치에서 다시 시작한다**(첫 사본). 예전 사본은 예전 위치에 남고 이력 표에 함께 보인다. `current.json`은 더 쓰지 않는다. "지금 사본"은 가장 최근 자동 사본이다.
- 버킷이 없는 agent도 정책이 `local`이면 사본을 남긴다.
- 화면: 정책 표의 `위치` 열("S3 기본 버킷", "로컬 /backup/conf (10개) + S3 archive"), 일괄 적용 폼의 저장 위치·S3 저장소·로컬 경로·로컬 보존(로컬만 고르면 서버를 잃으면 사본도 잃는다고 확인), 서버 카드와 이력 화면의 저장 위치. dbactl `conf policy set|apply --location --storage --local-path --local-keep`, `conf policy show`의 WHERE 열.

### 14.5 4단계 구현 메모: 파일 복원 (2026-12-16, DESIGN v0.5.35)

- API `POST /v1/conf/restores` `{hostname, key, restart, confirm}`. 권한은 13장대로 operator, prod는 admin + 서버 이름. 감사 로그 `conf.restore`(대상: 사본 키). `POST /v1/jobs`로 `conf_restore`를 만들 수 없고, 예약할 수 없다. dbactl `conf restore <host> --key <사본> [--restart] [--confirm] [--wait]`.
- controller는 사본을 읽어 **가린 내용 그대로 Job params에 싣는다**(sha256과 함께). agent는 sha를 다시 확인하고, 자기 서버의 감시 후보 파일(정책이 끈 파일 포함)만 쓴다. 다른 서버·다른 env의 사본, 삭제된 사본, "파일이 사라짐" 기록은 거부한다.
- **가린 값 채우기**(`configfile.Unmask`): ini는 섹션과 키, env는 변수(URI 비밀번호는 같은 변수의 n번째 URI), yaml은 경로로 지금 파일의 값을 찾는다. 같은 키가 여러 번이면 n번째, 모자라면 마지막 값. 지금 파일에 없으면 그 키 목록을 보여 주고 거부한다. 채운 결과를 지금 비밀 조각으로 다시 가려 사본과 같아야 쓴다(비밀 조각이 그사이 바뀌었으면 거부).
- **검사**: my.cnf는 `mysqld --defaults-file=<임시> --validate-config --user=mysql`(mysqld가 없으면 파싱만), 실패 메시지는 mysqld의 ERROR 줄만, mongod.conf는 YAML 파싱과 최상위 섹션(systemLog, storage, net, security 등 12개), 그 밖은 형식 파싱. 실패하면 쓰지 않는다.
- 쓰기 전에 지금 파일을 수동 파일백업 "복원 전: <사본 키>"로 남긴다(controller가 만든 세트에 agent가 사본을 넣음, 결과 `before`). 이미 사본과 같으면 아무것도 하지 않는다(`changed: false`). 사본을 남기기 전에 실패한 복원(검사 실패 등)과 이미 사본과 같아 아무것도 쓰지 않은 복원의 빈 세트는 보존 작업이 Job이 끝나고 1시간 뒤 지운다(감사 로그 `conf.backup.delete`, 실행자 `retention`). 변경 전 파일백업 단계가 실패해 비어 있는 세트도 같다(성공했는데 감시 파일이 없어 빈 세트는 변경 기록으로 남긴다).
- 쓰기는 같은 디렉터리의 임시 파일 → fsync → rename. 모드와 소유자를 지킨다(새 파일은 0640). 엔진 파일이 링크면 링크가 가리키는 파일을 쓴다.
- **재시작**: `restart`면 패키지의 unit(`mysqld.service`, `mongod.service`, exporter·datadog-agent의 unit)을 재시작하고 5초 동안 active인지 본다. 엔진은 인스턴스 잠금을 잡고 재시작한다. 뜨지 않으면 이전 파일로 되돌리고 다시 재시작한다(롤백). 결과 메시지에 롤백 여부를 남긴다. 재시작할 unit이 없는 패키지(dba-agent, 도구, prometheus 등)는 파일만 쓴다.
- **설계와 다른 점**: 13장은 엔진 재시작을 server-edit change(유지관리 시간 예약)로 돌리자고 했으나, 이번에는 복원 Job이 바로 재시작한다(즉시). 유지관리 시간에 하려면 "파일만 쓰기"로 복원하고 server-edit로 재시작하거나 그 시간에 복원한다. 복원 뒤 생긴 자동 사본은 그 Job id로 남는다(Job 귀속에 `conf_restore`를 더함).
- 화면: 파일백업 이력의 비교 영역 아래 `사본으로 복원…`(operator 이상, prod admin). 고른 두 사본 중 하나(최신과 비교 중이면 이전 사본이 기본), `파일만 쓰기` / `쓰고 <unit> 재시작`, prod는 서버 이름 입력. 고른 사본과 최신 사본을 비교하는 링크를 함께 보인다. 만들면 실행 화면으로 간다. 이력 표의 각 줄에도 `복원…` 버튼이 있다(최신 사본과 내용이 다른 사본만, 파일 삭제 줄 제외): 그 사본과 최신 사본을 비교하는 화면을 복원 양식을 펼친 채 연다(그 사본이 기본).

### 14.6 변경 전 파일백업 (2026-12-16, DESIGN v0.5.35)

- 서버 수정 확인 화면에 **`변경 전 파일백업`** 체크박스(기본 켬). 켜면 change의 1단계가 `conf_backup`이 되고 나머지 단계 번호가 하나씩 밀린다. 수동 파일백업의 메모는 "<change id>: <단계 요약>"(예: `c-…: node_exporter 설치 1.8.2`), 세트의 Job은 그 단계 Job이다.
- API `ChangeRequest.conf_backup`(기본 꺼짐: 롤아웃·옛 클라이언트는 그대로). dbactl `change plan|apply`는 기본으로 켜고 `--no-conf-backup`으로 끈다. 계획의 같은 dbactl 명령에는 꺼졌을 때 `--no-conf-backup`이 붙는다.
- 아직 conf 파일이 없는 서버(엔진 설치 전)는 사본 없이 성공한다. 파일이 있는데 저장소에 쓰지 못하면 단계가 실패하고 change가 멈춘다(체크를 끄고 다시 하면 된다).
- 1단계 때 미룬 "설치·업데이트 Job과 엮기"는 이것으로 대신한다. 롤아웃이 만드는 change에는 붙지 않는다.

### 14.7 로컬 용량 상한 (2026-12-23, DESIGN v0.5.42)

- **정책 항목 `local_max_mb`**: 파일백업 정책 항목. 서버마다 정하고, 0(기본)은 상한 없음이다.
- **세는 범위**: 정책의 지금 로컬 경로에 있는 이 서버의 사본 전체다. 수동 사본과 DB백업 사본도 센다. 위치를 바꾸기 전 예전 경로의 사본은 세지 않는다.
- **지우는 순서**
  - `local_keep` 규칙을 먼저 적용한다.
  - 그래도 상한을 넘으면 오래된 자동 사본부터 더 지운다. 파일이 달라도 시각 순서로 지운다.
- **지우지 않는 것**
  - 파일마다 가장 최근 자동 사본
  - 수동·DB백업 사본
  - 살아 있는 DB백업이나 수동 파일백업이 가리키는 사본
- **지우는 방법**: 다른 로컬 보존과 같은 `conf_delete` Job으로 지운다. 감사 `retention.config`에 상한 때문에 지운 수(`by_local_max_mb`)를 남긴다.
- **크기 기록**
  - agent가 사본을 쓸 때 그 크기를 보고한다(`ConfigChange.bytes`). 메타DB에는 `conf_copies.bytes`(0024)에 남는다.
  - 크기를 기록하기 전의 사본은 controller가 크기를 추정한다.
    - 가진 내용(`local_copy`)이 있으면 그 크기를 쓴다.
    - 없으면 같은 파일 사본의 평균 크기를 쓴다.
    - 그것도 없으면 서버 사본 전체의 평균 크기를 쓴다.
- **알림**: 지운 뒤에도 상한을 넘으면 보존 주기에서 서버마다 한 번 알린다. 다시 내려갈 때까지 반복하지 않는다.
- **화면과 dbactl**
  - 파일백업 정책 일괄 적용 폼에 `로컬 용량 상한 (서버마다 MB, 0=없음)`이 생겼다. 저장 위치를 고를 때 함께 정한다.
  - 정책 표의 위치 열은 `로컬 /backup/conf (10개, 최대 100MB)`처럼 보인다.
  - dbactl은 `conf policy set|apply --local-max-mb`를 쓴다.

## 15. 결정

2026-12-15 D1은 제안(켜짐)과 달리 **꺼짐**으로 정했다. 나머지는 제안을 채택했다.

| # | 질문 | 결정 |
|---|---|---|
| D1 | 새 서버의 파일백업 기본값 | **꺼짐.** DB백업·PITR과 같게, 필요한 서버에서 켠다. 기존에 돌던 서버는 이전 때 켜짐으로 옮긴다(14장). 꺼진 서버도 수동 파일백업과 DB백업 때의 엔진 파일 사본(4.3)은 남는다 |
| D2 | 패키지별 conf 경로 | rpmbuilder spec의 `%config` 파일과 `deploy/monitoring` 배치로 확인했다(3.1). alertmanager를 대상에 더하고, Slack webhook·SD 토큰 파일은 금지 목록에 넣었다 |
| D3 | 지금 S3 경로(`<engine>/config/<file>/`)의 사본 | **옮기지 않고 그대로 읽는다.** `conf_copies.key`에 옛 경로를 적고, 새 사본만 새 경로로 쓴다. 옛 사본은 보존 기간이 지나면 지금처럼 지워진다 |
| D4 | 수동 파일백업 삭제 권한 | 수동 DB백업과 같다(dev·stg operator, prod admin) |
| D5 | 추가 경로 범위 | `/etc/` 아래만 받는다. 데이터 경로·홈 디렉터리는 넣지 않는다 |
| D6 | 파일 복원(13장) | **1차 4단계에 넣는다.** 가린 값은 지금 파일 값으로 채우고, 못 채우면 거부한다. DESIGN 11.2의 2차 `config_apply`는 이것으로 대신한다 |
| D7 | 정책 단위 | **서버 하나에 정책 하나**(패키지별 끄기만) → 2026-12-16 서버 정책 안에 파일별 규칙을 더했다(D10, 5.5) |
| D8 | 옛 이름의 dbactl·API(`config ...`, `/v1/config/*`) | 별칭으로 남기고 도움말에 "conf로 바뀜"을 보인다. 없애는 시점은 정하지 않는다 |
| D9 | 기능 이름 (2026-12-16) | **파일백업.** 메뉴 이름도 "파일백업"이다(잠시 "파일"이었다). Job 없이 사람이 바꾼 것은 "손 수정" 대신 **직접 수정**이라 부른다. 코드 식별자·명령·API 경로는 그대로 둔다 |
| D10 | 파일별로 정하는 것 (2026-12-16) | **백업 켜기/끄기, 직접 수정 알림, 보존(기간·최소 개수).** 주기·위치·가릴 키는 서버 단위 그대로 |

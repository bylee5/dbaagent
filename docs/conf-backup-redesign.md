# 파일백업 재설계 (설정 이력 → conf 백업 → 파일백업)

- 상태: v0.2 결정 확정 (2026-12-15, 15장, D1은 **기본 꺼짐**). 1단계 DESIGN v0.5.29, 2단계 v0.5.31, 파일별 정책 v0.5.32, 3단계(저장 위치)·4단계(파일 복원)·변경 전 파일백업 v0.5.35, 로컬 용량 상한 v0.5.42. **본문은 지금 만든 대로 적는다.** 단계별 기록과 아직 없는 것은 14장.
- 용어: 기능 이름은 **파일백업**이다(D9). 과거 이름 "conf 백업"은 화면·문서·dbactl 도움말에서 바꿨고, 코드 식별자·dbactl 명령(`dbactl conf ...`)·API 경로(`/v1/conf/*`, `/v1/conf-policies`)·Job 이름(`conf_backup`)·지표(`dba_config_*`)는 그대로 둔다. 이 문서의 파일 이름도 그대로다(링크 유지).
- 관련: DESIGN 8.2(엔진 설정 파일 이력, M6), [backup-redesign.md](backup-redesign.md)(DB백업 종류·서버별 설정·저장 위치를 같은 틀로 맞춘다), [webui.md](webui.md) 6.5, [server-edit.md](server-edit.md)(change), [package-view.md](package-view.md)

## 1. 지금 문제

재설계(2026-12) 전 "설정 이력"의 문제와 바꾼 이유다. 모두 이 문서대로 바뀌었다.

- 대상이 `my.cnf`·`mongod.conf` 두 파일뿐이었다 → 설치된 패키지의 conf 파일 전부(3장).
- 설정이 없었다(늘 켜짐, agent.yaml `config_every`, 400일 고정) → 서버별 정책(5장).
- 사람이 "지금 상태"를 남길 수 없었다 → 수동 파일백업(4.2).
- S3 버킷 하나뿐이었고 기록이 S3 목록에만 있었다 → 로컬 위치(8장), 메타DB 기록(6.3).
- 되돌리기가 없었다 → 파일 복원(13장).

## 2. 바꾸는 것 한눈에

| 항목 | 이전 | 지금 |
|---|---|---|
| 이름 | 설정 이력 | **파일백업** (메뉴, 화면 제목, 문서) |
| 대상 | 엔진 설정 파일 2개 | **설치된 패키지의 conf 파일**(카탈로그, 3장) + 서버별 추가 경로 |
| 종류 | 변경 사본 하나뿐 | **자동**(변경 감지, 보존 적용) / **수동**(사람이 남김, 보존 없음) |
| 설정 | 없음(늘 켜짐, agent.yaml) | **서버마다 파일백업 정책 하나** + 파일별 규칙(5장) |
| 저장 위치 | S3 하나 | DB백업과 같이 **로컬 / S3(이름 붙인 저장소) / 로컬 + S3** |
| 기록 | S3 목록 | 메타DB `conf_copies` |
| 보존 | 400일 고정 | 정책의 기간 + **파일마다 최소 개수**, 로컬은 개수와 용량 상한 |
| 되돌리기 | 없음 | **파일 복원** Job (13장) |
| 화면 | 이력 표 + diff | 파일백업 화면 `전체 · 자동 · 수동`, 정책은 백업정책 메뉴의 `파일백업`, 서버 상세 카드 |

바꾸지 않은 것: 옵션 단위 diff, 비밀 가리기 원칙(가린 뒤 저장·비교), Job 귀속, controller가 멈춰도 agent가 계속 남기는 것, 지표·알림 이름(`dba_config_*`, `DBAConfigCheckStale`).

## 3. 대상 파일

### 3.1 카탈로그

대상은 **공용 `internal/catalog`의 `ConfFiles`**에 둔다. agent는 **설치된 패키지**(인벤토리)의 파일만 본다. 패키지를 새로 깔면 다음 확인에서 `initial`로 첫 사본을 남기고, 파일이 사라지면 `deleted`로 한 번 기록한다.

| 패키지 | 파일 | 형식 | 가리는 값 |
|---|---|---|---|
| mysql | `/etc/mysql/my.cnf` | ini | `password` |
| mongodb | `/etc/mongodb/mongod.conf` | yaml | `password` |
| mysqld-exporter | `/etc/mysqld-exporter/my.cnf` | ini | `password` |
| mysqld-exporter | `/etc/mysqld-exporter/mysqld-exporter.env` | env | 기본 규칙 |
| mongodb-exporter | `/etc/mongodb-exporter/mongodb-exporter.env` | env | 기본 규칙 + URI의 userinfo 비밀번호(`mongodb://exporter:***@...`) |
| node-exporter | `/etc/node-exporter/node-exporter.env` | env | 기본 규칙 |
| datadog-agent | `/etc/datadog-agent/datadog.yaml`, `/etc/datadog-agent/conf.d/**/*.yaml` | yaml | `api_key`, `app_key`, `password`, `pass`, `token` |
| amazon-cloudwatch-agent | `/etc/cwagent/config.json` | text | 기본 |
| dba-agent | `/etc/dba-agent/agent.yaml` | yaml | `bootstrap_token`, `password`, `secret` |
| prometheus (모니터링 서버) | `/etc/prometheus/prometheus.yml`, `/etc/prometheus/prometheus.env`, `/etc/prometheus/rules/*.yml` | yaml·env | `password`, `bearer_token`, `credentials` |
| alertmanager (모니터링 서버) | `/etc/alertmanager/alertmanager.yml`, `/etc/alertmanager/alertmanager.env` | yaml·env | `api_url`, `password`, `token`, `*_key` |
| grafana (모니터링 서버) | `/etc/grafana/grafana.ini`, `/etc/grafana/provisioning/**/*.yml` | ini·yaml | `password`, `secret_key`, `client_secret` |

- 경로는 rpmbuilder spec의 `%config` 파일(`conf_dir` = `/etc/<제품>`)과 이 저장소 `deploy/monitoring`의 배치를 기준으로 했다(D2). datadog.yaml은 패키지에 없고 사람이 만든다.
- 엔진 파일(my.cnf·mongod.conf)은 `password`만 가린다(과거 sha가 그대로 이어지게). 그 밖의 항목은 자기 비밀 조각을 둔다.
- Grafana 대시보드 JSON(`/etc/grafana/dashboards/`)은 이 저장소에서 배포하므로 대상이 아니다.
- 시스템 설정 파일이 **없는** 프로그램(mysql-shell·mongosh의 사용자 홈 설정, mongodb-tools, mysqltop·mongodbtop)은 대상이 아니다. percona-xtrabackup은 `my.cnf`의 `[xtrabackup]`을 읽으므로 mysql 대상에 포함된다. 필요하면 추가 경로(3.2)로 넣는다.
- **절대 대상이 아닌 것**: `/etc/dba-agent/secrets/*`, mongodb keyFile, TLS 개인 키(`.key`·`.pem`·`.p12`), vault 파일, 비밀 값만 담은 파일(`/etc/alertmanager/*.url`, `*.token`). 추가 경로로도 넣을 수 없다(agent가 거부한다).
- glob은 파일마다 따로 사본을 남긴다. glob 하나에 파일은 최대 200개, 파일 하나는 1 MiB까지 본다. 넘으면 건너뛰고 agent 로그에 경고를 남긴다.

### 3.2 서버별 추가 경로

- 정책에 경로를 더 넣을 수 있다(최대 50개). 예: `/etc/my.cnf.d/*.cnf`, `/etc/systemd/system/mysqld.service.d/*.conf`, `/etc/logrotate.d/mysql`. 사본의 패키지 이름은 `_extra`다.
- `/etc/` 아래 일반 파일만 받는다. 3.1의 금지 목록과 심볼릭 링크는 거부한다(링크는 엔진 파일만 따라간다).
- 형식은 확장자로 정한다(`.cnf`·`.ini` → ini, `.yaml`·`.yml` → yaml, `.env`·`/etc/sysconfig/*` → env, 그 밖은 text). text 형식은 옵션 단위 비교 없이 **줄 단위 diff만** 보여 준다.
- 가리는 키는 기본 규칙(이름에 `password`·`secret`·`token`·`api_key`가 들어간 키)이고, 정책의 `extra_keys`(최대 50개)로 더한다. **text 형식은 가리지 않는다**(화면·`conf diff`에 안내).

### 3.3 형식별 파서 (`internal/configfile`)

| 형식 | 옵션 키 |
|---|---|
| ini | `[섹션] 키` |
| yaml | 점 경로 |
| env | 변수 이름. 값이 URI면 userinfo 비밀번호만 가림 |
| text | 없음 (줄 단위 diff만) |

agent와 controller가 같은 파서를 쓴다.

## 4. 파일백업 종류

### 4.1 자동 파일백업

- 정책이 켜진 서버에서 agent가 주기(기본 5분)마다 대상 파일의 sha256(가린 뒤)을 비교하고, 바뀐 파일만 사본을 남긴다.
- 바뀐 것은 `initial`·`modified`·`created`·`deleted`로 나눈다. 누가 바꿨는지는 Job id 또는 직접 수정(Job 없음)으로 남긴다.
- Job 귀속: jobrunner가 모든 Job 앞뒤에 그 Job이 건드리는 패키지(엔진, exporter, 도구, dba-agent)를 묶어 두고, 끝나면 그 패키지 파일을 한 번 더 비교해 Job id를 붙인다. change 단계는 그 단계 Job으로, 파일 복원은 `conf_restore` Job으로 남는다.
- 보존(9장)이 적용된다.
- 변경이 없어도 하루 1회 `current.json`을 다시 쓴다(S3 Lifecycle 대비).

### 4.2 수동 파일백업

- 사람이 웹(파일백업 화면 `수동` → `지금 파일백업`, 서버 카드의 `지금 파일백업…`) 또는 dbactl(`conf backup run <host> --note <이유>`)로 만든다(`POST /v1/conf/backups`, operator).
- 서버의 **대상 파일 전부**를 한 번에 사본으로 남기고, 하나의 수동 파일백업 ID(`cb-…`)로 묶는다(`conf_sets`). 파일을 골라 일부만 남기는 기능은 없다.
- 메모는 필수(500자까지). **보존이 없다.** 사람이 지울 때까지 남는다. 정책이 꺼진 서버에서도 만들 수 있고, 위치는 정책의 위치를 따른다.
- 수동 사본은 내용이 자동 사본과 같아도 **늘 새 객체**를 쓴다. 자동 사본의 보존과 엮이지 않게 하려는 것이다. 수동 사본은 `current.json`과 자동 감시 상태를 건드리지 않는다.
- **변경 전 파일백업**: 서버 수정 확인 화면의 `변경 전 파일백업` 체크(기본 켬)를 켜면 change의 1단계가 `conf_backup`이 된다. 메모는 "<change id>: <단계 요약>"이다. API `ChangeRequest.conf_backup`(기본 꺼짐), dbactl `change plan|apply`는 기본으로 켜고 `--no-conf-backup`으로 끈다. 아직 conf 파일이 없는 서버(엔진 설치 전)는 사본 없이 성공하고, 저장소에 쓰지 못하면 단계가 실패해 change가 멈춘다. 롤아웃이 만드는 change에는 붙지 않는다.
- 삭제: dev·stg operator, prod admin(D4). 감사 로그 `conf.backup.delete`. S3 사본은 저장소별로 바로 지우고, 로컬 사본은 `conf_delete` Job을 만든다(응답 헤더 `X-Job-ID`).
- 사본이 하나도 생기지 않을 세트(Job이 실패한 파일 복원이나 change 첫 단계)는 보존 작업이 Job이 끝나고 1시간 뒤 지운다(실행자 `retention`). 성공했는데 감시 파일이 없어 빈 세트는 남긴다.

### 4.3 DB백업과 연결

- DB백업 manifest의 `config_sha256`·`config_key`(엔진 설정 파일)는 그대로 두고, **그 시점의 파일 묶음**(`conf_set`: 엔진과 그 exporter 패키지 파일의 사본 키)을 더했다.
- 정책이 켜져 있으면 지금 자동 사본을 가리킨다. **꺼져 있으면** agent가 DB백업 때 그 파일들의 사본을 새로 남긴다(`kind=backup`, sha가 직전 `backup` 사본과 같으면 그것을 다시 쓴다). 그래서 기본이 꺼짐이어도 "그 DB백업을 뜰 때의 설정"을 찾을 수 있다(DESIGN 8.2의 목적).
- 살아 있는 DB백업의 `config_key`·`conf_set`이 가리키는 사본은 보존이 지우지 않는다. `conf show --backup <id>`로 본다.

## 5. 서버별 파일백업 정책

### 5.1 항목

| 항목 | 기본값 | 설명 |
|---|---|---|
| 파일백업 (`enabled`) | **꺼짐** (D1) | 켜야 자동 파일백업이 돈다. 끄면 멈추고, 이미 남긴 사본은 보존 규칙대로 남는다. 꺼져 있어도 수동 파일백업과 DB백업 때의 사본(4.3)은 남는다 |
| 뺄 패키지 (`off`) | 없음 | 설치된 패키지 전부가 대상이고, 패키지별로 뺀다(최대 50개). 새로 설치한 패키지는 자동으로 들어간다 |
| 추가 경로 (`extra_paths`) | 없음 | 3.2 |
| 추가로 가릴 키 (`extra_keys`) | 없음 | 기본 규칙에 더한다 |
| 확인 주기 (`interval_min`) | 5분 | 1~60분. agent.yaml `config_every`가 0이 아니면 그 값이 덮어쓴다(실험실·시험용) |
| 위치 (`location`, `storage`) | S3, 기본 버킷 | 로컬 / S3 / 로컬 + S3 (8장) |
| 로컬 경로 (`local_path`) | `/backup/conf` | |
| 로컬 보존 (`local_keep`) | 파일마다 10개 | 1~1000 |
| 로컬 용량 상한 (`local_max_mb`) | 0(없음) | 서버마다, 9장 |
| 보존 (`keep_days`, `keep_min`) | 400일, 파일마다 최소 10개 | 1~3650일, 1~1000개 |
| 알림 (`notify`) | 직접 수정: prod warning, 그 밖 info | `off` / `info` / `warning`. Job 변경은 감사 로그만 |
| 파일별 규칙 (`file_rules`) | 없음 | 5.5 |

- 키는 `hostname` 하나다. 백업정책은 `(env, hostname, engine)`이지만, 파일백업은 서버의 모든 프로그램을 덮으므로 서버 단위다.
- 설정 행이 없는 서버는 내장 기본값(`api.DefaultConfPolicy`, 꺼짐)을 따른다. controller 설정으로 env별 틀을 두지는 않는다.

### 5.2 어디서 바꾸나

- **백업정책 메뉴의 `파일백업` 버튼**(`/policies?tab=file`): 모든 서버를 표 하나로 보인다(켜짐, 대상, 주기, 위치, 보존, 알림). 여러 대를 골라 `일괄 적용`할 수 있다(`POST /v1/conf-policies/apply`, 바꿀 항목만). 저장 위치를 로컬만으로 고르면 서버를 잃을 때 사본도 잃는다고 확인한다.
- **서버 상세의 파일백업 카드**: 켜짐, 저장 위치, 수동 파일백업 수, "백업 N / M개" 파일, `설정`·`파일별 설정`·`사본과 diff 보기` 링크.
- dbactl: `conf policy show [<host>]`, `conf policy set <host> [--on|--off] [--every N] [--keep-days N] [--keep-min N] [--notify L] [--skip …] [--extra-path …] [--extra-key …] [--location …] [--storage …] [--local-path …] [--local-keep N] [--local-max-mb N]`, `conf policy apply --hosts h1,h2 [--from <host> [--with-paths]] …`, `conf policy file …`(5.5). 목록 플래그(`--skip`, `--extra-path`, `--extra-key`)는 주면 통째로 바꾼다. `--from`은 추가 경로를 빼고 모든 설정과 파일 규칙을 복사하고, 추가 경로는 `--with-paths`를 줄 때만 복사한다.
- API: `GET/PUT /v1/conf-policies`, `POST /v1/conf-policies/apply`. 감사 로그 `conf_policy.put`.

### 5.3 권한

- 정책 바꾸기: 그 env의 operator. prod에서 **끄기**와 패키지 빼기(`off`에 더하기)는 admin.
- 조회(이력·내용·diff): viewer 이상. 가린 내용만 보이므로 비밀 조회 권한은 필요 없다.

### 5.4 agent에 전달

- agent가 controller에서 받아(`GET /v1/agents/{id}/conf-policy`) `<state_dir>/conf-policy.json`(기본 `/var/lib/dba-agent/conf-policy.json`)에 둔다. controller가 멈춰도 마지막 정책으로 계속 돈다.
- 정책 파일이 없는 agent(새로 등록해 아직 받지 못함)는 **꺼짐**으로 본다.

### 5.5 파일별 정책

서버 정책 안에서 **파일마다** 따로 정한다(D10). 규칙이 없는 파일은 서버 정책을 그대로 따른다.

| 항목 | 기본 | 설명 |
|---|---|---|
| 백업 (체크) | 켬 | 끄면 그 파일은 **자동·수동 파일백업 모두에서 빠진다**(DB백업의 파일 묶음도). 다시 켜면 다음 확인 때 `initial`부터 다시 남긴다. 이미 남긴 사본은 보존 규칙대로 지워진다 |
| 직접 수정 알림 | 서버 설정 | 끄기 / info / warning |
| 보존 일수 | 서버 설정 | 1~3650 |
| 파일마다 최소 개수 | 서버 설정 | 1~1000 |

- **규칙은 절대 경로로 묶는다**(`conf_policies.file_rules`, JSON 배열 `{path, off, notify, keep_days, keep_min}`, 마이그레이션 0020). 바꾸는 것이 없는 규칙은 저장하지 않는다. 서버당 500개까지.
- 보존은 파일에 규칙이 있으면 그 파일의 경로(엔진 파일은 과거 경로, 그 밖은 `conf/<package>/<file id>/`)에 그 기간·개수를 쓴다.
- 알림은 Slack을 보낼지 고를 때 파일의 수준을 먼저 본다. 감사 로그 `config.changed`는 알림을 꺼도 남는다.
- **후보 파일 목록은 agent가 보고한다.** 인벤토리 `conf_files`에 관리하는 엔진의 파일, 설치된 패키지의 카탈로그 파일(glob은 펼침), 추가 경로를 담는다. 정책이 끈 파일도, 아직 사본이 없는 파일도 들어가고, 디스크에 없는 카탈로그 경로는 `missing`이다. 그래서 정책이 꺼진 서버에서도 미리 파일을 고를 수 있다.
- 패키지 빼기(`off`)는 glob처럼 나중에 생기는 파일까지 한꺼번에 빼는 데 쓴다. 패키지를 뺀 파일은 파일별 화면에서 체크를 바꿀 수 없다.
- 권한: operator. **prod에서 파일을 빼는 것**(새로 끄는 것)은 admin이다. 알림·보존만 바꾸거나 다시 켜는 것은 operator다.
- 일괄 적용의 `files` 항목으로 여러 서버에 같은 규칙을 넣을 수 있다.
- 화면: 백업정책 `파일백업`의 서버 행 `파일별…` → `/policies?tab=file&edit=<host>`. 서버 상세 파일백업 카드의 `파일별 설정`.
- dbactl: `conf policy file <host> <path> [--off|--on] [--notify L] [--keep-days N] [--keep-min N] [--reset]`. `conf files --host`에 `RULE` 열이 있다.

## 6. 저장 형식

### 6.1 S3

```
backups/<env>/<host>/<engine>/config/<my.cnf|mongod.conf>/history/<ts>-<sha8>.json   # 엔진 파일 (과거 경로 그대로)
backups/<env>/<host>/conf/<package>/<file-id>/history/<ts>-<sha8>.json                # 그 밖의 파일
<위 두 경로의 파일 디렉터리>/current.json
```

- 엔진 파일은 과거 경로를 그대로 써서 과거 사본·`current.json`·감시 상태를 옮기지 않았다(D3).
- `<file-id>`는 절대 경로의 앞 `/`를 떼고 `/`를 `%2F`로 바꾼 것이다(`etc%2Fmysqld-exporter%2Fmy.cnf`). 같은 파일 이름이 겹치지 않는다. 추가 경로는 `<package>` 자리에 `_extra`를 쓴다.
- 사본에는 `package`, `format`, `kind`(auto·manual·backup), `set_id`가 들어간다.

### 6.2 로컬

- 키가 S3 사본과 같다: `<local_path>/backups/<env>/<host>/...` 아래에 같은 이름으로 남는다. 파일 0600, 디렉터리 0700.
- "로컬 + S3"는 로컬에 먼저 쓰고 S3에도 쓴다. 보존은 위치별로 따로다(9장).
- **위치를 바꾸면 그 파일의 이력이 새 위치에서 다시 시작한다**(첫 사본). 예전 사본은 예전 위치에 남고 이력 표에 함께 보인다.

### 6.3 메타DB 기록

agent가 사본을 남길 때마다 outbox로 controller에 보고하고(`POST /v1/agents/{id}/config-changes`), controller가 `conf_copies`에 기록한다. 화면과 dbactl은 S3 목록이 아닌 이 표를 읽는다.

- 내용은 S3 사본이면 controller가 S3에서 읽는다. **로컬에만 있는 사본은 agent가 변경 보고에 사본 내용(가린 것)을 함께 보내고**, controller가 `conf_copies.local_copy`에 두고 거기서 읽는다. S3 보존이 "로컬 + S3" 사본의 S3 쪽을 지울 때도 먼저 내용을 옮겨 둔다.
- 1단계 전의 과거 사본은 `conf_copies`에 적재하지 않았다. 행이 없는 과거 사본은 보존에서 자동 사본으로 다룬다.

## 7. 변경 알림

- controller는 앞뒤 사본으로 옵션 단위 diff를 만들어 감사 로그 `config.changed`를 남긴다(`package`·`path` 포함).
- Slack은 **직접 수정**(Job id 없음, `initial` 제외)만 보내고 정책(파일별 규칙 먼저)의 알림 수준을 따른다. 한 서버의 직접 수정은 1분 모아 한 메시지로 보낸다("설정 파일 N개를 직접 수정했습니다", 서버, 파일 목록을 줄마다).
- `initial`과 Job 변경은 감사 로그만 남긴다.

## 8. 저장 위치

- DB백업 재설계 8장의 위치 모델과 **S3 저장소(`storages`)를 그대로 쓴다**. 파일백업만의 저장소는 없다. `storage`를 비우면 agent의 기본 버킷이고, `location=local`이면 `storage`를 둘 수 없다.
- 버킷이 없는 agent도 정책이 `local`이면 사본을 남긴다.
- 로컬 사본은 그 서버에서만 복원할 수 있다. 다른 서버에서 내용을 보는 것은 된다(`local_copy`, 6.3).
- 정책 표의 위치 열 예: "S3 기본 버킷", "로컬 /backup/conf (10개, 최대 100MB) + S3 archive". 서버 카드와 이력 화면에도 저장 위치를 보인다.
- 메타DB: `conf_policies`·`conf_copies`의 `location`, `storage`, `local_path`, `conf_policies.local_keep`, `conf_copies.local_copy`(0021), `conf_policies.local_max_mb`·`conf_copies.bytes`(0024).

## 9. 보존

| 종류 | 규칙 |
|---|---|
| 자동 (S3) | 정책 기간(기본 400일)이 지난 사본을 지운다. 단 **파일마다 최근 N개**(기본 10)는 기간이 지나도 남긴다 |
| 자동 (로컬) | 파일마다 최근 `local_keep`개(기본 10). 용량 상한 `local_max_mb`를 넘으면 오래된 것부터 더 지운다. 파일마다 가장 최근 자동 사본은 늘 남긴다 |
| 수동·DB백업 사본 | 보존 기간이 없다. 가리키는 것(살아 있는 수동 파일백업, DB백업)이 없어지면 지운다. 로컬은 만든 지 24시간 유예 |
| 붙잡힘 | 살아 있는 수동 파일백업과 DB백업의 `config_key`·`conf_set`이 가리키는 사본은 지우지 않는다 |

- **S3와 로컬 모두 controller의 일일 보존 주기가 정한다**(감사 로그 `retention.config`). S3는 controller가 기본 버킷과 사본이 있는 이름 붙은 저장소에서 바로 지운다. 로컬은 지울 사본 목록을 `conf_delete` Job(controller만 만듦)으로 보내고 agent가 지운다. 끝나지 않은 `conf_delete`가 있으면 새로 만들지 않는다. agent는 자기 서버의 `/history/` 아래 `.json`만 지우고, 지금 파일을 설명하는 사본은 건너뛴다. 결과가 오면 controller가 `conf_copies`에 로컬 삭제를 기록한다.
- 정책을 꺼도 바로 지우지 않는다. 기간이 지나면 지운다.
- `current.json`은 보존이 지우지 않는다.

**로컬 용량 상한 `local_max_mb`** (서버마다, 0=없음)

- 세는 범위: 정책의 지금 로컬 경로에 있는 이 서버의 사본 전체다. 수동 사본과 DB백업 사본도 센다. 위치를 바꾸기 전 예전 경로의 사본은 세지 않는다.
- 지우는 순서: `local_keep` 규칙을 먼저 적용하고, 그래도 상한을 넘으면 오래된 자동 사본부터 더 지운다. 파일이 달라도 시각 순서로 지운다.
- 지우지 않는 것: 파일마다 가장 최근 자동 사본, 수동·DB백업 사본, 살아 있는 DB백업이나 수동 파일백업이 가리키는 사본.
- 같은 `conf_delete` Job으로 지우고, 감사 `retention.config`에 상한 때문에 지운 수(`by_local_max_mb`)를 남긴다.
- 크기: agent가 사본을 쓸 때 크기를 보고한다(`ConfigChange.bytes` → `conf_copies.bytes`). 크기를 기록하기 전의 사본은 controller가 추정한다. 가진 내용(`local_copy`)이 있으면 그 크기, 없으면 같은 파일 사본의 평균, 그것도 없으면 서버 사본 전체의 평균이다.
- 알림: 지운 뒤에도 상한을 넘으면 보존 주기에서 서버마다 한 번 알린다(prod Critical, 그 밖 Warning). 다시 내려갈 때까지 반복하지 않는다.
- 화면과 dbactl: 일괄 적용 폼의 `로컬 용량 상한 (서버마다 MB, 0=없음)`(저장 위치를 고를 때 함께), 정책 표 위치 열 `로컬 /backup/conf (10개, 최대 100MB)`, `conf policy set|apply --local-max-mb`.

## 10. 화면

### 10.1 메뉴

- 상단 메뉴 이름: `파일백업`(2026-12-16: `conf 백업` → `파일` → `파일백업`). URL `/config`는 바꾸지 않는다(공유된 링크 유지).
- 메뉴 순서: 서버, 패키지, DB백업, DB복구, 스토리지, 파일백업, 백업정책, 진단, 감사 로그.

### 10.2 파일백업 화면

- 왼쪽: 서버 목록. 서버를 고르면 그 서버의 파일 칩(`전체`·`자동`, agent가 보고한 파일 포함, 사본이 없으면 기록 없음)과 이력 표가 나온다.
- 위 버튼: `전체` · `자동` · `수동`.
  - **전체**·**자동**: 감지 시각, 누가(Job 링크 또는 직접 수정), 변경, sha.
  - **수동**: 파일백업 ID, 서버, 메모, 파일 수, 만든 사람, 나이. `지금 파일백업`과 삭제.
- 행을 누르면 비교 창이 열린다: 옵션별 / 파일 diff / 파일 전체. text 파일은 줄 diff만.
- 비교 영역 아래 `사본으로 복원…`, 이력 줄마다 `복원…`(13장).

### 10.3 서버 상세

- 파일백업 카드(5.2).

### 10.4 DB백업 화면

- DB백업 행의 "설정" 열은 엔진 설정 파일 사본의 sha이고, 누르면 그 사본의 파일백업 화면으로 간다. 파일 묶음(`conf_set`)은 `dbactl conf show --backup`으로 본다.

## 11. 감시

- 지표는 이름과 라벨이 그대로다: `dba_config_last_check_timestamp_seconds`, `dba_config_last_change_timestamp_seconds`(라벨 `engine`). **엔진 파일만** 낸다.
- `DBAConfigCheckStale`도 그대로다: 마지막 확인이 30분을 넘으면 warning.

## 12. 데이터·API

| 대상 | 지금 |
|---|---|
| `conf_policies` | `hostname`(키), `env`, `enabled`(기본 false), `interval_min`, `keep_days`, `keep_min`, `notify`, `off_packages`, `extra_paths`, `extra_keys`, `file_rules`, `location`, `storage`, `local_path`, `local_keep`, `local_max_mb` (0018~0021, 0024) |
| `conf_copies` | `object_key`(키), `env`, `hostname`, `engine`, `package`, `path`, `kind`(auto·manual·backup), `set_id`, `change_kind`, `job_id`, `sha256`, `detected_at`, `deleted_at`, `location`, `storage`, `local_path`, `local_copy`, `bytes` |
| `conf_sets` | 수동 파일백업: `id`, `env`, `hostname`, `note`, `job_id`, `created_by`, `created_at`, `deleted_by`, `deleted_at` |
| `backups` | manifest에 `conf_set` |
| API | `GET/PUT /v1/conf-policies`, `POST /v1/conf-policies/apply`, `GET /v1/conf/files?host=`, `GET /v1/config/history|show|diff`(`host`+`engine` 또는 `path`), `GET/POST /v1/conf/backups`, `GET/DELETE /v1/conf/backups/{id}`, `POST /v1/conf/restores` |
| agent → controller | `GET /v1/agents/{id}/conf-policy`, `POST /v1/agents/{id}/config-changes`(`package`·`format`·`kind`·`set_id`·위치·`bytes`, 로컬 전용 사본은 내용). 인벤토리 `conf_files` |
| Job | `conf_backup`(수동), `conf_delete`(로컬 사본 삭제), `conf_restore`(13장). 셋 다 `POST /v1/jobs`로는 만들 수 없다 |
| dbactl | `conf history|show|diff|files`(과거 이름 `config`는 별칭), `conf backup run|list|show|delete`, `conf policy show|set|apply|file`, `conf restore` |

## 13. 파일 복원 (4단계)

DESIGN의 2차 `config_apply`를 파일 복원으로 당겼다(D6).

- 흐름: 사본 고르기 → 현재와 diff 확인 → 적용 방식 → 실행. API `POST /v1/conf/restores` `{hostname, key, restart, confirm}`, dbactl `conf restore <host> --key <사본> [--restart] [--confirm <host>] [--wait]`. `POST /v1/jobs`로 만들 수 없고 예약할 수 없다.
- controller는 사본을 읽어 **가린 내용 그대로 Job params에 싣는다**(sha256과 함께). agent는 sha를 다시 확인하고, 자기 서버의 감시 후보 파일(정책이 끈 파일 포함)만 쓴다. 다른 서버·다른 env의 사본, 삭제된 사본, "파일이 사라짐" 기록은 거부한다.
- **가린 값 채우기**(`configfile.Unmask`): ini는 섹션과 키, env는 변수(URI 비밀번호는 같은 변수의 n번째 URI), yaml은 경로로 **지금 파일의 같은 키 값**을 찾는다. 같은 키가 여러 번이면 n번째, 모자라면 마지막 값. 지금 파일에 없으면 그 키 목록을 보여 주고 거부한다. 채운 결과를 지금 비밀 조각으로 다시 가려 사본과 같아야 쓴다. text 형식은 가린 값이 없으므로 그대로 쓴다.
- **검사**: my.cnf는 `mysqld --defaults-file=<임시> --validate-config --user=mysql`(mysqld가 없으면 파싱만, 실패 메시지는 ERROR 줄만), mongod.conf는 YAML 파싱과 최상위 섹션 확인, 그 밖은 형식 파싱. 실패하면 쓰지 않는다.
- 쓰기 전에 지금 파일을 수동 파일백업 "복원 전: <사본 키>"로 남긴다(결과 `before`). 이미 사본과 같으면 아무것도 하지 않는다(`changed: false`).
- 쓰기는 같은 디렉터리의 임시 파일 → fsync → rename. 모드와 소유자를 지킨다(새 파일은 0640). 엔진 파일이 링크면 링크가 가리키는 파일을 쓴다.
- 적용 방식: `파일만 쓰기` / `쓰고 <unit> 재시작`(`mysqld.service`, `mongod.service`, exporter·datadog-agent의 unit). 재시작은 **복원 Job이 바로** 하고 5초 동안 active인지 본다. 엔진은 인스턴스 잠금을 잡고 재시작한다. 뜨지 않으면 이전 파일로 되돌리고 다시 재시작한다(롤백, 결과 메시지에 남김). 재시작할 unit이 없는 패키지(dba-agent, 도구, prometheus 등)는 파일만 쓴다. 유지관리 시간에 하려면 "파일만 쓰기"로 복원하고 server-edit로 재시작하거나 그 시간에 복원한다.
- 권한: operator, prod는 admin + 서버 이름 입력. 감사 로그 `conf.restore`(대상: 사본 키). 복원 뒤 생긴 자동 사본은 그 Job id로 남는다.
- 화면: 파일백업 이력의 비교 영역 아래 `사본으로 복원…`(고른 두 사본 중 하나, 최신과 비교 중이면 이전 사본이 기본, prod는 서버 이름 입력). 이력 표의 각 줄에도 `복원…`이 있다(최신 사본과 내용이 다른 사본만, 파일 삭제 줄 제외).
- 범위 밖: 다른 서버로 복원(복제), 여러 서버에 한 번에 복원.

## 14. 이전과 단계

모두 끝났다. 단계: 1 이름·정책·수동 파일백업 → 2 대상 확장 → 3 저장 위치 → 4 파일 복원.

이전(1단계 배포 때, 마이그레이션 0018)

- 엔진을 관리하던 서버(설정 이력이 돌던 서버)는 정책을 켜짐으로 만들었다(D1, DB백업 재설계 D3과 같은 규칙). 새 서버는 꺼짐이다.
- `config_every`는 지우지 않았다. 과거 S3 사본은 옮기지도 `conf_copies`에 적재하지도 않았다(6.3, D3).

### 14.1 1단계 구현 메모 (설계와 다른 점)

2026-12-16, DESIGN v0.5.29. 수동 사본은 늘 새 객체(4.2), 과거 사본 적재 안 함(6.3), `config_every`는 덮어쓰기용으로 남김(5.1). 본문에 넣었다.

### 14.2 2단계 구현 메모 (설계와 다른 점)

2026-12-16, DESIGN v0.5.31. 파일 식별은 절대 경로(`--path`, `?path=`), 엔진 파일은 과거 S3 경로와 `password`만 가리기, 추가 경로는 `/etc/` 아래만·각 목록 50개, Job 귀속은 jobrunner가 패키지를 묶어서. 본문 3장, 4.1, 5.1, 6.1에 넣었다.

### 14.3 파일별 정책 구현 메모 (2026-12-16, DESIGN v0.5.32)

5.5대로 만들었다. 마이그레이션 0020(`conf_policies.file_rules`).

### 14.4 3단계 구현 메모: 저장 위치 (2026-12-16, DESIGN v0.5.35)

저장 위치는 8장, 로컬 키는 6.2, 로컬 사본 내용은 6.3, 로컬 보존은 9장. 마이그레이션 0021. 설계와 다르게 만든 것:

- 로컬 사본 읽기 중계(`conf_read` Job)는 만들지 않았다. agent는 한 번에 Job 하나만 돌아 읽기 Job이 긴 Job 뒤에 밀리기 때문이다. 대신 `local_copy`(6.3).
- 로컬 보존은 agent가 스스로 지우지 않고 controller가 정해 `conf_delete` Job으로 지운다(9장).

### 14.5 4단계 구현 메모: 파일 복원 (2026-12-16, DESIGN v0.5.35)

13장대로 만들었다. 설계와 다른 점: 엔진 재시작을 server-edit change(유지관리 시간 예약)로 돌리지 않고 복원 Job이 바로 재시작한다.

### 14.6 변경 전 파일백업 (2026-12-16, DESIGN v0.5.35)

4.2. 1단계 때 미룬 "설치·업데이트 Job과 엮기"는 이것으로 대신한다.

### 14.7 로컬 용량 상한 (2026-12-23, DESIGN v0.5.42)

`local_max_mb`와 `conf_copies.bytes`(마이그레이션 0024)를 더했다. 규칙·크기 추정·알림·화면은 9장.

### 아직 없는 것

- 파일백업 화면의 왼쪽 필터(패키지·변경·누가·종류·위치·기간)와 서버별 파일 트리 보기.
- 패키지 화면(package-view)의 `conf` 링크.
- DB백업 행에서 파일 묶음(`conf_set`) 전체를 보는 화면(10.4).
- 지표의 `package`·`path` 라벨과 `dba_config_files`·`dba_config_skipped_total`(11장).
- 수동 파일백업에서 파일 일부만 고르기.
- 서버 목록의 `파일백업 꺼짐`·`파일 로컬만` 칩.

## 15. 결정

2026-12-15 D1은 제안(켜짐)과 달리 **꺼짐**으로 정했다. 나머지는 제안을 채택했다.

| # | 질문 | 결정 |
|---|---|---|
| D1 | 새 서버의 파일백업 기본값 | **꺼짐.** DB백업·PITR과 같게, 필요한 서버에서 켠다. 기존에 돌던 서버는 이전 때 켜짐으로 옮긴다(14장). 꺼진 서버도 수동 파일백업과 DB백업 때의 엔진 파일 사본(4.3)은 남는다 |
| D2 | 패키지별 conf 경로 | rpmbuilder spec의 `%config` 파일과 `deploy/monitoring` 배치로 확인했다(3.1). alertmanager를 대상에 더하고, Slack webhook·SD 토큰 파일은 금지 목록에 넣었다 |
| D3 | 지금 S3 경로(`<engine>/config/<file>/`)의 사본 | **옮기지 않고 그대로 읽는다.** 엔진 파일은 그 경로를 계속 쓴다(6.1). 과거 사본은 보존 기간이 지나면 지금처럼 지워진다 |
| D4 | 수동 파일백업 삭제 권한 | 수동 DB백업과 같다(dev·stg operator, prod admin) |
| D5 | 추가 경로 범위 | `/etc/` 아래만 받는다. 데이터 경로·홈 디렉터리는 넣지 않는다 |
| D6 | 파일 복원(13장) | **1차 4단계에 넣는다.** 가린 값은 지금 파일 값으로 채우고, 못 채우면 거부한다. DESIGN 11.2의 2차 `config_apply`는 이것으로 대신한다 |
| D7 | 정책 단위 | **서버 하나에 정책 하나**(패키지별 끄기만) → 2026-12-16 서버 정책 안에 파일별 규칙을 더했다(D10, 5.5) |
| D8 | 과거 이름의 dbactl·API(`config ...`, `/v1/config/*`) | 별칭으로 남기고 도움말에 "conf로 바뀜"을 보인다. 없애는 시점은 정하지 않는다 |
| D9 | 기능 이름 (2026-12-16) | **파일백업.** 메뉴 이름도 "파일백업"이다(잠시 "파일"이었다). Job 없이 사람이 바꾼 것은 "손 수정" 대신 **직접 수정**이라 부른다. 코드 식별자·명령·API 경로는 그대로 둔다 |
| D10 | 파일별로 정하는 것 (2026-12-16) | **백업 켜기/끄기, 직접 수정 알림, 보존(기간·최소 개수).** 주기·위치·가릴 키는 서버 단위 그대로 |

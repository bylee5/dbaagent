# 패키지 중심 화면: 서버×패키지 표, 패키지별 전체 서버 작업

- 상태: v0.3 구현됨 (2026-12-11). 운영 절차는 [operations.md](operations.md)의 "롤아웃"·"datadog-agent".
- 관련 문서: [server-edit.md](server-edit.md)(서버 한 대 변경 = change), [server-maintenance.md](server-maintenance.md)(권장 버전, 버전 목록), [webui.md](webui.md) 6.1(서버)·6.2(실행이력)·6.9(패키지), [DESIGN.md](DESIGN.md) 5.3(예약).

## 1. 목표

1. **서버 화면**에서 서버마다 우리가 관리하는 패키지를 모두 본다. 설치된 것과 설치되지 않은 것을 함께 본다.
2. **패키지 화면**에서 패키지 하나를 고르고, 전체 서버를 대상으로 설치·업그레이드·삭제·중지·시작을 한다.

## 2. 관리하는 패키지

`internal/catalog`의 엔진·agent·도구(`Tools`)·exporter(`Exporters`) 13개가 대상이다. 서버에 맞지 않는 패키지는 "해당 없음"으로 표시한다. 칸은 서버 수정 화면과 같은 목록(`change.Programs`)에서 만들므로 "설치 가능"·"해당 없음"의 뜻이 두 화면에서 같다.

| 패키지 | 종류 | 대상 서버 |
|---|---|---|
| mysql | 엔진 | 모든 서버(설치) / MySQL 서버 |
| mongodb | 엔진 | 모든 서버(설치) / MongoDB 서버 |
| dba-agent | agent | 모든 서버 |
| mysql-shell | 도구(DB백업) | MySQL 서버 |
| percona-xtrabackup (화면 이름 `xtrabackup84`·`xtrabackup97`: 설치된 메이저의 저장소) | 도구(물리 DB백업, [backup-redesign.md](backup-redesign.md) 4) | MySQL 서버 |
| mysqltop | 도구 | MySQL 서버 |
| mongodb-tools | 도구(DB백업) | MongoDB 서버 |
| mongosh | 도구 | MongoDB 서버 |
| mongodbtop | 도구 | MongoDB 서버 |
| node_exporter | exporter | 모든 서버 |
| mysqld_exporter | exporter | MySQL 서버 |
| mongodb_exporter | exporter | MongoDB 서버 |
| aws-cli-v2 | 도구 | 모든 Linux 서버 (2.3) |
| datadog-agent | 모니터링 agent | 모든 서버 (2.2) |
| amazon-cloudwatch-agent | 모니터링 agent | 모든 Linux 서버 (2.3) |

- 열 순서는 위 표와 같고(`packageColumns`), 묶음 머리는 엔진·agent·도구·exporter·모니터링이다. 엔진은 mysql·mongodb 열을 따로 둔다(한 서버에 둘 다 있을 수 있다). 도구와 엔진의 exporter는 그 엔진이 설치된 서버에서만 칸이 생긴다. 엔진이 없는 도구(aws-cli-v2)는 모든 Linux 서버에 칸이 있다.
- 그 밖에 rpmbuilder에 있는 것(postgresql, clickhouse, prometheus, grafana 등)은 이 서버들(1차 MySQL·MongoDB DB 서버)에 설치하지 않으므로 넣지 않는다.

### 2.1 mysqltop, mongodbtop (도구)

rpmbuilder `mysqltop0`·`mongodbtop0` 저장소. spec(읽기만):

- `/opt/<이름>`, 명령 `/usr/local/bin/<이름>`, 설정 `/etc/<이름>/<이름>.ini`(`%config(noreplace)`, 서버 목록만, 비밀번호 없음). 서비스·데이터 없음. 시스템 python3로 동작(휠 동봉).
- `--version`을 지원한다(`mysqltop 0.1.0`). `tool_install`·`tool_update`가 설치 뒤 이것으로 확인한다.

mongosh와 같은 **비DB백업 도구**로 catalog `Tools`에 있다. 작업은 설치·업그레이드·삭제. 엔진의 인스턴스 잠금은 잡지 않는다(DB백업과 무관). 엔진을 지우면 함께 지운다(server-edit 4.3 자동 선택).

### 2.2 datadog-agent (모니터링 agent)

rpmbuilder `datadog-agent7` 저장소. 공식 RPM을 Epoch 2로 재패키징한 것이고 설치 스크립트(`%pre`·`%preun`·`%posttrans`)도 공식 그대로다. **`/etc/datadog-agent/datadog.yaml`(API 키)은 패키지에 없다**. 없으면 서비스가 뜨지 않는다.

catalog에서는 `Monitor: true`인 exporter이고, 계획 종류는 `monitor`다. 작업은 exporter와 같은 Job(`exporter_install`·`exporter_update`·`exporter_remove`·`service`)으로 한다.

| 작업 | 동작 |
|---|---|
| 설치 | NEVRA 고정 설치 → `datadog.yaml`이 없으면 agent가 만든다(아래) → `systemctl enable --now datadog-agent` → `datadog-agent health`가 2분 안에 성공 |
| 업그레이드 | 설치와 같은 순서. 이미 있는 `datadog.yaml`은 건드리지 않는다 |
| 중지·시작 | exporter와 같은 `service` Job. 하위 서비스(trace, process)는 본 서비스에 묶여 같이 멈춘다 |
| 삭제 | `disable --now` → `dnf remove`. `datadog.yaml`은 패키지 파일이 아니라 남는다 |

`datadog.yaml` 만들기:

- **API 키는 controller vault에 하나** 둔다(모든 env 공용). `dbactl datadog key set`(표준 입력) → `PUT /v1/datadog/key`, 모든 env의 admin, 감사 `datadog.key_set`. 메타DB `global_secrets`(0014)에 봉인한다. 서버별 escrow가 아니다. `dbactl datadog status`는 키가 있는지와 site만 보여 준다.
- agent는 **자기에게 온 datadog-agent의 `exporter_install`·`exporter_update` Job이 실행 중일 때만** `GET /v1/agents/{id}/jobs/{job}/datadog`로 설정을 받는다(mTLS 인증서의 agent로 확인).
- 내용: `api_key`, `site`(controller.yaml `datadog.site`, 기본 `datadoghq.com`), `hostname`(서버 이름), `tags: [env:<env>, managed_by:dba-agent]`. 파일은 `0640`, 소유자 `dd-agent`.
- 이미 있는 `datadog.yaml`(사람이 만든 것)은 덮어쓰지 않고 결과에 "기존 설정 유지"로 남긴다.
- 키가 없으면 계획(요약 화면)에서 막는다.
- 키나 site가 틀려 forwarder가 거부되면 health가 실패하고 설치 Job도 실패로 끝난다. 오류에 건강하지 않은 구성 요소와 "API 키·site 확인" 힌트가 나온다.
- MySQL·MongoDB 수집 설정(`conf.d/mysql.d` 등)은 다루지 않는다(12장 결정 10).

인벤토리: 패키지 버전, 서비스 상태, 의도한 중지를 exporter와 같은 방식으로 보낸다. 포트 응답 대신 `datadog-agent health` 결과를 쓴다. Prometheus http_sd 대상은 아니다.

### 2.3 aws-cli-v2, amazon-cloudwatch-agent (AWS 도구)

dba-repo(과거 이름 rpmbuilder)의 `aws-cli2`·`cloudwatch-agent1` 저장소. AL2023용이고 알리바바 저장소에는 없다(그 서버에서 설치를 고르면 "builds 없음"으로 사전 점검에서 실패한다). Windows는 dba-repo의 `install-aws-msi.ps1`로 직접 설치한다.

**aws-cli-v2**: 엔진이 없는 도구다(`Tool.Engine`이 빈 값). `/opt/aws-cli`에 두고 `/usr/local/bin/aws`로 연결하며 OS의 `awscli-2`와 함께 둘 수 있다. 작업은 설치·업그레이드·삭제이고, 설치 뒤 `aws --version`으로 확인한다. 엔진을 지워도 남는다.

**amazon-cloudwatch-agent**: datadog-agent처럼 `Monitor: true`인 exporter다. 무엇을 수집할지는 운영자가 정하므로 dba-agent는 설정을 만들지 않는다.

| 작업 | 동작 |
|---|---|
| 설치 | NEVRA 고정 설치 → 적용된 설정이 있으면 그대로(`kept`), 없고 `/etc/cwagent/config.json`이 있으면 `amazon-cloudwatch-agent-ctl -a fetch-config -m auto`로 검증·적용(`applied`) → `systemctl enable --now` → 상태 확인. 둘 다 없으면(`none`) 설치만 하고 켜지 않으며, 의도한 중지로 기록해 알림이 없다 |
| 업그레이드 | 설치와 같은 순서. 적용된 설정은 건드리지 않는다 |
| 시작 | 적용된 설정이 없으면 `/etc/cwagent/config.json`을 적용한다. 파일이 없거나 검증에 걸리면 켜지 않고 실패하며 ctl의 오류를 보여 준다 |
| 중지·삭제 | exporter와 같다. 적용된 설정(`/opt/aws/amazon-cloudwatch-agent/etc/`)은 남는다 |

- "적용된 설정"은 `etc/amazon-cloudwatch-agent.d/`의 `.tmp`가 아닌 파일(또는 `etc/amazon-cloudwatch-agent.json`)이다. 변환 결과(`.toml`)는 검증에 걸려도 남아서 기준으로 쓰지 않는다.
- 상태 확인: `-a status`가 `running`이고 시작한 지 5초가 지났는지 본다.
- 설정을 바꾸려면 파일을 고친 뒤 서버에서 `amazon-cloudwatch-agent-ctl -a fetch-config -m ec2 -s -c file:/etc/cwagent/config.json`을 실행한다.
- EC2 인스턴스 역할에 `CloudWatchAgentServerPolicy`가 필요하다. AWS 밖의 서버는 `common-config.toml`에 자격 증명 프로파일이 있어야 적용된다.
- 파일백업 대상에 `/etc/cwagent/config.json`이 들어간다.
- 서버에서 직접 켠 서비스는 의도한 중지 기록이 있어도 `중지됨`으로 보이지 않는다.
- 새 agent가 필요하다. 과거 agent는 두 이름을 몰라 Job을 거부하므로 dba-agent를 먼저 올린다.

## 3. 서버 화면: 패키지 보기

서버 목록에 **보기 전환**이 있다: `상태`(기본) | `패키지`(`/servers?view=packages`).

```
서버          env   엔진              agent    mysql-shell  mongodb-tools  mongosh   node_exp   mysqld_exp  mongodb_exp
db-prod-01    prod  mysql 8.4.13.1    0.1.0↑   26.10.0.1    ·              ·         1.9.1      0.21.0      ·
db-stg-01     stg   mysql 8.4.13.1    0.1.0↑   26.10.0.1    ·              ·         ○ 1.9.1    중지됨      ·
db-dev-01     dev   mongodb 8.3.16↑   0.1.0↑   ·            100.20.1       2.14.3    ○ 1.9.1    ·           0.55.0
db-new-01     dev   ○ 없음            0.1.0    ·            ·              ·         ○ 1.9.1    ·           ·
```

| 칸 표시 | 뜻 |
|---|---|
| `8.4.13.1` | 설치됨, 저장소 최신과 같음 |
| `8.3.16 ↑` (노랑) | 설치됨, 저장소에 더 새 빌드. 툴팁 `→ 저장소 최신 …` |
| `… 중지됨` (회색) | 서버 수정으로 멈춤(의도한 중지) |
| `… 멈춤` (빨강) | 설치됐는데 서비스가 죽어 있음(의도하지 않음) |
| `○ 1.9.1` (점선) | 설치되지 않았고 저장소에 있음. 설치할 수 있다 |
| `·` (흐림) | 해당 없음(이 서버의 엔진과 맞지 않음) |

- 칸을 누르면 그 서버의 수정 화면(`/servers/{host}/edit#p-<패키지>`)이 열리고 그 패키지 줄로 이동한다. 수정 권한이 없으면 서버 상세로 간다.
- 열 머리를 누르면 그 패키지의 패키지 화면(5장)으로 간다.
- 왼쪽 필터는 그대로 쓰고, "패키지 상태" 필터(`?pkg=<패키지>&pst=<상태>`: 설치됨·업데이트 있음·미설치·중지됨·멈춤·해당 없음)가 더해진다. CSV도 받을 수 있다.
- 데이터는 `GET /v1/agents` 인벤토리 하나에서 온다(`packages`, `latest`, `available`, `exporters`, `instances`). 따로 API가 없다.
- `상태` 보기를 남긴 이유: DB백업·PITR·인증서·진행 중 Job은 패키지 표에 들어갈 자리가 없다. 운영자가 아침에 보는 것은 `상태`, 변경을 계획할 때 보는 것은 `패키지`다.

## 4. Job 화면과 패키지 화면

Job 화면은 남기고 메뉴에 `패키지`를 더했다(12장 결정 2).

| | Job 화면 | 패키지 화면 |
|---|---|---|
| 질문 | "무엇이 실행됐고 어떻게 끝났나" | "어느 서버에 무엇이 어떤 버전으로 있나, 어떻게 맞출까" |
| 대상 | 모든 Job: backup, restore, restore_test, pkg_versions, install, update... | 패키지 13개 |
| 단위 | 실행 한 번 | 패키지 × 서버 |

- Job의 절반 이상은 패키지와 무관하다(backup, restore, restore_test, pkg_versions). 장애 분석, 감사, 진행률과 로그 보기도 Job 단위다.
- **웹에서 패키지를 바꾸는 입구는 패키지 화면(롤아웃)과 서버 수정(change) 둘뿐이다.** 웹에서 `POST /v1/jobs`로는 패키지 작업을 만들 수 없다(webui 5.1). 그래서 순서, 유지관리 시간, 의도한 중지 규칙이 웹의 모든 패키지 변경에 걸린다. 반복 업데이트 예약(schedules)과 dbactl `job create`는 Job을 직접 만들 수 있다. 새 Job 화면은 v0.5.30에 없앴다(webui 6.3).
- 메뉴: `변경` 메뉴의 하위 메뉴 `패키지`·`배포`(`/changes`)·`실행이력`(`/jobs`)이다(2026-12-29, [webui.md](webui.md) 6장 머리말). v0.5.34~2026-12-28에는 패키지 화면 위의 버튼이었다.

## 5. 패키지 화면

### 5.1 목록 `/packages`

| 패키지 | 종류 | 설치 | 최신 | 업데이트 있음 | 중지됨 | 멈춤 | 설치 가능 | 가장 새 빌드 |
|---|---|---|---|---|---|---|---|---|
| dba-agent | agent | 3 | 0 | 3 | 0 | 0 | 0 | 0.1.1 |
| node_exporter | exporter | 1 | 1 | 0 | 0 | 0 | 2 | 1.9.1 |
| mysqld_exporter | exporter | 2 | 1 | 0 | 1 | 0 | 0 | 0.21.0 |

설치 칸에는 서버 수와, 설치된 서버마다 칩(`db-dev-01 0.1.0 → 0.1.1`)이 붙는다(webui 6.9).

### 5.2 패키지 상세 `/packages/{name}`

```
node_exporter   저장소 최신 1.9.1 · 설치 1 · 설치 가능 2 · 해당 없음 0

버전 분포   1.9.1 ███ 1    미설치 ██████ 2
권장 버전   node-exporter1: 1.9.1 [바꾸기]

[☐] 서버        env   설치된 버전   상태       유지관리 시간   진행 중 변경
[☐] db-prod-01  prod  1.9.1        실행 중    03:00-06:00
[☑] db-stg-01   stg   —            미설치     03:00-06:00
[☑] db-dev-01   dev   —            미설치     02:00-04:30

선택 2대: [설치 ▾]  버전 [권장 ▾]   → [계속]
```

- 필터: env, 상태(설치·미설치·업데이트 있음·중지·멈춤), 버전. 필터 뒤 전체 선택.
- 고를 수 있는 작업은 선택한 서버들에서 되는 것만 보이고, 작업마다 "가능 n대 / 제외 m대"를 보여 준다.
- 버전 목록은 선택한 서버들의 인벤토리 목록을 저장소별로 합친 것이다([server-maintenance.md](server-maintenance.md) 5). 기본은 권장 버전, 없으면 저장소 최신. 인벤토리에 목록이 없으면 env가 가장 낮은 서버 한 대에서 `pkg_versions`로 받는다. 엔진은 저장소(메이저)가 서버마다 다를 수 있으므로 저장소가 같은 서버끼리만 버전을 고를 수 있고, 섞이면 "저장소 최신"만 가능하다.
- 권장 버전은 저장소마다 하나이고, 모든 env의 admin이 바꾼다(server-maintenance 6).

### 5.3 롤아웃 확인 `/packages/{name}/review` → 진행 `/rollouts/{id}`

서버 수정의 ③④와 같은 모양이다. 서버마다 한 줄씩 보여 준다.

```
node_exporter 설치 1.9.1 — 2대

순서   서버        env  시작                         막는 이유
1      db-dev-01   dev  유지관리 12월 12일(토) 02:00
2      db-stg-01   stg  유지관리 12월 12일(토) 03:00
제외   db-prod-01  prod —                            이미 설치됨

시작 시점   ( ) 즉시   (●) 각 서버의 다음 유지관리 시간
진행 방식   동시에 [1]대 · 실패하면 [멈춤 ▾] · env 순서 dev → stg → prod [✓]
```

`적용`하면 롤아웃 진행 화면으로 간다. 서버별 change 상태·진행률을 3초마다 갱신하고, `남은 서버 취소`가 있다.

## 6. 실행 모델: 롤아웃 = 서버별 change의 묶음

실행 엔진을 따로 두지 않는다. **서버마다 change를 하나씩 만들고, 그것들을 롤아웃(rollout)으로 묶는다.** 순서, 유지관리 시간, 의도한 중지, 재확인 같은 서버 한 대의 규칙은 change가 이미 갖고 있다.

| 항목 | 규칙 |
|---|---|
| 대상 | 패키지 1개 + 작업 1개 + 서버 n대(`--hosts` 또는 `--env`). 작업 `config`는 엔진 설정 적용([config-apply.md](config-apply.md) 11장, `--set`·`--restart`). 서버마다 change 1개(단계는 server-edit 4.1 규칙대로 1개 이상: 엔진 삭제처럼 자동 단계가 붙을 수 있다) |
| 즉시 | `max_parallel`(기본 1)만큼 동시에. env 순서가 켜져 있으면(기본) dev가 모두 끝난 뒤 stg, 그다음 prod |
| 유지관리 시간 | 서버마다 자기 시간에 시작한다. `max_parallel`은 같은 시각에 겹치는 서버 사이에만 의미가 있다 |
| 실패 | 기본은 멈춤: change 하나가 실패·만료·거절되면 시작하지 않은 형제 change를 모두 취소한다(`rollout halted: <host> <state>`). `continue_on_failure`면 다른 서버는 그대로. 사람이 change 하나를 취소한 것은 실패로 보지 않는다 |
| 충돌 | 끝나지 않은 change가 있는 서버, 권한이 없는 서버, 할 일이 없는 서버는 "제외"로 이유와 함께 보인다(서버당 change 하나 규칙 유지) |
| 권한 | env마다 따로 판단한다. prod가 포함되면 `prod`를 입력해 확인한다(서버가 여러 대라 서버 이름 대신 env 이름). 없으면 428 |
| 감사 | `rollout.create`, `rollout.cancel` + 각 change의 `change.create` |

- claim: change 행 → rollout 행 순서로 잠그고, 시작했으나 끝나지 않은 형제가 `max_parallel` 이상이거나, env 순서가 켜져 있는데 더 낮은 env 형제가 끝나지 않았으면 기다린다. change의 `not_before`를 늦추지 않는다(schedules의 max_parallel과 같은 방식).
- 모든 change가 끝나면 롤아웃을 `succeeded`·`failed`로 닫는다. monitor도 주기적으로 정리한다.
- 서버 목록의 "여러 대 선택 → 업데이트"도 롤아웃 확인 화면으로 간다. schedules(DESIGN 5.3)는 반복 작업(정기 업데이트 같은 cron)만 맡는다. 한 번 하는 여러 대 작업은 롤아웃 한 경로다.
- 데이터: 메타DB 0013 `rollouts(id, program, action, version, repo, start_mode, max_parallel, continue_on_failure, no_env_order, state, message, created_by, created_at, finished_at, excluded)`, `changes.rollout_id`.
- API: `POST /v1/rollouts`(`?dry_run=1`이면 계획만), `GET /v1/rollouts`, `GET /v1/rollouts/{id}`, `POST /v1/rollouts/{id}/cancel`.
- dbactl: `rollout plan|apply|list|get|cancel`. 예: `dbactl rollout apply --program node_exporter --action install --env dev,stg --at now`(`--max-parallel`, `--continue-on-failure`, `--no-env-order`, `--confirm prod`).

## 7. 패키지 화면에서 막는 작업

여러 대에 한꺼번에 하기에 위험하거나 서버마다 입력이 다른 작업은 서버 수정(한 대씩)으로만 한다.

| 작업 | 롤아웃 | 이유 |
|---|---|---|
| 엔진 설치 | ✗ | 저장소·설정(datadir, oplog 크기 등)이 서버마다 다르다 |
| 엔진 삭제 | ✗ | admin + 서버 이름 확인 + 서버별 DB백업 확인. 여러 대를 한 번에 지울 이유가 없다 |
| 엔진 중지 | ✗ | 여러 DB를 한꺼번에 멈추는 사고를 막는다 |
| 엔진 시작 | ✓ | |
| 엔진 업그레이드(같은 메이저) | ✓ | 기본 `max_parallel 1`, env 순서 켬, 실패 시 멈춤 |
| agent 업그레이드 | ✓ | |
| 도구·exporter 모든 작업 | ✓ | DB백업 도구 삭제는 서버 수정과 같이 막힘 |

## 8. 화면·API 요약

| 위치 | 내용 |
|---|---|
| 서버 목록 | `상태 | 패키지` 보기 전환, 패키지 상태 필터, 여러 대 업데이트 → 롤아웃 확인 |
| 메뉴 `변경` | `/packages`, `/packages/{name}`, `/packages/{name}/review`, `/rollouts/{id}`. 하위 메뉴 `배포`(`/changes`: 롤아웃 목록과, 롤아웃에 속하지 않은 서버 배포 목록)·`실행이력`(`/jobs`) |
| API | `/v1/rollouts` 4개, 웹 allowlist에 있음(webui 5.1). `PUT /v1/datadog/key`·`GET /v1/datadog`는 dbactl만 |
| 메타DB | 0013 `rollouts`, `changes.rollout_id`. 0014 `global_secrets` |

## 9. 테스트

- 단위: 롤아웃 계획(공통 작업, 제외 이유, env별 권한, 저장소가 섞인 엔진 버전), claim 규칙(max_parallel, env 순서, 실패 시 나머지 취소) — 메모리·MySQL 저장소 둘 다.
- e2e: 가짜 agent 3대에 즉시 롤아웃(순서·동시 수), 한 대 실패 시 나머지 취소, 유지관리 시간이 다른 서버들.
- 브라우저: 서버 목록 패키지 보기 → 열 머리 → 패키지 상세 → 선택 → 요약 → 진행.
- 실습 환경: 13장.

## 10. 작업 순서

2026-12-11에 모두 구현했다(catalog 추가 → 서버 목록 패키지 보기 → 패키지 목록·상세 → 롤아웃 → 선택·요약·진행 → 패키지 작업 입구 정리 → datadog-agent).

## 11. 범위 밖

- 패키지 두 개 이상을 한 롤아웃에(예: agent + node_exporter). 서버마다 change가 여러 item을 가질 수는 있지만, 요약 화면과 실패 처리가 복잡해진다. 필요하면 롤아웃을 두 번 만든다.
- 버전 고정 정책("prod는 node_exporter 1.9.x로 유지") 같은 선언형 관리. 가벼운 형태로 권장 버전이 있다([server-maintenance.md](server-maintenance.md) 6).

## 12. 결정 (2026-12-11)

| # | 질문 | 결정 |
|---|---|---|
| 1 | catalog에 없는 패키지 | mysqltop, mongodbtop, datadog-agent를 넣는다(2.1, 2.2) |
| 2 | Job 메뉴 | 유지. 패키지 작업의 입구만 패키지 화면·서버 수정으로 옮긴다(4장) |
| 3 | 여러 서버 작업 실행 방식 | 롤아웃 = 서버별 change 묶음(6장). server-edit 10장 결정 5를 바꾼다 |
| 4 | 롤아웃 기본값 | 동시 1대, 실패 시 멈춤, env 순서 dev → stg → prod |
| 5 | prod가 포함된 롤아웃 확인 | `prod` 입력 |
| 6 | 롤아웃에서 막을 작업 | 엔진 설치·삭제·중지(7장) |
| 7 | 서버 목록 여러 대 업데이트 | 롤아웃으로 옮긴다. schedules는 반복 작업만 |
| 8 | Datadog API 키 | controller vault에 하나(모든 env 공용). 설치·업그레이드 Job 동안만 agent에 내준다(2.2) |
| 9 | Datadog site | 하나. controller.yaml `datadog.site`(기본 `datadoghq.com`) |
| 10 | MySQL·MongoDB integration(`conf.d`) | 하지 않는다. 패키지·서비스만 관리 |

## 13. 실습 환경 확인 (2026-12-11)

- node_exporter 롤아웃: dev가 끝난 뒤 prod가 시작했다. prod가 있는 롤아웃은 `--confirm prod` 없이 428.
- datadog-agent 롤아웃(가짜 키): 설치·설정 파일·서비스 시작까지 됐지만 forwarder가 403을 받아 health가 실패했고, 설치 Job이 실패로 끝났다(2.2). 롤아웃은 거기서 멈추고 다음 서버(stg)는 취소됐다.
- 실패한 서버의 datadog-agent는 서버 수정의 중지로 멈췄다(하위 서비스 모두 inactive).

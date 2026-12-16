# 패키지 중심 화면: 서버×패키지 표, 패키지별 전체 서버 작업

- 상태: v0.3 구현 (2026-12-11, 12장 결정 모두 반영, 결과는 13장).
- 관련 문서: [server-edit.md](server-edit.md)(서버 한 대 변경 = change), [webui.md](webui.md) 6.1(서버)·6.2(Job), [DESIGN.md](DESIGN.md) 5.3(예약).

## 1. 목표

1. **서버 화면**에서 서버마다 우리가 관리하는 패키지를 모두 본다. 설치된 것과 설치되지 않은 것을 함께 본다.
2. **패키지 화면**에서 패키지 하나를 고르고, 전체 서버를 대상으로 설치·업그레이드·삭제·중지·시작을 한다.

## 2. 관리하는 패키지

`internal/catalog`의 9개에 mysqltop, mongodbtop, datadog-agent를 더한 12개가 대상이다. 서버에 맞지 않는 패키지는 "해당 없음"으로 표시한다.

| 패키지 | 종류 | 대상 서버 |
|---|---|---|
| mysql | 엔진 | 엔진이 없는 서버 또는 MySQL 서버 |
| mongodb | 엔진 | 엔진이 없는 서버 또는 MongoDB 서버 |
| dba-agent | agent | 모든 서버 |
| mysql-shell | 도구(DB백업) | MySQL 서버 |
| mongodb-tools | 도구(DB백업) | MongoDB 서버 |
| mongosh | 도구 | MongoDB 서버 |
| node_exporter | exporter | 모든 서버 |
| mysqld_exporter | exporter | MySQL 서버 |
| mongodb_exporter | exporter | MongoDB 서버 |
| mysqltop | 도구 | MySQL 서버 (새로 추가) |
| mongodbtop | 도구 | MongoDB 서버 (새로 추가) |
| datadog-agent | 모니터링 agent | 모든 서버 (새로 추가, 2.2) |

- 열 순서는 위 표와 같다. 열이 많으므로 도구·exporter·모니터링을 묶음 머리로 나누고, 열 고르기로 숨길 수 있다. 엔진은 mysql·mongodb 열을 따로 둔다(한 서버에 둘 다 있을 수 있다). 도구·exporter는 그 엔진이 설치된 서버에서만 칸이 생긴다.
- 그 밖에 rpmbuilder에 있는 것(postgresql, clickhouse, prometheus, grafana 등)은 이 서버들(1차 MySQL·MongoDB DB 서버)에 설치하지 않으므로 넣지 않는다.

### 2.1 mysqltop, mongodbtop (도구)

rpmbuilder `mysqltop0`·`mongodbtop0` 저장소. 확인한 spec(읽기만):

- `/opt/<이름>`, 명령 `/usr/local/bin/<이름>`, 설정 `/etc/<이름>/<이름>.ini`(`%config(noreplace)`, 서버 목록만, 비밀번호 없음). 서비스·데이터 없음. 시스템 python3로 동작(휠 동봉).
- `--version`을 지원한다(`mysqltop 0.1.0`). `tool_install`·`tool_update`가 설치 뒤 이것으로 확인한다.

mongosh와 같은 **비DB백업 도구**로 catalog `Tools`에 더한다. 작업은 설치·업그레이드·삭제. 엔진의 인스턴스 잠금은 잡지 않는다(DB백업과 무관). 엔진을 지우면 함께 지운다(server-edit 4.3 자동 선택).

### 2.2 datadog-agent (모니터링 agent)

rpmbuilder `datadog-agent7` 저장소. 공식 RPM을 Epoch 2로 재패키징한 것이고 설치 스크립트(`%pre`·`%preun`·`%posttrans`)도 공식 그대로다. **`/etc/datadog-agent/datadog.yaml`(API 키)은 패키지에 없다**. 없으면 서비스가 뜨지 않는다.

| 작업 | 동작 |
|---|---|
| 설치 | NEVRA 고정 설치 → `datadog.yaml`이 없으면 agent가 만든다(아래) → `systemctl enable --now datadog-agent` → `datadog-agent health`가 2분 안에 성공 |
| 업그레이드 | 설치와 같은 순서. `datadog.yaml`은 건드리지 않는다 |
| 중지·시작 | exporter와 같은 `service` Job. 하위 서비스(trace, process)는 본 서비스에 묶여 같이 멈춘다 |
| 삭제 | `disable --now` → `dnf remove`. `datadog.yaml`은 패키지 파일이 아니라 남는다 |

`datadog.yaml` 만들기 (제안):

- **API 키는 controller vault에 하나** 둔다(모든 env 공용): `dbactl datadog key set`(표준 입력, 모든 env의 admin, 감사 `datadog.key_set`). 서버별 escrow가 아니다.
- agent는 **자기에게 온 datadog-agent 설치·업그레이드 Job이 실행 중일 때만** 키를 받는다(mTLS 인증서의 agent로 확인).
- 내용: `api_key`, `site`(controller.yaml `datadog.site`, 기본 `datadoghq.com`), `hostname`(서버 이름), `tags: [env:<env>, managed_by:dba-agent]`. `dd-agent:dd-agent 0640`.
- 이미 있는 `datadog.yaml`(사람이 만든 것)은 덮어쓰지 않고 결과에 "기존 설정 유지"로 남긴다.
- 키가 없으면 ③ 요약에서 막는다: "Datadog API 키가 없습니다(dbactl datadog key set)".
- MySQL·MongoDB 수집 설정(`conf.d/mysql.d` 등)은 이번 범위 밖이다(12장 질문 8).

인벤토리: 패키지 버전, 서비스 상태, 의도한 중지를 exporter와 같은 방식으로 보낸다. 포트 응답 대신 `datadog-agent health` 결과를 쓴다. Prometheus http_sd 대상은 아니다.

## 3. 서버 화면: 패키지 보기

서버 목록에 **보기 전환**을 둔다: `상태`(지금 화면) | `패키지`(새 화면). 고른 보기는 저장된 보기처럼 브라우저에 기억한다.

```
서버          env   엔진              agent    mysql-shell  mongodb-tools  mongosh   node_exp   mysqld_exp  mongodb_exp
db-prod-01    prod  mysql 8.4.13.1    0.1.0↑   26.10.0.1    ·              ·         1.9.1      0.21.0      ·
db-stg-01     stg   mysql 8.4.13.1    0.1.0↑   26.10.0.1    ·              ·         ○ 1.9.1    중지됨      ·
db-dev-01     dev   mongodb 8.3.16↑   0.1.0↑   ·            100.20.1       2.14.3    ○ 1.9.1    ·           0.55.0
db-new-01     dev   ○ 없음            0.1.0    ·            ·              ·         ○ 1.9.1    ·           ·
```

| 칸 표시 | 뜻 |
|---|---|
| `8.4.13.1` (초록 테두리 없음) | 설치됨, 저장소 최신과 같음 |
| `8.3.16↑` (노랑) | 설치됨, 저장소에 더 새 빌드. 툴팁 `→ 8.3.17` |
| `중지됨` (회색) | 서버 수정으로 멈춤 |
| `멈춤` (빨강) | 설치됐는데 서비스가 죽어 있음(의도하지 않음) |
| `○ 1.9.1` (점선) | 설치되지 않았고 저장소에 있음. 설치할 수 있다 |
| `·` (흐림) | 해당 없음(이 서버의 엔진과 맞지 않음) |

- 칸을 누르면 그 서버의 수정 화면(`/servers/{host}/edit`)이 열리고 그 패키지 줄로 이동한다.
- 열 머리를 누르면 그 패키지의 패키지 화면(5장)으로 간다.
- 왼쪽 필터는 그대로 쓴다. 패키지 보기에서는 "패키지 상태" 필터를 더한다: `mysqld_exporter: 미설치`, `dba-agent: 업데이트 있음` 같은 조합.
- 데이터는 지금처럼 `GET /v1/agents` 인벤토리 하나에서 온다(`packages`, `latest`, `available`, `exporters`, `instances`). 새 API는 필요 없다.
- `상태` 보기를 없애지 않는 이유: DB백업·PITR·인증서·진행 중 Job은 패키지 표에 들어갈 자리가 없다. 운영자가 아침에 보는 것은 `상태`, 변경을 계획할 때 보는 것은 `패키지`다.

## 4. Job 화면을 패키지 화면으로 바꿀지 (의견)

**바꾸지 않고, 메뉴에 `패키지`를 더하는 것을 권한다.**

| | Job 화면 | 패키지 화면 |
|---|---|---|
| 질문 | "무엇이 실행됐고 어떻게 끝났나" | "어느 서버에 무엇이 어떤 버전으로 있나, 어떻게 맞출까" |
| 대상 | 모든 Job: backup, restore, restore_test, pkg_versions, install, update... | 패키지 12개 |
| 단위 | 실행 한 번 | 패키지 × 서버 |

- Job의 절반 이상은 패키지와 무관하다(backup, restore, restore_test, pkg_versions). Job 화면을 없애면 이것들을 볼 곳이 없다. 장애 분석, 감사, 진행률과 로그 보기도 Job 단위다.
- 대신 **패키지 변경을 만드는 입구를 패키지 화면과 서버 수정으로 옮긴다.** "새 Job"에서는 패키지 작업(install, update, exporter_*, tool_*, agent_update)을 빼고 backup·restore·restore_test만 남긴다. 패키지를 바꾸는 길이 두 개(새 Job / 서버 수정)면 규칙(순서, 유지관리 시간, 의도한 중지)이 한쪽에만 걸린다.
- 메뉴: `서버 | 패키지 | 변경 | Job | DB백업 | 설정 이력 | 백업정책 | 감사 로그`. `변경`은 change와 롤아웃(6장) 목록이다. 운영자는 변경에서 시작하고 필요할 때 Job으로 내려간다. (v0.5.34: `변경`·`Job` 메뉴는 패키지 메뉴의 `배포`·`실행이력` 버튼이 됐다. [webui.md](webui.md) 6.2)

## 5. 패키지 화면

### 5.1 목록 `/packages`

| 패키지 | 설치 | 최신 | 업데이트 있음 | 중지 | 멈춤 | 설치 가능 | 저장소 최신 |
|---|---|---|---|---|---|---|---|
| dba-agent | 3 | 0 | 3 | 0 | 0 | 0 | 0.1.1 |
| node_exporter | 1 | 1 | 0 | 0 | 0 | 2 | 1.9.1 |
| mysqld_exporter | 2 | 1 | 0 | 1 | 0 | 0 | 0.21.0 |

### 5.2 패키지 상세 `/packages/{name}`

```
node_exporter   저장소 최신 1.9.1 · 설치 1 · 설치 가능 2 · 해당 없음 0

버전 분포   1.9.1 ███ 1    미설치 ██████ 2

[☐] 서버        env   설치된 버전   상태       유지관리 시간   진행 중 변경
[☐] db-prod-01  prod  1.9.1        실행 중    03:00-06:00
[☑] db-stg-01   stg   —            미설치     03:00-06:00
[☑] db-dev-01   dev   —            미설치     02:00-04:30

선택 2대: [설치 ▾]  버전 [저장소 최신 ▾]   → [계속]
```

- 필터: env, 상태(설치·미설치·업데이트 있음·중지·멈춤), 버전. "업데이트 있음 모두 선택"처럼 필터 뒤 전체 선택.
- 고를 수 있는 작업은 선택한 서버들의 공통 작업만 보인다(예: 미설치 서버만 골랐으면 `설치`). 섞여 있으면 작업마다 "가능 n대 / 제외 m대"를 보여 준다.
- 버전 목록은 선택한 서버 중 한 대(env가 가장 낮은 서버)에서 `pkg_versions`로 받는다. 엔진은 저장소(메이저)가 서버마다 다를 수 있으므로 저장소가 같은 서버끼리만 버전을 고를 수 있고, 섞이면 "저장소 최신"만 가능하다.

### 5.3 요약 → 적용 → 진행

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

## 6. 실행 모델: 롤아웃 = 서버별 change의 묶음

새 실행 엔진을 만들지 않는다. **서버마다 change(item 1개)를 하나씩 만들고, 그것들을 롤아웃(rollout)으로 묶는다.** 순서, 유지관리 시간, 의도한 중지, 재확인 같은 서버 한 대의 규칙은 change가 이미 갖고 있다.

| 항목 | 규칙 |
|---|---|
| 대상 | 패키지 1개 + 작업 1개 + 서버 n대. 서버마다 change 1개(단계는 server-edit 4.1 규칙대로 1개 이상: 엔진 삭제처럼 자동 단계가 붙을 수 있다) |
| 즉시 | `max_parallel`(기본 1)만큼 동시에. env 순서를 켜면 dev가 모두 끝난 뒤 stg, 그다음 prod |
| 유지관리 시간 | 서버마다 자기 시간에 시작한다. `max_parallel`은 같은 시각에 겹치는 서버 사이에만 의미가 있다 |
| 실패 | `멈춤`(기본): change 하나가 실패·만료되면 아직 시작하지 않은 change를 모두 취소. `계속`: 다른 서버는 그대로 |
| 충돌 | 끝나지 않은 change가 있는 서버는 요약에서 "제외"(서버당 change 하나 규칙 유지) |
| 권한 | env마다 따로 판단. 하나라도 권한이 없으면 그 env 서버는 제외하고 이유를 보여 준다. prod가 포함되면 `prod`를 입력해 확인(서버가 여러 대라 서버 이름 대신 env 이름) |
| 감사 | `rollout.create`, `rollout.cancel` + 각 change의 `change.create` |

- 지금 서버 목록의 "여러 대 선택 → 업데이트 예약"은 schedules(DESIGN 5.3)로 Job을 만든다. 롤아웃이 생기면 이 버튼도 롤아웃을 만들게 바꾸고, schedules는 반복 작업(정기 업데이트 같은 cron)만 맡긴다. 한 번 하는 여러 대 작업이 두 경로(예약 / 롤아웃)로 갈라지지 않게 한다.
- 데이터: `rollouts(id, program, action, version, repo, when, max_parallel, halt_on_failure, env_order, state, created_by, created_at, message)`, `changes.rollout_id`. API `POST/GET /v1/rollouts`, `GET /v1/rollouts/{id}`, `POST /v1/rollouts/{id}/cancel`(dry_run 지원). dbactl `rollout plan|apply|list|get|cancel --program node_exporter --action install --env dev,stg --hosts ...`.
- 즉시 롤아웃의 `max_parallel`과 env 순서는 controller가 change의 `not_before`를 늦추는 대신, claim 때 "같은 롤아웃에서 진행 중인 change 수"와 "앞 env의 미완료 change 수"를 센다(schedules의 max_parallel과 같은 방식).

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
| 도구·exporter 모든 작업 | ✓ | DB백업 도구 삭제는 지금처럼 막힘 |

## 8. 화면·API 변경 요약

| 위치 | 변경 |
|---|---|
| 서버 목록 | `상태 | 패키지` 보기 전환, 패키지 상태 필터 |
| 새 메뉴 `패키지` | `/packages`, `/packages/{name}`, 롤아웃 요약·진행 |
| 새 메뉴 `변경` | change·롤아웃 목록(서버, 패키지, 상태, 시작 시각) |
| 새 Job | 패키지 작업 타입 제거(backup·restore·restore_test만) |
| API | `/v1/rollouts` 4개, web allowlist에 추가 |
| 메타DB | `rollouts`, `changes.rollout_id` |

## 9. 테스트

- 단위: 롤아웃 계획(공통 작업, 제외 이유, env별 권한, 저장소가 섞인 엔진 버전), claim 규칙(max_parallel, env 순서, 실패 시 나머지 취소) — 메모리·MySQL 저장소 둘 다.
- e2e: 가짜 agent 3대에 즉시 롤아웃(순서·동시 수), 한 대 실패 시 나머지 취소, 유지관리 시간이 다른 서버들.
- 브라우저: 서버 목록 패키지 보기 → 열 머리 → 패키지 상세 → 선택 → 요약 → 진행.
- 실습 환경: node_exporter를 미설치 2대에 롤아웃, dba-agent 0.1.1을 dev → stg → prod로.

## 10. 작업 순서

0. catalog에 mysqltop·mongodbtop(도구) 추가, 실습 환경 저장소에 rpm 추가
1. 서버 목록 패키지 보기(새 API 없음, 가장 작고 바로 쓸모 있음)
2. 패키지 목록·상세(읽기 전용)
3. 롤아웃: 저장소·claim 규칙·API·dbactl
4. 패키지 상세에서 선택 → 요약 → 진행, `변경` 메뉴
5. 새 Job에서 패키지 작업 빼기, 서버 목록 여러 대 업데이트를 롤아웃으로
6. datadog-agent: vault의 env 키, 설치·업그레이드 Job, 인벤토리(health), 실습 환경(가짜 API 키로 설치까지, 전송은 실패해도 health는 성공하는지 확인 필요)
7. 실습 환경, 문서

## 11. 범위 밖

- 패키지 두 개 이상을 한 롤아웃에(예: agent + node_exporter). 서버마다 change가 여러 item을 가질 수는 있지만, 요약 화면과 실패 처리가 복잡해진다. 필요하면 롤아웃을 두 번 만든다.
- 버전 고정 정책("prod는 node_exporter 1.9.x로 유지") 같은 선언형 관리. 3장 표가 "원하는 상태와 다른 칸"을 보여 주는 쪽으로 확장할 수 있다.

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

datadog-agent

| # | 질문 | 제안 |
|---|---|---|
| 8 | Datadog API 키 | controller vault에 하나(모든 env 공용). 설치·업그레이드 Job 동안만 agent에 내준다(2.2) |
| 9 | Datadog site | 하나. controller.yaml `datadog.site`(기본 `datadoghq.com`) |
| 10 | MySQL·MongoDB integration(`conf.d`) | 이번에는 안 한다. 패키지·서비스만 관리 |

## 13. 구현 결과 (2026-12-11)

10장 순서대로 0–7을 구현했다. 운영 절차는 [operations.md](operations.md)의 "롤아웃"·"datadog-agent".

| 항목 | 구현 |
|---|---|
| 저장소 | `rollouts` 테이블, `changes.rollout_id`(0013). claim은 change 행 → rollout 행 순서로 잠그고, 시작했으나 끝나지 않은 형제가 `max_parallel` 이상이거나(env 순서가 켜져 있으면) 더 낮은 env 형제가 끝나지 않았으면 기다린다 |
| 실패 처리 | change가 실패·만료·거절되면 시작하지 않은 형제를 모두 취소한다(`rollout halted: <host> <state>`). 사람이 change 하나를 취소한 것은 멈춤으로 보지 않는다. 모두 끝나면 롤아웃을 succeeded·failed로 닫는다. monitor도 주기적으로 정리한다 |
| API·CLI | `POST /v1/rollouts`(`dry_run`), `GET /v1/rollouts[/{id}]`, `POST /v1/rollouts/{id}/cancel`. `dbactl rollout plan·apply·list·get·cancel` |
| 웹 | 패키지 상세 선택 → `/packages/{name}/review` → `/rollouts/{id}`, `변경` 메뉴(`/changes`). 롤아웃에 속한 change는 `/changes`의 서버 변경 목록에서 뺀다 |
| datadog-agent | catalog `Monitor: true`, 계획 종류 `monitor`(exporter와 같은 Job). 키는 `global_secrets`(0014)에 봉인, `PUT /v1/datadog/key`(모든 env admin). agent는 실행 중인 datadog exporter_install·exporter_update Job에서만 `GET /v1/agents/{id}/jobs/{job}/datadog`로 설정을 받고, `/etc/datadog-agent/datadog.yaml`이 없을 때만 0640 dd-agent로 쓴다. 키가 없으면 계획에서 막는다 |

실습 환경에서 확인한 것

- node_exporter 롤아웃: dev가 끝난 뒤 prod가 시작했다. prod가 있는 롤아웃은 `--confirm prod` 없이 428.
- datadog-agent 롤아웃(가짜 키): 설치·설정 파일·서비스 시작까지 됐지만, forwarder가 403을 받아 health가 실패했다. 9장의 질문("전송이 실패해도 health는 성공하는지")의 답은 **아니다**: 키가 틀리면 설치 Job이 실패로 끝난다. 오류에는 건강하지 않은 구성 요소와 "API 키·site 확인" 힌트가 나온다. 롤아웃은 거기서 멈추고 다음 서버(stg)는 취소됐다.
- 실패한 서버의 datadog-agent는 서버 수정의 중지로 멈췄다(하위 서비스 모두 inactive).

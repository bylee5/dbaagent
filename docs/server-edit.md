# 서버 수정: 프로그램별 설치·업그레이드·삭제·중지

- 상태: v0.3 구현됨 (2026-12-11, 실습 환경 시험 반영). M7 웹 UI의 후속이다.
- 관련 문서: [DESIGN.md](DESIGN.md) 5장(Job, 예약), [webui.md](webui.md) 5.3(위험 작업 확인)·6.8(서버 상세·수정), [server-maintenance.md](server-maintenance.md)(유지관리 카드, 보류 중 표, 버전 목록), [package-view.md](package-view.md)(여러 서버: 롤아웃), [major-upgrade.md](major-upgrade.md)(메이저 업그레이드 단계).

## 1. 목표와 범위

서버 한 대에서 **프로그램마다** 무엇을 할지 고른다. 고른 작업을 한꺼번에 검토한 뒤 **즉시** 또는 **그 서버의 다음 유지관리 시간**에 실행한다.

- 프로그램: 엔진(MySQL, MongoDB), dba-agent, 도구(mysql-shell, XtraBackup(`xtrabackup84`·`xtrabackup97`: 서버 MySQL 메이저의 저장소, rpm은 `percona-xtrabackup`), mysqltop, mongodb-tools, mongosh, mongodbtop), exporter(node_exporter, mysqld_exporter, mongodb_exporter), 모니터링 agent(datadog-agent). 목록은 `change.Programs`가 catalog에서 만든다.
- 작업: 설치, 업그레이드(버전 선택), 메이저 업그레이드([major-upgrade.md](major-upgrade.md)), 삭제, 중지, 시작
- 서버마다 유지관리 시간이 있다(기본 매일 03:00~06:00, Asia/Seoul).

하지 않는 것

- 데이터 삭제. 엔진을 삭제해도 데이터 디렉터리와 설정 파일은 그대로 둔다.
- 여러 서버를 한 번에 수정하기. 여러 대는 패키지별 롤아웃으로 한다([package-view.md](package-view.md) 6).

## 2. 화면 흐름

```
서버 목록 ──(서버 이름)──▶ ① 서버 상세 ──[수정]──▶ ② 수정 ──[완료]──▶ ③ 요약·시점 선택 ──[적용]──▶ ④ 진행
                                                    ▲                    │
                                                    └──────[← 고치기]─────┘
```

| 화면 | 주소 | 내용 |
|---|---|---|
| ① 서버 상세 | `/servers/{host}` | 서버 정보, 유지관리 카드와 보류 중인 유지관리 표([server-maintenance.md](server-maintenance.md) 3·4), **프로그램 표**(설치 버전, 저장소 최신, 실행 상태), 최근 변경 10개, DB백업·파일백업·진단 카드. operator 이상이면 `수정` 버튼, 끝나지 않은 변경이 있으면 그 변경으로 가는 버튼 |
| ② 수정 | `/servers/{host}/edit` | 같은 프로그램 표에 행마다 **작업**과 **버전**을 고르는 칸. 바꾼 행은 강조. 아래에 `취소`·`완료 →` |
| ③ 요약 | `/servers/{host}/review` | 실행 순서대로 정리한 단계, 단계마다 영향(재시작, 수집 일시 중지 등)과 필요한 남은 시간, **시작 시점 선택**(즉시 / 다음 유지관리 시간), 막는 이유, 필요한 권한, prod면 서버 이름 입력, `변경 전 파일백업`(기본 켬)·`변경 전 수동 DB백업`(기본 끔, 켜면 엔진 단계 앞에 그 엔진의 수동 DB백업, [major-upgrade.md](major-upgrade.md) 11.1), 같은 동작의 dbactl 명령. `← 고치기`·`적용` |
| ④ 진행 | `/changes/{id}` | 단계별 상태와 진행률(단계마다 실행 상세로 가는 링크). 시작 전이면 "12월 11일 03:00 시작(13시간 뒤)". 끝날 때까지 3초마다 갱신. 시작 전 단계는 `남은 단계 취소` |

- 서버 목록의 서버 이름은 ①로 간다. ①에 `이 서버의 실행이력`(`/jobs?host=`) 버튼이 있다.
- ②에서 고른 내용은 ③으로 넘길 때 폼으로 보낸다. ③은 서버가 계산한 **계획(plan)** 을 보여 준다(5장 `dry_run`). 그래서 화면에 보이는 순서·권한·시각과 실제로 만들어지는 Job이 같다.
- 화면 글에서는 change를 **배포**라 부른다(webui 6.9).

### 2.1 ② 수정 화면 (예: db-stg-01, MySQL 서버)

```
db-stg-01  stg   유지관리 시간 매일 03:00~06:00 (KST)

프로그램            설치된 버전   상태    작업              버전
mysql (엔진)        8.4.13       실행 중  [업그레이드 ▾]    [8.4.13.1 ▾]
dba-agent           0.1.0        실행 중  [업그레이드 ▾]    [0.1.1 ▾]
mysql-shell         26.10.0.1    —        [유지 ▾]
mysqld_exporter     0.17.2       실행 중  [중지 ▾]
node_exporter       없음         —        [설치 ▾]          [1.9.1 ▾]

                                                [취소]  [완료 →]
```

- **작업** 칸에는 그 프로그램과 상태에서 할 수 있는 것만 나온다(3장 표). 기본값은 `유지`.
- **버전** 칸은 설치·업그레이드일 때만 켜진다. 기본은 권장 버전, 없으면 저장소 최신이다. `낮은 버전도 보기`를 켜면 다운그레이드할 수 있다(`allow_downgrade`). DB백업 도구 호환(D15)에 맞지 않는 버전은 고를 수 없게 하고, 이유를 툴팁으로 보여 준다.
- 버전 목록은 agent 인벤토리에 있는 저장소별 목록을 쓴다(최신·권장·사용 중 서버 수 표시, [server-maintenance.md](server-maintenance.md) 5). 인벤토리에 목록이 없는 저장소(아직 비어 있는 저장소, 다른 메이저의 엔진 설치)만 `pkg_versions` Job으로 묻고, `지금 다시 조회`는 모두 다시 묻는다. Job이 실패하면 인벤토리의 최신 버전 하나만 고를 수 있다.
- 엔진 설치는 저장소도 고른다. `메이저 업그레이드`는 갈 저장소를 고르고, 버전 목록은 그 저장소의 것이다(major-upgrade 6.3).
- 함께 골라야 하는 작업은 자동으로 선택하고 이유를 붙인다(예: 엔진 삭제 → 그 엔진의 exporter·도구 삭제). 서로 맞지 않는 조합(DB백업 도구만 삭제 등)은 `완료`를 막고 그 행에 이유를 쓴다.
- 서버가 오프라인이어도 수정할 수 있다. ③에 "agent가 연결되면 시작" 경고를 보여 준다.
- 유지관리 시간 바꾸기는 ①의 유지관리 카드에 있다(server-maintenance 3).

### 2.2 ③ 요약 화면

```
db-stg-01 에 다음을 실행합니다.

 1. 파일백업                                 설정 파일을 수동 파일백업으로 남김
 2. node_exporter 설치 1.9.1                 :9100 응답 확인
 3. mysqld_exporter 중지                     모니터링 수집이 멈춥니다. 알림은 울리지 않습니다
 4. mysql 업그레이드 8.4.13 → 8.4.13.1       mysqld 재시작(수 초~수 분), binlog 수집 잠시 멈춤
 5. dba-agent 업그레이드 0.1.0 → 0.1.1       agent 재시작, DB는 영향 없음

앞 단계가 실패하면 뒤 단계는 실행하지 않습니다.

시작 시점   ( ) 즉시 적용
            (●) 다음 유지관리 시간  12월 11일(목) 03:00 ~ 06:00 (13시간 뒤)
                06:00까지 시작하지 못한 단계는 취소됩니다.

필요한 권한: stg operator

dbactl change apply --host db-stg-01 --at maintenance \
  --item node_exporter:install:1.9.1 --item mysqld_exporter:stop \
  --item mysql:update:8.4.13.1 --item dba-agent:update:0.1.1
  (--item program:action[:version][@repo]. 버전에 epoch를 붙여도 된다: mysql:update:2:8.4.13.1-1.DBA.
   저장소는 엔진 설치와 메이저 업그레이드에: mongodb:install:8.3.16@mongodb83, mysql:major@mysql97)

                                   [← 고치기]  [적용]
```

- `변경 전 파일백업`이 켜져 있으면(웹·dbactl 기본, `--no-conf-backup`으로 끔) 첫 단계로 수동 파일백업(`conf_backup`)이 들어간다([conf-backup-redesign.md](conf-backup-redesign.md) 4.2).
- prod 서버면 `적용` 위에 서버 이름 입력칸이 있고, 이름을 입력해야 버튼이 켜진다(webui 5.3과 같음). 한 번 입력하면 모든 단계에 적용된다.
- 지금이 유지관리 시간 안이고 30분 이상 남았으면 두 번째 선택지는 "지금 유지관리 시간(06:00까지)"이 되고 바로 시작한다.

## 3. 프로그램과 작업

| 프로그램 | 없을 때 | 있을 때 | 규칙 |
|---|---|---|---|
| 엔진 (mysql·mongodb) | 설치 (`install`: 저장소·버전·초기 설정) | 업그레이드 (`update`), 메이저 업그레이드 (`major_upgrade`, [major-upgrade.md](major-upgrade.md)), 중지·시작 (`service`), 삭제 (`engine_remove`) | 한 서버에 MySQL과 MongoDB를 함께 둘 수 있다(한 번에 둘 다 설치해도 된다). 삭제는 4.3 |
| dba-agent | — | 업그레이드 (`agent_update`) | 삭제·중지는 없다. agent가 멈추면 다시 켤 방법이 없다 |
| DB백업 도구 (mysql-shell, mongodb-tools) | 설치 (`tool_install`) | 업그레이드 (`tool_update`) | 엔진 설치가 함께 설치하지 않는다. 엔진이 설치된 뒤에 목록에 나온다. 없으면 DB백업·DB복구를 할 수 없다. 엔진이 있으면 삭제할 수 없다. 버전은 D15 최소 버전 이상 |
| 그 밖의 도구 (percona-xtrabackup, mysqltop, mongosh, mongodbtop) | 설치 (`tool_install`) | 업그레이드 (`tool_update`), 삭제 (`tool_remove`) | 그 엔진이 있는 서버에만 |
| node_exporter | 설치 (`exporter_install`) | 업그레이드 (`exporter_update`), 중지·시작 (`service`), 삭제 (`exporter_remove`) | 모든 서버 |
| mysqld_exporter, mongodb_exporter | 설치 (`exporter_install`) | node_exporter와 같음 | 그 엔진이 있는 서버에만. 설치할 때 agent가 exporter용 DB 계정을 만든다(이미 있으면 escrow 비밀번호로 맞춤) |
| aws-cli-v2 | 설치 (`tool_install`) | 업그레이드 (`tool_update`), 삭제 (`tool_remove`) | 모든 Linux 서버(엔진과 상관없음). [package-view.md](package-view.md) 2.3 |
| amazon-cloudwatch-agent | 설치 (`exporter_install`) | node_exporter와 같음 | 모든 Linux 서버. 설정은 운영자가 `/etc/cwagent/config.json`에 둔다. 없으면 설치만 한다. 2.3 |
| datadog-agent | 설치 (`exporter_install`) | node_exporter와 같음 | 모든 서버. 설정 파일과 API 키는 [package-view.md](package-view.md) 2.2 |

- 도구·exporter도 저장소 ID 끝에 메이저가 있으면(`mongosh2`, `node-exporter1`) 메이저 업그레이드를 고를 수 있다. 갈 저장소는 `@저장소`로 붙인다([major-upgrade.md](major-upgrade.md) 6).
- 설치 가능 여부와 최신 버전은 인벤토리 `available`·`packages[].latest`로 온다.
- **중지**는 `systemctl disable --now`다. 재부팅해도 중지된 채로 남는다. **시작**은 `systemctl enable --now`이고, 상태 확인(exporter는 `/metrics` 응답, 엔진은 접속)까지 해야 성공이다.

## 4. 실행 규칙

### 4.1 변경 묶음(change)과 순서

③에서 `적용`을 누르면 controller가 **change** 하나를 만든다. change는 단계마다 Job을 하나씩 만들고, 단계를 차례대로 실행한다.

- 순서는 사용자가 정하지 않는다. controller가 아래 순서로 정렬한다(`change.order`, 같은 순위는 프로그램 이름순).
  0. 변경 전 파일백업(켜져 있으면)
  1. 엔진 시작
  2. 엔진 설치 → 엔진 업그레이드·메이저 업그레이드
  3. 도구 설치·업그레이드
  4. exporter 설치·업그레이드·시작
  5. exporter 중지·삭제, 도구 삭제
  6. 엔진 중지 → 엔진 삭제
  7. agent 업그레이드 (agent가 재시작하므로 마지막)
- 한 번에 한 단계만 실행한다. 앞 단계가 SUCCEEDED가 아니면(FAILED, EXPIRED, CANCELED) **남은 단계를 모두 취소**하고 change는 실패로 끝난다. 이미 끝난 단계를 되돌리지는 않는다.
- 같은 서버에 끝나지 않은 change가 있으면 새 change를 만들 수 없다(수정 화면에 진행 중인 change로 가는 링크).
- 실행 중인 단계는 중단하지 않는다(Job과 같음). `남은 단계 취소`는 시작 전 단계만 취소한다.
- 구현: 단계 Job에 `change_id`, `step`이 있다. agent가 Job을 가져갈 때(claim) 같은 change의 앞 단계가 모두 SUCCEEDED인 Job만 내준다. 예약 run의 `max_parallel 1`·`halt_on_failure`와 같은 방식이다.

### 4.2 시작 시점과 유지관리 시간

`not_before`·`not_after`는 모든 Job에 있는 두 시각이다(DESIGN 5.2).

| 필드 | 뜻 | 동작 |
|---|---|---|
| `not_before` | 이 시각 전에는 시작하지 않는다 | agent는 `not_before <= 지금`인 Job만 가져간다. 그 전에는 PENDING |
| `not_after` | 이 시각 뒤에는 **새로 시작하지 않는다** | 이 시각이 지난 PENDING Job은 EXPIRED. 인스턴스 잠금을 기다리는 Job도 이 시각까지만 기다린다 |

`not_after`는 **시작 마감**이다. 이미 시작한 단계는 끝까지 실행한다(패키지 교체를 중간에 끊는 것이 더 위험하다).

시작 시점

| 선택 | not_before | not_after |
|---|---|---|
| 즉시 적용 | 지금 | 지금 + 4시간 (agent가 오프라인일 때 며칠 뒤 갑자기 실행되지 않게) |
| 다음 유지관리 시간 | 다음 유지관리 시작 | 그 유지관리 끝 |

유지관리 시간이 `03:00-06:00`인 서버에서 `적용`을 누른 시각별 결과:

| 누른 시각 | 선택지 이름 | not_before | not_after |
|---|---|---|---|
| 12/10 15:00 | 다음 유지관리 시간 | 12/11 03:00 | 12/11 06:00 |
| 12/11 04:00 (2시간 남음) | 지금 유지관리 시간 | 12/11 04:00 | 12/11 06:00 |
| 12/11 05:45 (15분 남음) | 다음 유지관리 시간 | 12/12 03:00 | 12/12 06:00 |

- 시간 안인데 **30분이 안 남았으면** 다음 시간으로 잡는다.
- 자정을 넘는 `23:00-02:00`: 12/10 15:00 → 12/10 23:00~12/11 02:00, 12/11 01:00 → 바로~02:00.
- 형식은 `[요일 ]HH:MM-HH:MM`(Asia/Seoul). 요일을 빼면 매일, `sat 03:00-06:00`·`mon,thu 02:00-04:00`처럼 쓰면 그 요일에 시작하는 시간만이다(server-maintenance 13 결정 4). 시각은 UTC로 저장한다.
- 기본값은 `controller.yaml`의 `maintenance.default`(기본 `03:00-06:00`). 서버마다 바꿀 수 있다: 서버 상세의 유지관리 카드, `dbactl agent maintenance <host> [요일] HH:MM-HH:MM`(`default`면 기본값으로). 그 env의 operator 이상, 감사 `agent.maintenance`.
- 이미 만든 change는 만들 때 계산한 시각을 쓴다. 유지관리 시간을 바꿔도 움직이지 않는다.

**단계별 최소 남은 시간**(B 규칙): 단계는 `not_after`까지 아래 시간 이상 남아 있어야 시작한다. 모자라면 그 단계는 EXPIRED, 나머지는 취소된다. DB 재시작이 유지관리 시간 밖으로 밀리지 않게 한다.

| 단계 | 최소 남은 시간 |
|---|---|
| 엔진 메이저 업그레이드 | 60분 |
| 엔진 설치·업그레이드·중지·시작·삭제 | 30분 |
| 도구, exporter, agent | 5분 |

구현: 단계 Job의 `not_after`를 `끝 시각 − 최소 남은 시간`으로 넣는다. 그러면 Job의 만료(claim 때 EXPIRED)와 잠금 대기 규칙이 그대로 B 규칙이 된다. change에는 원래 끝 시각을 따로 둔다. 시간 창이 최소 남은 시간보다 짧으면 계획에서 막는다.

진행 예시(3단계, 03:00~06:00)

```
정상          03:00 1단계 시작 → 03:01 성공 → 2단계(mysql 업그레이드) → 03:06 성공 → 3단계(agent) → 03:07 성공
잠금 대기     03:01 2단계가 DB백업 잠금을 기다림 → 05:30 남은 시간 30분 미만 → 2단계 EXPIRED, 3단계 CANCELED
              1단계 결과는 남는다(되돌리지 않음)
마감 직전     05:40 2단계(엔진, 30분 필요) 차례 → 20분 남음 → EXPIRED. exporter 단계였다면 5분 규칙으로 시작
오프라인      agent가 시간 내내 연결되지 않음 → 06:00 모두 EXPIRED. 다음 날 자동으로 다시 하지 않는다
```

### 4.3 엔진 중지·삭제

- **중지**: binlog·oplog 수집과 백업정책 실행이 멈춘다. 의도한 중지이므로 "DB백업 늦음"·"PITR 지연" 문제와 알림을 띄우지 않는다(4.4). 서버 목록 엔진 칸에 `중지됨`(회색)이 나온다.
- **삭제**: 패키지만 지운다(`dnf remove`). 데이터 디렉터리, 설정, binlog·oplog 디렉터리는 남기고, 결과에 경로를 알려 준다. 조건:
  - 엔진이 중지되어 있거나 같은 change에서 먼저 중지한다. 엔진이 이미 멈춰 있어도(장애) 의도한 중지 기록이 없으면 `service stop` 단계를 넣는다: agent는 `service stop`으로 기록된 엔진만 지운다.
  - 24시간 안에 성공한 전체 DB백업이 있다. 없으면 ③에 막는 이유를 보여 준다.
  - 모든 env에서 **admin**만 할 수 있고, 서버 이름 입력이 필요하다.
  - 그 엔진의 exporter와 도구도 함께 삭제한다(2.1 자동 선택). DB백업 도구는 agent가 엔진이 있는 동안 지우지 않으므로 따로 단계를 만들지 않고 `engine_remove`가 서버 패키지와 함께 지운다.
  - rpmbuilder spec 확인(읽기만): `%preun`은 완전 삭제 때 `systemctl disable --now`만 하고, `/data/<엔진>`은 `%files`에 없어 남는다. `my.cnf`·`mongod.conf`는 `%config(noreplace)`라 바뀌었으면 `.rpmsave`, 안 바뀌었으면 지워지므로 agent가 먼저 `.removed`로 복사한다. exporter 설정(`/etc/mysqld-exporter/my.cnf` 등)도 `.rpmsave`로 남고, 다시 설치하면 `exporter_install`이 escrow로 새로 쓴다.
- install은 데이터 디렉터리가 비어 있지 않으면 거부한다(`engine/mysql/install.go`, `engine/mongodb/install.go`). 그래서 삭제한 서버에는 남은 디렉터리를 사람이 치우기 전까지 엔진을 다시 설치할 수 없다. ②는 엔진 설치를 막고 그 이유와 경로를 보여 준다. 남은 데이터로 다시 설치하는 기능(adopt)은 없다.

### 4.4 의도한 중지

- agent는 `service stop`으로 멈춘 unit을 로컬 상태(agent `state_dir`의 `stopped.json`)에 기록하고, 인벤토리에 `stopped: true`로 보낸다. `service start`가 성공하면 지운다.
- controller와 화면은 이 표시가 있으면 다음을 하지 않는다.
  - exporter: "exporter 멈춤" 문제 칩, http_sd 대상 등록(Prometheus 알림이 울리지 않게)
  - 엔진: "DB백업 늦음"·"PITR 지연" 문제 칩과 알림
- 칩은 `node_exporter 중지됨`(회색)으로 보인다. 누가 언제 멈췄는지는 툴팁에 change 링크로 보여 준다.
- 사람이 서버에서 직접 `systemctl stop`한 것은 문제로 본다.

### 4.5 권한

- 단계마다 `policy.ForJob`으로 필요한 역할과 확인 여부를 계산한다. change의 필요 역할은 그중 가장 높은 것, 확인은 하나라도 필요하면 필요하다.
- 서버 수정이 쓰는 Job 타입의 규칙: `tool_install`·`tool_remove`·`exporter_remove`·`service`는 패키지 변경과 같다(operator, prod는 확인). `engine_remove`는 모든 env에서 admin과 확인. 메이저 업그레이드는 major-upgrade.md를 따른다.
- 유지관리 시간에 실행할 때 만든 사람의 권한을 다시 확인한다(예약과 같은 규칙, DESIGN 5.3). 권한이 없어졌으면 change를 `denied`로 끝낸다(감사 `change.denied`). 자동 마이너 업그레이드(`auto`)가 만든 change는 이 확인을 건너뛴다(server-maintenance 7).

## 5. API

| API | 설명 |
|---|---|
| `POST /v1/changes?dry_run=1` | 계획만 계산: 정렬된 단계, 단계별 영향 문구, 필요한 역할·확인, 시작·끝 시각, 막는 이유, 같은 dbactl 명령. ③ 화면이 그대로 쓴다. viewer도 된다 |
| `POST /v1/changes` | 같은 입력으로 change와 단계 Job을 만든다. 감사 `change.create` |
| `GET /v1/changes/{id}`, `GET /v1/changes?host=` | change와 단계 상태 |
| `POST /v1/changes/{id}/cancel` | 시작 전 단계 취소. 감사 `change.cancel` |
| `PUT /v1/agents/{host}/maintenance` | 유지관리 시간 변경 (`{"window":"sat 03:00-06:00"}`, 빈 값이면 기본값) |

입력:

```json
{
  "hostname": "db-stg-01",
  "items": [
    {"program": "node_exporter", "action": "install", "version": "1.9.1"},
    {"program": "mysqld_exporter", "action": "stop"},
    {"program": "mysql", "action": "update", "version": "8.4.13.1"},
    {"program": "dba-agent", "action": "update", "version": "0.1.1"}
  ],
  "when": "maintenance",
  "confirm": "",
  "conf_backup": true
}
```

- `action`: `install`·`update`·`major`·`remove`·`stop`·`start`. item에는 `repo`(엔진 설치, 메이저 업그레이드), `allow_downgrade`, `settings`(엔진 설치)를 더 줄 수 있다. `when`: `now`·`maintenance`. `db_backup: true`는 아직 거부된다.
- 웹 allowlist(webui 5.1)에 위 API가 있다. 웹의 쓰기 API처럼 CSRF와 같은 출처 검사를 한다.
- dbactl: `change plan|apply|get|list|cancel`, `agent maintenance`. `change` 출력 시각은 KST다(유지관리 시간과 같은 기준).

## 6. agent 쪽 Job

| Job | params | 동작 |
|---|---|---|
| `tool_install` | `{"tool","version"}` | 저장소에서 NEVRA 고정 설치, `--version` 확인 |
| `tool_remove` | `{"program"}` | `dnf remove`. DB백업 도구는 엔진이 있으면 거부 |
| `exporter_install` | `{"exporter","version","repo"}` | mysqld_exporter·mongodb_exporter는 exporter 계정 생성 또는 비밀번호 맞춤, 설정 파일 작성, 기동 |
| `exporter_remove` | `{"program"}` | `disable --now` 후 `dnf remove` |
| `service` | `{"program","action":"stop"\|"start"}` | 4.4 기록, 엔진 중지 때는 수집·백업정책을 멈추고 인스턴스 잠금을 잡는다. 엔진 시작은 unit이 active인 것에 더해 agent 계정으로 접속될 때까지 기다린다(MySQL·MongoDB, v0.5.81: mysqld는 복구 중에도 active) |
| `engine_remove` | `{"program"}` | `service stop` 기록과 unit 멈춤 확인(인스턴스 잠금 안에서 다시) → 설정 파일을 `<파일>.removed`로 복사 → 서버 패키지와 **DB백업 도구를 한 번에** `dnf remove` → 결과에 지운 패키지와 남긴 경로(`/data/<엔진>`, keyfile, 비밀 파일, `.removed`) |
| `pkg_versions` | `{"repo"}` 또는 `{"repos":[...]}` | 저장소 하나 또는 여러 개를 한 번에 조회(②의 버전 목록) |

- 모두 rpmbuilder 패키지 이름과 catalog(`internal/catalog`)를 따른다. 패키지를 지우기 전에 rpmbuilder spec의 `%preun`·`%postun`이 데이터를 지우지 않는지 확인했다(DESIGN 11 메이저 업그레이드와 같은 확인).
- 인벤토리: 프로그램마다 `stopped`, 서비스 상태(`active`·`enabled`)를 보낸다. exporter와 엔진 모두.

## 7. 데이터 모델

메타DB 0012.

- `changes`: `id, agent_id, hostname, env, created_by, created_at, start_mode(now·maintenance), not_before, not_after, state(pending·running·succeeded·failed·canceled·expired·denied), message, finished_at, items JSON, steps JSON`. 롤아웃이 만든 change는 `rollout_id`(0013)
- `jobs`: `change_id`, `step` 열
- `agents`: `maint_window` 열(빈 값이면 기본값, 0015에서 요일을 넣으려고 64자로 늘림)
- 감사 로그: change 생성·취소·종료, 유지관리 시간 변경

## 8. 테스트

| 수준 | 내용 |
|---|---|
| 단위 | 계획 정렬·자동 선택·막는 조합(표 테스트), 유지관리 시각 계산(자정 넘김, 시간 안·밖, 30분 규칙), Job 타입 권한, change claim 순서와 실패 시 취소(메모리·MySQL 저장소 둘 다) |
| agent | Job을 가짜 dnf·systemd로 시험(`pkgjobs` 방식), 의도한 중지 기록과 인벤토리 |
| e2e | `TestServerChange`: 즉시 change가 순서대로 실행됨, 가운데 단계 실패 시 나머지 취소, 유지관리 시간 change는 시각 전에 가져가지 않음(가짜 시계). `TestServerChangeWeb`(chromedp): 상세 → 수정 → 요약 → 적용 → 진행, 화면은 `test/e2e/out/server-edit/` |
| 실습 환경 | 아래 시나리오(`test/linux/lab.sh`, 결과는 11장) |

1. db-stg-01: node_exporter 설치 + mysqld_exporter 0.17.2 → 0.21.0 + mysql 8.4.13 → 8.4.13.1, **즉시**. 단계가 순서대로 도는지, 서버 목록 칩이 바뀌는지 본다.
2. db-dev-01: mongosh 2.14.0 → 2.14.3 + mongodb_exporter 중지, 즉시. 칩이 `중지됨`(회색)이 되고 문제 목록에 안 나오는지 본다. 다시 시작한다.
3. db-prod-01: 유지관리 시간을 "지금 + 5분 ~ + 35분"으로 바꾸고 mysql 업그레이드를 **다음 유지관리 시간**으로 건다. 시각 전에는 PENDING이고, 시각이 되면 시작하는지 본다. prod라 서버 이름 입력이 필요한지도 본다.
4. 실패: 저장소에 없는 버전을 끼운 change(dbactl로 직접 만듦)가 그 단계에서 실패하고 뒤 단계가 취소되는지 본다.
5. 엔진 삭제(db-dev-01): DB백업이 24시간 넘었으면 막히는지, admin만 되는지, 데이터 디렉터리가 남는지 본다.

## 9. 작업 순서

2026-12-11에 모두 구현했다(계획·change·API·dbactl → agent Job → 웹 ①~④ → `engine_remove` → 실습 환경·문서).

## 10. 결정 (2026-12-11)

| # | 질문 | 결정 |
|---|---|---|
| 1 | 엔진 삭제 | 넣는다. 패키지만 지우고 데이터는 남긴다. admin + 서버 이름 입력 + 24시간 안 DB백업 |
| 2 | 중지가 재부팅 뒤에도 유지되는지 | 유지(`disable --now`) |
| 3 | 유지관리 시간 요일 | 매일만. 기본 03:00~06:00, 서버마다 바꿈. → 2026-12-11 바뀜: 선택적 요일([server-maintenance.md](server-maintenance.md) 13 결정 4) |
| 4 | 시간 안에 못 끝낸 단계 | 취소하고 change 실패. 다음 날로 넘기지 않는다 |
| 5 | 여러 서버 수정 | 범위 밖. 서버 목록의 여러 대 선택 + 예약. → 2026-12-11 바뀜: 패키지별 롤아웃([package-view.md](package-view.md) 6장) |
| 6 | 마감 직전 시작 | 단계별 최소 남은 시간(4.2, 엔진 30분, 나머지 5분) |

## 11. 실습 환경 시험 결과 (2026-12-11)

`sh test/linux/lab.sh deploy`로 지금 소스의 바이너리를 넣고 8장 시나리오를 돌렸다.

| # | 결과 |
|---|---|
| 1 | db-stg-01 mysql 8.4.13 → 8.4.13.1, mysqld_exporter 0.17.2 → 0.21.0, node_exporter 설치. 엔진 → exporter 업데이트 → exporter 설치 순으로 하나씩 성공 |
| 2 | db-dev-01 mongosh 2.14.0 → 2.14.3 + mongodb_exporter 중지. `stopped.json` 기록, unit inactive·disabled. 다시 시작하면 기록이 지워지고 `mongodb_up 1` |
| 3 | db-prod-01 유지관리 시간을 5분 뒤로 바꾸고 mysql 업그레이드를 걸었다. `--confirm` 없으면 428. Job은 PENDING으로 기다리다 시간 시작 시각(정각)에 시작해 66초 만에 성공 |
| 4 | 저장소에 없는 mysql-shell 버전 + node_exporter 중지: 1단계 FAILED, 2단계 CANCELED, change failed |
| 5 | db-dev-01 mongodb 삭제: exporter 삭제 → mongosh 삭제 → mongod 중지 → mongodb·mongodb-tools 삭제. `/data/mongodb`(221M), keyfile, 비밀 파일, `mongod.conf.removed`가 남았다. 패키지를 수동으로 다시 설치하고 설정을 되돌리자 같은 데이터로 다시 떴다(managed, oplog 수집) |
| + | db-stg-01 mysqld_exporter 삭제 → 다시 설치(change): escrow 비밀번호로 my.cnf를 쓰고 `mysql_up 1` |

시험 중에 고친 것(본문에 반영): `--item` 저장소 구분자를 `@`로(버전의 epoch `:`와 겹쳐서), DB백업 도구는 `engine_remove`가 함께 지움, 멈춘 엔진도 중지 단계를 넣음, dbactl 출력 시각 KST.

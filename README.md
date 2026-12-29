# dba-agent

MySQL·MongoDB 서버의 설치, 업데이트, DB백업·DB복구, 설정 파일 백업을 한곳에서 관리하는 도구입니다. DB 서버마다 agent를 두고, controller(웹 UI와 CLI)에서 작업을 내립니다.

- 대상: Amazon Linux 2023(x86_64) 위 MySQL 8.4·9.7·26.10, MongoDB 8.x·9.0
- 패키지: rpmbuilder 저장소의 DBA rpm(dnf)
- 릴리즈: [최신 버전](https://github.com/bylee5/dbaagent/releases/latest)

## 주요 기능

| 영역 | 내용 |
|---|---|
| 서버 수정(배포) | 엔진·도구·exporter·agent를 설치, 업데이트, 삭제, 중지, 시작한다. 즉시 또는 서버의 유지보수 시간에 실행하고, 첫 단계에서 설정 파일을 자동으로 파일백업한다 |
| 메이저 업그레이드 | 기존 서버에서 바로 올린다: MySQL 8.4→9.7→26.10, MongoDB 8.3→9.0(FCV는 따로), 도구·exporter. 바꾸지 않고 점검만 하는 `upgrade_check`(업그레이드 검사기, 새 버전 mysqld로 my.cnf 검사, D15 도구 호환). 데이터가 바뀌기 전 실패는 이전 메이저로 되돌림([설계](docs/major-upgrade.md)) |
| 여러 대 배포 | 패키지 하나를 여러 서버에 차례로 올린다(동시 실행 수, 실패하면 멈춤). 예약 실행과 자동 마이너 업그레이드 |
| DB백업·DB복구 | 논리 DB백업(MySQL Shell, mongodump). 자동·수동 DB백업, S3·로컬 저장, 보존 정리, binlog·oplog 수집과 시점 복구(PITR), 다른 서버로 복구, DB복구 시험(RTO 측정) |
| 파일백업 | my.cnf, mongod.conf, exporter·agent 설정 파일의 변경을 감지해 사본을 남긴다. 비밀 값은 가린다. 옵션별 비교와 파일 diff |
| 파일 복원 | 사본으로 파일을 되쓴다. 쓰기 전 형식 검사, 지금 파일을 "복원 전" 백업으로 남김, 재시작하고 실패하면 이전 파일로 되돌림 |
| 진단 수집 | 서버·엔진별 트리거(Threads_running, 복제 지연, CPU, serverStatus 경로 등)가 연속으로 넘으면 그 순간의 DB·OS 상태(processlist·InnoDB·status·currentOp·/proc 등)를 몇 십 초 모아 controller 메타DB에 남긴다. 수동 수집, 그래프·1초 단위 보기·검색, prod 쿼리 원문은 operator 이상. RainGauge 대체([설계](docs/diag.md)) |
| 웹 UI | ID·비밀번호 + TOTP 로그인, env별 역할(viewer·operator·admin), 서버·패키지·DB백업·파일백업·실행이력·감사 로그 화면 |
| 모니터링 | Prometheus http_sd, agent `/metrics`, Alertmanager 규칙, Grafana 대시보드(`dba-fleet`) |

## 화면

시험용 가짜 서버 데이터로 찍은 웹 UI입니다(`go test ./test/e2e/ -run Screenshots`, 결과는 `test/e2e/out/screenshots/`).

**서버 목록** — 서버마다 연락 상태, 엔진·agent 버전, 업데이트·문제, 마지막 DB백업과 실행 중인 작업

![서버 목록](docs/images/servers.jpg)

**서버 상세** — 유지관리 시간과 보류 중인 업그레이드, DB백업·파일백업 상태, 설치된 프로그램

![서버 상세](docs/images/server.jpg)

**서버 수정 · 배포 확인** — 고른 작업을 단계로 보여 주고, 시작 시점(즉시 또는 유지관리 시간)과 변경 전 파일백업을 정해 적용. 같은 dbactl 명령도 보여 줌

![배포 확인](docs/images/server-review.jpg)

**패키지** — 패키지별로 어느 서버에 어떤 버전이 있고 무엇을 올릴 수 있는지

![패키지](docs/images/packages.jpg)

**DB백업** — 시점 DB복구(PITR) 가능 범위와 DB백업 목록, DB복구 시험 결과

![DB백업](docs/images/backups.jpg)

**파일백업** — 설정 파일 변경 이력과 사본 사이 diff(비밀 값은 가림), 사본으로 복원

![파일백업](docs/images/config-diff.jpg)

**진단** — 트리거로 모은 수집의 status 그래프(카운터는 초당 변화량). 요약, processlist, InnoDB, lock 대기, OS, 파일, 검색 탭

![진단](docs/images/diag.jpg)

## 구성

```
[dbactl] ─unix socket─▶ [dba-controller] ◀─mTLS long-poll─ [dba-agent] ─▶ dnf (DBA rpm 저장소)
  [웹 브라우저] ─https─▶   │ 메타DB MySQL 8.4                  │        ─▶ S3 DB백업 버킷
                          │ 비밀 보관소, 내부 CA, Slack 알림     │        ─▶ 로컬 비밀 파일 (0600)
                          └─ http_sd ◀── [Prometheus · Alertmanager · Grafana]
```

| 바이너리 | 설치 위치 | 패키지 |
|---|---|---|
| `dba-agent` | 모든 DB 서버 | `dba-agent1` rpm |
| `dba-controller` | 관리 서버(controller) | `dba-controller1` rpm |
| `dbactl` | 관리 서버(운영자가 SSH로 접속해 사용) | `dba-controller1` rpm에 포함 |

- agent는 controller로 나가는 연결만 씁니다(mTLS, long-poll). DB 서버에 열어야 하는 인바운드 포트는 exporter용뿐입니다.
- agent 바이너리에는 controller 코드(CA, 비밀 보관소)가 들어가지 않습니다.
- 기본 포트: agent API 8443, 웹 UI 8444.

## 저장소 구조

```
cmd/            dba-agent, dba-controller, dbactl 진입점
internal/       agent, controller(server·store·web), api(DTO), catalog(패키지 목록), configfile 등
deploy/         설정 예시, systemd unit, monitoring(Prometheus·Alertmanager·Grafana)
packaging/      dist.sh(릴리즈 tar.gz), rpm spec
test/e2e/       controller + 가짜 agent 통합 시험, 브라우저 시험
test/linux/     AL2023 컨테이너 시험과 실습 환경(lab.sh)
docs/           설계·운영 문서
```

사용 문서: [개요](docs/overview.md) · [운영자 매뉴얼](docs/operator-manual.md) · [웹 UI 사용 가이드](docs/webui-guide.md)(화면 그림 포함)

## 빌드와 시험

Go 1.27 이상이 필요합니다.

```sh
go build ./...
go vet ./...
go test ./... -count=1 -timeout 25m
```

MySQL 메타DB 연동 시험은 시험용 MySQL이 있을 때만 돕니다.

```sh
DBA_TEST_MYSQL_DSN='root:<pw>@tcp(127.0.0.1:33306)/' go test ./... -count=1 -timeout 25m
```

## 실습 환경

docker 컨테이너 3개로 띄웁니다: controller(메타DB·S3·ClickHouse를 같은 컨테이너에), db-prod-01(MySQL·MongoDB), db-stg-01(MySQL·PostgreSQL). AL2023 systemd 컨테이너를 쓰고, docker와 go가 필요합니다. 엔진은 작은 메모리 값으로 설치하고 컨테이너마다 메모리 상한(ctl 3g, DB 2g)을 둡니다. PostgreSQL·ClickHouse·XtraBackup rpm은 rpmbuilder 결과(`../rpmbuilder/dist/al2023`)에서 복사합니다.

```sh
sh test/linux/lab.sh up       # 처음 20~30분. 끝나면 웹 주소와 임시 계정을 출력
sh test/linux/lab.sh deploy   # 지금 소스로 바이너리만 바꾸고 재시작 (모든 DB 컨테이너, 버전은 마지막 릴리즈 태그, dist/는 그대로; deploy ctl 은 controller만)
sh test/linux/lab.sh agent-rpm    # 릴리즈 뒤: 마지막 태그 소스로 dba-agent rpm을 빌드해 실습 저장소에 넣음 (웹 UI agent 업데이트로 설치)
sh test/linux/lab.sh extra up  # 복제·replica set 실습용 prod 서버 2대를 더함 (extra stop|start|down)
sh test/linux/lab.sh clickstack up  # ClickHouse를 HyperDX(ClickStack)로 보기: http://localhost:18080, 로그인 없음 (clickstack down)
sh test/linux/lab.sh info     # 접속 주소와 웹 계정
sh test/linux/lab.sh down     # 모두 지움
```

웹 UI는 https://localhost:8444 입니다. 처음 로그인하면 비밀번호를 바꾸고 OTP 앱을 등록합니다.

## 릴리즈와 rpm

```sh
VERSION=1.2.1 sh packaging/dist.sh   # dist/에 tar.gz 두 개와 SHA256SUMS
```

GitHub 릴리즈(`v<버전>` 태그)에 위 파일을 올리면, `packaging/rpm/`의 spec이 그 주소를 Source0으로 받아 rpmbuilder에서 `dba-agent1`·`dba-controller1` rpm을 만듭니다.

## 문서

| 문서 | 내용 |
|---|---|
| [DESIGN.md](docs/DESIGN.md) | 전체 설계와 변경 이력 |
| [deploy-controller.md](docs/deploy-controller.md) | controller 배포 |
| [deploy-monitoring.md](docs/deploy-monitoring.md) | 모니터링 서버 배포 |
| [operations.md](docs/operations.md) | 운영 점검: DB복구 시험, 장애 시 동작, 웹 UI |
| [mysql-ops.md](docs/mysql-ops.md) · [mongodb-ops.md](docs/mongodb-ops.md) | 엔진별 설치·업데이트·DB백업·DB복구 |
| [server-edit.md](docs/server-edit.md) · [server-maintenance.md](docs/server-maintenance.md) | 서버 수정, 유지보수 시간 |
| [package-view.md](docs/package-view.md) | 패키지 화면과 여러 대 배포 |
| [backup-redesign.md](docs/backup-redesign.md) | DB백업·DB복구·스토리지 |
| [conf-backup-redesign.md](docs/conf-backup-redesign.md) | 파일백업과 파일 복원 |
| [diag.md](docs/diag.md) | 진단 수집(트리거·수집 파일·보관·화면) |
| [webui.md](docs/webui.md) | 웹 UI |

## 알려진 제한

- MySQL 물리 DB백업(XtraBackup)은 XtraBackup rpm이 패키지 저장소에 아직 없어 고를 수 없습니다. 논리 DB백업(MySQL Shell)은 지금 씁니다.
- Windows(MSSQL), PostgreSQL, 다른 서버로 옮겨 올리는 메이저 업그레이드, 로그 수집·저장은 2차 로드맵입니다(DESIGN 11.2).

# dba-agent 개요

> 상태: 초안 · 설계 문서 v0.5.100 · dba-agent v1.8.0 (2026-12-31) 기준 · 실습 환경(컨테이너 3개, 복제 실습 때만 2대 더)에서 동작 확인, 운영 배포 전
>
> 지난 판(v0.5.92) 이후 바뀐 것: 웹에서 S3·CloudWatch 로그 출처 등록·수정(로그수집 › 수집 정책의 "출처 추가", 저장 전 "읽어 보기", v0.5.94), DMS 태스크 로그 형식 `dms_task`와 로그 그룹 이름을 서버 이름으로(v0.5.95), 등록 전에 로그 그룹·스트림·S3 접두사 찾아보기(v0.5.96), 로그 그룹을 검색 목록에서 고르기·리전 기본값 `ap-northeast-2`·원격 출처 표의 읽는 주기(v0.5.97). dba-agent v1.7.0. 그 뒤 Slack 알림을 등급 색 막대 + 제목 + 줄을 나눈 한글 본문(값은 칩)으로 바꾸고(v0.5.98), 얼럿을 종류별로 켜고 끄기·env별 최소 등급·반복 묶기를 웹 얼럿설정과 Slack 메시지에서 정하게 함(v0.5.99). dba-agent v1.8.0. 그 뒤 메타DB를 MySQL 9.7로 정하고, AWS CLI와 CloudWatch agent를 패키지에 추가(v0.5.100, 다음 릴리즈에 포함)
>
> 그 전 판(v0.5.82) 이후 바뀐 것: PostgreSQL standby 만들기·전환(v0.5.83), SQL Server 패치(CU·GDR) 적용(v0.5.84, [mssql-patch.md](mssql-patch.md)), SQL Server 설치(v0.5.85, 개발 PC 실제 설치 v0.5.86, [mssql-install.md](mssql-install.md)), 패키지 화면의 DB백업 도구 호환표(v0.5.86), 수동 패키지 변경 알림(v0.5.87), XtraBackup rpm을 rpmbuilder 저장소에 맞춰 물리 DB백업 사용 가능(v0.5.88), 웹 UI 개편(할 일 묶음 메뉴, 첫 화면 확인할 것, 서버 허브 탭, 오른쪽 상세 패널, 확인 창 하나, v0.5.89), 실습 환경을 컨테이너 3개로(v0.5.90), MySQL 테이블 시점 DB복구(v0.5.91), MySQL 수동 승격 뒤 정리(`dbactl replica backfill`, v0.5.92). 지난 것을 가리키는 화면·문서의 말을 "과거"로 통일
>
> 같은 내용을 Confluence에도 둡니다. 사용법은 [웹 UI 사용 가이드](webui-guide.md)와 [운영자 매뉴얼](operator-manual.md)에 있습니다.

## 1. 한 줄 요약

AL2023 EC2의 **MySQL·MongoDB 서버를 설치·업그레이드·DB백업·DB복구·설정 파일 관리·장애 진단·로그 수집까지 한 곳에서** 하는 도구입니다. 서버마다 agent를 깔고, 운영자는 폐쇄망 VDI에서 **웹 화면** 또는 컨트롤 서버의 `dbactl` **명령**으로 일합니다. 권한, 확인 절차, 감사로그는 웹과 명령이 같습니다.

## 2. 왜 만드나

- 서버마다 수동으로 하던 설치·업그레이드·백업 설정을 **같은 절차와 같은 기록**으로 맞춥니다.
- DB백업은 **controller가 멈춰도 agent가 계속** 뜹니다.
- 누가 언제 무엇을 바꿨는지(패키지, 설정 파일, 백업 정책) **감사로그와 Slack**으로 남깁니다. Slack 알림은 등급 색 막대 + 제목(`[CRITICAL][prod] …`) + 본문으로 보내고, 본문의 값(서버 이름, 일시, 버전, 명령어, 경로)은 칩으로 보입니다. 이모지·이미지는 쓰지 않습니다.
- prod에서 위험한 작업은 **admin 권한 + 서버 이름 직접 입력**이 있어야 실행됩니다.

## 3. 구성

클라우드(AWS, 알리바바 클라우드)마다 **컨트롤 서버** 1대와 DB 서버마다 **dba-agent**로 이뤄집니다. 컨트롤 서버에는 dba-controller, dbactl, 메타DB, 로그·쿼리를 저장하는 ClickHouse를 함께 둡니다. 서버 사이의 연결은 3.1에 있습니다.

| 구성 요소 | 하는 일 |
| --- | --- |
| **dba-agent** | DB 서버마다 1개(systemd). 인벤토리 보고, 작업(실행) 수행, 자동 DB백업, binlog·oplog 수집, exporter 관리, 설정 파일 사본, 진단 수집, 로그 읽기. 컨트롤 서버에도 하나를 두어 RDS·Aurora·EC2 업로드 로그(CloudWatch·S3)를 모든 env에서 읽음(4.6의 수집 agent) |
| **dba-controller** | API, 예약, 실행 큐, DB백업 목록·보존 계산, 비밀 보관(암호화), 내부 CA, 알림, 로그 중계. controller 1대가 prod·stg·dev를 모두 관리 |
| **메타DB · ClickHouse** | 메타DB(MySQL 9.7): 서버·작업·정책·감사로그. ClickHouse: DB 로그·슬로우·감사 쿼리·메시지·서버진단 저장. 둘 다 컨트롤 서버에 둠 |
| **dbactl / 웹 UI** | 운영자용, 폐쇄망 VDI에서만 씀. dbactl은 컨트롤 서버에 SSH로 접속해서 사용. 웹은 자체 계정(ID·비밀번호 + OTP) |
| **분석 서버** (새로 만들 시스템) | ClickHouse를 읽기만 해서 로그분석·이상탐지·진단분석. Anthropic API를 부르는 곳은 이 서버뿐 |

- agent는 controller로 **나가는 연결만** 씁니다(인바운드는 exporter 포트뿐).
- agent에는 **S3 삭제 권한이 없습니다.** DB백업 삭제는 controller만 합니다.
- 패키지는 **rpmbuilder 저장소의 rpm**을 그대로 씁니다. 저장소 ID는 메이저 번호를 따릅니다(`dba-agent1`, `dba-controller1`).
- 지표 모니터링(Prometheus·Alertmanager·Grafana)은 컨트롤 서버가 아니라 모니터링 EC2에서 돕니다(4.5).

### 3.1 AWS 아키텍처

아키텍처 그림은 Confluence 개요 페이지에만 둡니다(내부 망 구성이 드러나므로 저장소에는 올리지 않음).

클라우드마다 컨트롤 서버 하나를 두고, 로그·쿼리를 저장하는 ClickHouse도 그 서버에 함께 둡니다. 웹 UI 접속은 폐쇄망 VDI에서만 합니다. DB 서버의 agent는 컨트롤 서버로 나가는 연결(mTLS :8443)만 씁니다. 인터넷으로 나가는 곳은 Slack과 Anthropic API뿐입니다.

| 구성 | 하는 일 |
| --- | --- |
| **폐쇄망 VDI 영역** | 브라우저로 관리 웹 UI(HTTPS :8444, ID·비밀번호 + OTP)와 분석 웹 UI에 접속 |
| **(EC2) 컨트롤 서버** | dba-controller: DB 엔진·툴 설치·업그레이드, 백업, 설정 적용 Job, 롤아웃·예약·실행 큐·승인, API·비밀 보관·내부 CA·로그 중계. dbactl(운영자 CLI), 메타DB(MySQL 9.7), 관리 웹 UI :8444(설치·백업·로그수집·서버OS메트릭수집). Slack으로 얼럿(색 막대·제목·본문, 이모지 없음)<br>dba-agent: S3 로그 버킷에서 수집, CloudWatch Logs에서 로그 수집. 읽은 로그를 ClickHouse에 INSERT<br>로그/쿼리 저장(ClickHouse): DB 로그·슬로우·감사 쿼리·메시지·서버진단 저장. 원문 + 지문(fingerprint)·digest, env별 데이터베이스, 보존 TTL. dba-controller(로그 중계·진단 행)와 dba-agent(S3·CloudWatch 로그)가 INSERT |
| **(EC2) DB 서버 × N** | dba-agent: 설치·업그레이드·백업·설정 적용·수집(쿼리, 메시지). DB 엔진·관련 툴(MySQL, MongoDB, exporter 등). 로그는 agent → 중계, CloudWatch agent → CloudWatch Logs |
| **S3** | rpm/msi 레포지토리 버킷(yum · mysql · mongodb 등), DB백업 버킷(SSE-S3 기본, KMS 선택. agent는 PutObject만, 삭제 권한 없음), 로그 버킷(EC2·RDS가 올린 로그. 컨트롤 서버의 dba-agent가 읽음) |
| **CloudWatch Logs** | `/aws/ec2/instance/{host}/{type}`, RDS·Aurora 로그, DMS 태스크 로그(로그 그룹 = DMS 인스턴스 이름). 컨트롤 서버의 dba-agent가 읽어 ClickHouse에 INSERT |
| **(EC2) 분석 서버** (새로 만들 시스템) | 컨트롤 서버의 ClickHouse를 analyzer 계정으로 읽기만 함. 로그분석 → 이상탐지·진단분석·얼럿 요약, 웹 UI(이상탐지·진단 설정과 보기). Anthropic API(요약 요청, prod 로그 원문 포함)를 부르는 곳은 이 서버뿐. Slack으로 얼럿(색 막대·제목·본문, 이모지 없음) |
| **인터넷 영역** | Slack: 컨트롤 서버와 분석 서버가 얼럿(색 막대·제목·본문, 이모지 없음)을 보냄. Anthropic API: 분석 서버만 부름 |
| **다른 AWS 계정·VPC의 DB 서버** | PrivateLink(권장) 또는 TGW·피어링으로 컨트롤 서버 :8443에 연결. 엔드포인트 이름을 `controller.yaml` `server_names`와 그 서버의 `agent.yaml` `controller_url`에 둠. 그 계정의 DB백업 버킷 정책에 컨트롤 서버 역할(목록·읽기·삭제)을 허용. dba-agent 없는 서버의 원격 로그는 지금 같은 계정만 읽음(다른 계정은 assume-role 읽기를 새로 만들어야 함) |

## 4. 할 수 있는 일

### 4.1 서버·패키지 (메뉴: 서버, 패키지)

- 서버 한 대의 프로그램(MySQL, MongoDB, exporter, 도구, AWS CLI, datadog-agent, CloudWatch agent)마다 **설치 · 업그레이드 · 삭제 · 중지 · 시작**을 골라 **배포** 하나로 실행합니다.
    - 시점: **즉시** 또는 그 서버의 **유지관리 시간**(기본 매일 03:00–06:00 KST).
    - 단계별로 하나씩 실행하고, 한 단계가 실패하면 남은 단계는 취소됩니다.
    - **변경 전 파일백업**(기본 켬): 배포의 1단계로 그 서버의 설정 파일을 사본으로 남깁니다.
- **롤아웃**: 패키지 하나를 여러 서버에 순서대로(dev → stg → prod) 겁니다.
- **자동 마이너 업그레이드**: 서버별로 켜면 유지관리 시간에 권장 버전으로 올립니다.
- **메이저 업그레이드**: MySQL 8.4 → 9.7 → 26.10, MongoDB 8.3 → 9.0(한 번에 한 단계), PostgreSQL(`pg_upgrade --link`). 먼저 `upgrade_check`(점검만)를 돌리고 배포 단계로 `major`를 겁니다. 변경 전 수동 DB백업을 단계로 넣을 수 있습니다. prod는 admin.
    - 복제 중인 서버는 **순차 메이저 업그레이드**(4.8)로 replica(SECONDARY)부터 올리고 전환한 뒤 원본을 올립니다.
- **SQL Server 패치·설치**(Windows): 서버 상세의 "SQL Server 패치" 카드에서 CU·GDR을 점검·적용하고([mssql-patch.md](mssql-patch.md)), SQL Server가 없는 서버는 "SQL Server 설치" 카드에서 사내 표준으로 설치합니다([mssql-install.md](mssql-install.md)). 패키지 화면에 서버마다 빌드와 추천 패치를 보이는 표가 있습니다.
- **DB백업 도구 호환표**: 패키지 화면의 mysql·mongodb 상세에서 엔진 버전마다 맞는 DB백업 도구 규칙을 봅니다(보기만, 바꾸기는 `dbactl compat set`).

### 4.2 DB백업·DB복구 (메뉴: DB백업, DB복구, 스토리지, 백업정책)

| 항목 | 내용 |
| --- | --- |
| 방식 | 논리: MySQL Shell(`dumpInstance`/`loadDump`), MongoDB `mongodump`/`mongorestore`. 물리: XtraBackup(서버 MySQL 메이저와 같은 rpmbuilder 저장소 `xtrabackup84`·`xtrabackup97`, 전체+증분). MySQL 메이저 업그레이드가 XtraBackup도 함께 옮김 |
| PITR | MySQL binlog, MongoDB oplog(5분 단위)를 계속 수집 → 최근 7일 안의 시점으로 DB복구 |
| 자동 DB백업 | 서버별 백업정책(실행 시각 cron, 일·주·월 보존). 새 서버는 기본 꺼짐 |
| 수동 DB백업 | 메모 필수, 지울 때까지 보관 |
| 저장 위치 | S3 기본 버킷 · 이름 붙인 S3 저장소 · 서버 로컬(`/backup`) · 둘 다 |
| 보존 | GFS(기본 일 7 · 주 4 · 월 12). controller가 매일 계산해 삭제. 로컬은 엔진마다 용량 상한(`local_max_gb`) |
| DB복구 | new-host · in-place · partial(스키마·테이블) · PITR. 실행 전 사전 확인 |
| 테이블 시점 DB복구 | MySQL partial + 시점: 논리 DB백업에서 고른 테이블만 불러온 뒤 binlog에서 그 테이블의 행 변경만 시점 직전까지 다시 적용하고 검증합니다(pt-binlog-backfill, 서버에 설치 필요, [mysql-ops.md](mysql-ops.md) 4). 서버 전체를 되돌리지 않습니다 |
| DB복구 검증 | 시험 서버에 주 1회 `restore_test`로 실제 DB복구, 걸린 시간 측정, 목표 초과 시 알림 |
| 다른 환경 DB복구 마스킹 | prod DB백업을 stg·dev 서버에 복구할 때 마스킹 규칙 묶음 또는 `마스킹 없이 복구`(감사로그에 남음)가 필수. 복구한 같은 실행 안에서 개인정보 컬럼을 바꿉니다(해시·고정값·지우기 등). 규칙 묶음은 DB복구 화면의 '규칙 묶음 보기·고치기'(`/masks`)에서 관리, prod admin만 저장 ([masking.md](masking.md)) |
| replica에서 DB백업 | MySQL replica에서 논리 DB백업을 하면 덤프 동안만 SQL 스레드를 멈춰 잠금 없이 일관된 DB백업을 만듭니다. 그동안 복제 알림은 보내지 않습니다 |

**기본 목표 (논리 DB백업 기준, restore_test 실측으로 확정 예정)**

|  | MySQL | MongoDB |
| --- | --- | --- |
| RPO | 5분 이하 | 5분 이하 |
| PITR 기간 | 최근 7일 | 최근 7일 |
| RTO ~500GB | 4시간 이하 | 4시간 이하 |
| RTO 500GB~1TB | 8시간 이하 | 12시간 이하 |
| RTO 1~3TB | 24시간 (best effort) | 24시간 이상 가능 (best effort) |

### 4.3 파일백업 (메뉴: 파일백업, 백업정책 › 파일백업)

엔진 설정 파일(my.cnf, mongod.conf)과 설치된 패키지(exporter, datadog-agent, dba-agent, prometheus 등)의 설정 파일을 관리합니다.

- **자동 파일백업**: 정책 주기(기본 5분)마다 비교해서, 바뀌면 사본을 남깁니다. 누가 바꿨는지(실행 ID 또는 **직접 수정**)를 함께 기록하고, 직접 수정은 Slack으로 알립니다.
- **수동 파일백업**, **비교**(옵션별·파일 diff), **파일 복원**(쓰기 전 검사, "복원 전" 사본, 재시작 실패 시 되돌림).
- 비밀 값(`password`·`secret`·`token`·`api_key`)은 `***`로 가린 뒤 올립니다.

### 4.4 서버진단 (메뉴: 서버진단)

RainGauge(pt-stalk)를 대신합니다. 서버·엔진마다 정책(기본 꺼짐)으로 트리거를 1초마다 보고, N번 연속 넘으면 DB·OS 상태를 모아 올립니다. 수동 수집(`지금 수집`)도 됩니다. prod 수집 상세(쿼리 원문)는 operator 이상만 봅니다.

2026-12-24에 서버진단을 **수집 관점**으로 바꿨습니다(D6 구현함, [diag.md](diag.md) v2.0).

- 트리거·수집·정책·안전장치는 dba-agent에 그대로 둡니다.
- 모은 것은 ClickHouse에 원본 묶음과 세션·status·OS 행으로 저장합니다(메타DB에는 정책만). 세션 쿼리에도 fingerprint·digest가 붙습니다.
- 보존 기본 30일(실패한 수집은 7일), 전체 상한 기본 100GiB입니다. ClickHouse가 없으면 서버진단은 꺼집니다.
- 요약·그래프·증상 안내·비교 화면은 지우고 원문 보기·검색·내려받기만 남겼습니다. 해석은 분석 서버의 추후 과제입니다.

### 4.5 모니터링과 얼럿

- Prometheus(모니터링 EC2) + exporter(node, mysqld, mongodb, postgres, windows, sql). 알림은 Alertmanager → Slack, Grafana 대시보드는 **dba-fleet**입니다. 로컬 보존은 30일이고, 길게 둘 때는 Thanos로 객체 저장소에 원본 90일·5분 1년·1시간 3년을 둡니다(선택, [metrics-longterm.md](metrics-longterm.md)). Datadog도 같은 지표를 따로 수집합니다.
- **수동 패키지 변경 알림**: 인벤토리(5분마다)에서 dba-agent의 실행 없이 바뀐 패키지를 찾아 Slack으로 알립니다(prod warning, 그 밖 info). 모든 패키지 변경은 감사로그 `package.changed`에 남습니다.
- **얼럿로그**: controller가 Slack으로 보낸 알림마다 결과(보냄·실패·채널 없음 등)를 남깁니다. 웹 '얼럿로그', `dbactl alert list`, 90일 보관. Prometheus(Alertmanager) 알림은 여기에 남지 않습니다.
- **얼럿 조절**: 알림이 너무 많지 않도록 env마다 종류별 켜기·끄기, 최소 등급, 반복 묶기(30분·6시간·1일·1주일 등, 기본 30분)를 정합니다. 웹 얼럿설정, `dbactl alert rule`, 그리고 Socket Mode를 켜면 Slack 메시지의 목록에서 바꿉니다. 보내지 않은 알림도 얼럿로그에 남습니다.
- **얼럿 요약**: 서버가 지정된 warning·critical 알림마다, 그 서버의 알림 전 30분·뒤 2분 로그를 모델(기본 `claude-opus-5-5`)이 읽고 요약해 알림의 Slack 스레드에 답글로 붙입니다(같은 서버는 10분에 한 번). 기본 꺼짐입니다(`log.summary.enabled: true`와 모델 API 키가 있어야 켜짐). 앞으로는 분석 서버의 일로 옮길 예정입니다.

### 4.6 로그 수집 (메뉴: 로그수집)

DB·OS 로그를 **ClickHouse**에 모아 저장하고 원문을 찾아 봅니다. 2026-12-24에 범위를 **수집·저장**으로 좁혔습니다(C1~C3 구현함).

- 모든 행에 원문과 함께 **fingerprint**(값을 `?`로 바꾼 문장, pt-fingerprint 규칙)와 **digest**(fingerprint의 MD5, 32자리 16진수. pt-query-digest의 query ID와 같은 값)를 둡니다.
- 웹은 수집 현황·수집 정책·로그 조회·저장소 네 탭입니다.
- 패턴 묶기·이상 탐지·원인 분석·AI 요약은 따로 만들 로그 분석 시스템(분석 서버)의 추후 과제입니다([log-collection.md](log-collection.md) 16장).

| 출처 | 읽는 것 | 누가 읽나 |
| --- | --- | --- |
| dba-agent가 있는 서버 | MySQL error·slow·general·audit, mongod log, OS journal, binlog·oplog 변경 요약 | 그 서버의 agent |
| RDS·Aurora (MySQL·PostgreSQL·MSSQL) | CloudWatch로 내보낸 error·slow·general·audit 등 | 수집 agent |
| dba-agent가 없는 EC2 서버 | CloudWatch 그룹 `/aws/ec2/instance/{hostname}/{type}`, 또는 백업 버킷에 올린 파일 | 수집 agent |
| 따로 정한 S3 버킷·CloudWatch 로그 그룹 (DMS 태스크 로그 등) | 웹 "출처 추가"에서 고른 버킷·접두사, 로그 그룹 | 수집 agent |

- 데이터베이스는 env마다 따로(`dba_logs_prod`·`_stg`·`_dev`), 로그 수집은 서버마다 정책으로 켭니다(기본 꺼짐).
- binlog·oplog에서 테이블별 쓰기량과 **보안 사건**(권한 변경, DROP, 계정 추가 등)을 뽑습니다. 비밀번호는 지웁니다.
- 네 엔진의 로그인 실패를 `FAILED_CONNECT`로 맞춰 저장합니다. 급증 알림은 있으나 C3부터 기본 꺼짐입니다.
- prod의 쿼리 원문은 prod operator 이상만 봅니다(감사 `log.view`).
- S3·CloudWatch 출처는 그 env의 admin이 웹 수집 정책의 "출처 추가"로 등록합니다(v1.7.0). 수집 agent가 읽은 로그 그룹 목록에서 검색해 고르고, 저장 전에 "읽어 보기"로 처음 몇 줄이 어떻게 나뉘는지 봅니다. DMS 태스크 로그는 형식 `dms_task`, 서버 이름은 로그 그룹 이름(DMS 인스턴스 이름)에서 따옵니다. 원격 출처는 정해진 주기(CloudWatch 30초, S3 60초 기본)마다 읽으며 실시간이 아닙니다.

| 단계 | 내용 | 상태 |
| --- | --- | --- |
| L0~L1 | ClickHouse 스키마·계정, 로컬 Linux 로그, 중계 | 완료 |
| L2 | RDS·Aurora·EC2 업로드(CloudWatch·S3), 수집 agent | 완료. 실제 AWS 확인 남음 |
| L3 | binlog·oplog 변경 요약, 보안 사건 | 완료 |
| L4 | 웹 '로그수집' 화면, 검색 명령, 로그인 실패 급증 알림 | 완료 |
| L5 | 얼럿에 AI 요약 답글 | 완료(기본 꺼짐). 실제 Slack·모델 API 확인 남음 |
| C1~C3 | fingerprint·digest, 웹 4탭, 분석 기능 정리 | 완료. 실습 환경에서 digest 저장과 웹 4탭 확인(2026-12-24) |
| L6 | Windows 로컬(MSSQL·이벤트 로그) | 완료(v0.5.70). 실제 Windows Server 확인 남음 |
| 웹 원격 출처 | S3·CloudWatch 출처 양식, 로그 그룹 검색 목록, DMS 태스크 로그 | 완료(v0.5.94~v0.5.97, v1.7.0). 실습 S3로 확인, 실제 CloudWatch·DMS 로그 확인 남음 |

### 4.7 설정 적용 (서버 상세 › 설정 적용)

DB 엔진 설정을 바꾸고 실행 중인 서버에 반영합니다([config-apply.md](config-apply.md)).

| 엔진 | 쓰는 곳 | 바로 반영 | 재시작이 필요한 것 |
| --- | --- | --- | --- |
| MySQL | my.cnf `[mysqld]` | `SET GLOBAL` | 그 밖의 옵션 |
| PostgreSQL | `conf.d/zz-config-apply.conf` | reload | `shared_buffers`·`max_connections` 등 |
| MongoDB | mongod.conf(점 표기 키) | `setParameter`·로그·프로파일 | 그 밖의 키 |
| MSSQL | `sp_configure` | `RECONFIGURE` | `user connections` 등(SQL Server Agent도 함께 재시작) |

- 재시작은 **재시작 허락**을 켠 경우에만 하고, 그때는 서버 이름 입력이 필요합니다. 허락하지 않으면 재시작이 필요한 값은 거절합니다.
- 경로·포트·복제·보안처럼 서버를 망가뜨릴 수 있는 설정은 막습니다. 실패하면 바꾼 값을 되돌립니다.
- 바꾼 값은 파일백업 이력에 실행 ID와 함께 남습니다.
- 같은 엔진 서버를 여럿 고르면 **롤아웃**으로 dev → stg → prod 순서로 겁니다.
- 프리셋 `mysql-audit`(감사 로그 켜기)가 있습니다.

### 4.8 이중화 (명령: `dbactl replica`)

자동 failover는 하지 않습니다. 사람이 계획해서 거는 작업만 합니다([ha.md](ha.md)).

| 기능 | MySQL | MongoDB | PostgreSQL |
| --- | --- | --- | --- |
| 복제 상태 보기·알림(서버 목록 칩, 서버 상세 카드, 멈춤·지연 Slack) | 됨 | 됨 | 됨 |
| replica 만들기·멤버 추가(`replica setup`) | DB백업 → DB복구 → 복제 시작 | 새 멤버를 initial sync | `pg_basebackup` → streaming standby |
| 계획된 전환(`replica switchover`) | 쓰기 멈춤 → 따라잡기 → 승격, 실패하면 되돌림 | 대상 priority를 올리고 stepDown | 깨끗이 멈춤 → WAL 확인 → 승격, 과거 원본은 복사 없이 standby로 |
| 멤버 제거(`replica remove`) | — | PRIMARY·과반 잃는 제거는 거절 | — |
| 순차 메이저 업그레이드(`replica upgrade`) | replica → 전환 → 과거 원본 → 복제 다시 | SECONDARY 모두 → 전환 → 과거 PRIMARY | 없음(같은 서버 `pg_upgrade`) |
| 수동 승격 뒤 정리(`replica backfill`) | 과거 원본에만 남은 트랜잭션을 찾아 충돌을 비교하고, 충돌이 없으면 새 원본에 적용 | — | — |

- 여러 서버에 걸친 작업은 실행(Job)을 앞 실행이 끝나야 시작하도록 묶어서 만들고, 하나가 실패하면 뒤는 취소됩니다.
- 복제 계정 비밀번호는 controller vault에 두고, 실행마다 그 서버의 키로 암호화해 넘깁니다.
- 전환 동안 쓰기는 몇 초 멈춥니다. 시험한 전환은 8~10초였습니다.
- 원본이 죽어 replica를 수동으로 승격한 뒤에는 과거 원본을 `super_read_only=ON`으로 띄우고 `replica backfill`로 먼저 비교만 합니다. 충돌이 없을 때만 `--execute`로 적용하고, 과거 원본은 `replica setup`으로 다시 만듭니다([ha.md](ha.md) 7.8).

### 4.9 DB 계정 비밀번호 (명령: `dbactl credential`, 웹: 서버 상세)

- **교체**: agent·exporter·복제 계정 비밀번호를 새로 만들어 DB와 서버 비밀 파일, controller vault에 함께 바꿉니다. 수동 또는 주기(기본 꺼짐) ([credential-rotate.md](credential-rotate.md)).
- **복원·재설정**: 서버 비밀 파일이 망가지면 vault 값으로 되돌리고, vault 값도 틀리면 인증 없는 임시 기동으로 다시 정합니다. vault는 passphrase로 여는 봉인 모드를 고를 수 있습니다([credential-reset.md](credential-reset.md)).

## 5. 권한과 안전 규칙

- 역할: **viewer · operator · admin**, 환경별로 따로 줍니다(예: dev operator, prod viewer).

| 작업 | dev | stg | prod |
| --- | --- | --- | --- |
| 설치·마이너 업그레이드 | operator | operator | operator + 서버 이름 입력 |
| 메이저 업그레이드 | operator + 입력 | operator + 입력 | **admin** + 입력 |
| DB복구 in-place | operator + 입력 | operator + 입력 | **admin** + 입력 |
| 파일 복원 | operator | operator | **admin** + 입력 |
| 설정 적용 | operator | operator | **admin** + 입력 |
| 설정 적용(재시작 허락) | operator + 입력 | operator + 입력 | **admin** + 입력 |
| replica 만들기·전환·멤버 제거·순차 업그레이드 | operator(업그레이드는 + 입력) | operator(업그레이드는 + 입력) | **admin** + 입력 |
| MySQL 수동 승격 뒤 정리(비교만) | operator | operator | operator |
| MySQL 수동 승격 뒤 정리(`--execute` 적용) | operator | operator | **admin** + 입력 |
| SQL Server 패치·설치 | operator | operator | **admin** + 입력 |
| SQL Server 패치 자동 재부팅·경로 변경(GDR → CU) | admin | admin | **admin** + 입력 |
| 마스킹 규칙 묶음 저장·삭제 | | | **prod admin**만 |
| 자동 DB백업·파일백업 끄기 | operator | operator | **admin** |
| 수동 백업 삭제 | operator | operator | **admin** |
| 로그 수집 정책 | operator | operator | operator |
| 얼럿설정(웹·dbactl. Slack 메시지의 목록은 채널의 누구나) | operator | operator | operator |
| 원격 로그 출처 등록(RDS·EC2·업로드) | 모든 env의 admin |  |  |
| S3·CloudWatch 로그 출처 등록(웹 "출처 추가") | admin | admin | admin |
| prod → stg/dev DB복구 | admin만 |  |  |
| dev/stg → prod DB복구 | **금지** |  |  |

- DB 접속 비밀번호는 서버의 `/etc/dba-agent/secrets/`(root 0600)에 두고, controller에 암호화 사본을 보관합니다. 웹에서는 비밀을 조회할 수 없습니다.
- 모든 변경은 **감사로그**(웹: 감사로그 메뉴, 명령: `dbactl audit list`)에 남습니다.

## 6. 화면 메뉴

`확인할 것 | 서버 | 변경(패키지 · 배포 · 실행이력) | 백업(DB백업 · DB복구 · 파일백업 · 백업정책 · 스토리지) | 모니터링(얼럿로그 · 로그수집 · 서버진단) | 관리(시스템 · 감사로그 · 마스킹 · 얼럿설정)`

- 위 줄에서 묶음을 고르면 그 아래 줄에 하위 메뉴가 나옵니다. 백업정책 안에는 `DB백업 · 파일백업 · 예약` 보기가 있습니다.
- 첫 화면 `확인할 것`은 시스템 이상, 서버 문제 종류별 카드, 최근 24시간 critical·warning 얼럿을 모아 보입니다.
- 서버 상세와 서버 한 대로 거른 목록에는 같은 탭 막대(`개요 · 수정 · DB백업 · 파일백업 · 실행이력 · 로그 · 진단 · 얼럿 · 감사`)가 있습니다. 실행이력·DB백업·얼럿로그·감사로그는 줄을 누르면 오른쪽 패널에 상세가 열리고, 위험 작업은 모두 같은 확인 창으로 묻습니다.

- 화면 용어: change → **배포**, Job → **실행**, 백업 → **DB백업**, 복구 → **DB복구**, conf 백업 → **파일백업**
- 화면별 사용법은 [웹 UI 사용 가이드](webui-guide.md), 명령과 절차는 [운영자 매뉴얼](operator-manual.md)에 있습니다.

## 7. 진행 상황

| 단계 | 상태 |
| --- | --- |
| M0~M7 (설계, 골격, 패키지·메트릭, MySQL, MongoDB, 운영 강화, 설정 추적, 웹 UI) | 구현 완료, 실습 환경 확인 |
| M8 서버진단 | 구현 완료. D6(ClickHouse 저장·해석 화면 정리) 완료, 실습 환경에서 수집·저장·검색·내려받기와 웹 화면(수집 목록, 상세의 파일·검색 탭) 확인(2026-12-24) |
| 백업 재설계(자동·수동, 저장 위치, 물리·증분, 로컬 용량 상한) | 구현 완료. XtraBackup을 rpmbuilder 패키지(`xtrabackup84`·`xtrabackup97`)에 맞춰 물리 DB백업을 쓸 수 있음(v0.5.88) |
| 파일백업 1~4단계 + 로컬 용량 상한 | 구현 완료. 파일 복원의 쓰기·재시작 경로는 실제 서버 확인 남음 |
| 메이저 업그레이드 1차 | 구현 완료 |
| 메이저 업그레이드 2차 | 변경 전 수동 DB백업, dba-agent 메이저 교체 구현(v0.5.75). 복제 순차 업그레이드는 이중화에서 구현(MySQL v0.5.81, MongoDB v0.5.82). 새 서버로 옮겨 올리는 방식은 수동 절차 |
| 이중화 연동 | 구현(v0.5.76~v0.5.83, v0.5.92): 복제 상태·알림, MySQL replica 만들기·전환, MongoDB 멤버 추가·제거·전환, PostgreSQL standby 만들기·전환, replica에서 DB백업, MySQL·MongoDB 순차 메이저 업그레이드, MySQL 수동 승격 뒤 정리(v0.5.92). 실습 환경에서 모두 확인. 자동 failover는 하지 않음 |
| 테이블 시점 DB복구 | 구현(v0.5.91, [mysql-ops.md](mysql-ops.md) 4): MySQL partial + 시점, pt-binlog-backfill(rpmbuilder `pt-binlog-backfill0`). 실행 상세에 다시 적용한 행 변경 수와 검증 결과가 보임(v0.5.92) |
| 다른 환경 DB복구 마스킹 | 구현(v0.5.77, MSSQL·규칙 묶음 화면 v0.5.79). prod → stg/dev 복구는 마스킹 규칙 묶음 또는 `no_mask` 필수 |
| 얼럿로그 | 구현 완료. 수동 패키지 변경 알림(v0.5.87). Slack 알림 형식을 색 막대·제목·줄 나눈 한글 본문으로(v0.5.98). 종류별 켜기·끄기·최소 등급·반복 묶기와 Slack 메시지에서 바꾸기(v0.5.99, v1.8.0, 실제 Slack의 Socket Mode 확인 남음) |
| 웹 UI 개편 | 구현(v0.5.89, [webui.md](webui.md) v0.4): 할 일 묶음 메뉴, 첫 화면 확인할 것, 서버 허브 탭, 오른쪽 상세 패널, 확인 창 하나, 화면 낱말 표 |
| 로그 수집 | L0~L5 완료. C1~C3(fingerprint·digest, 웹 4탭, 분석 기능 정리) 완료, 실습 환경에서 digest 저장과 웹 4탭(수집 현황·수집 정책·로그 조회·저장소) 확인(2026-12-24). L6(Windows 로컬) 완료(v0.5.70). 웹에서 S3·CloudWatch 출처 등록과 DMS 태스크 로그(v1.7.0) |
| 클라우드별 아키텍처 | AWS·알리바바 클라우드 각각 컨트롤 서버 1대. 알리바바는 OS 지원, OSS 자격 증명, SLS 읽기 확인·추가 필요 |
| Windows(MSSQL) | 구현 완료(v0.5.70, [windows-mssql.md](windows-mssql.md)): Windows 서비스·설치 스크립트·자체 업데이트, `mssql_adopt`, 네이티브 DB백업·로그 백업(PITR)·DB복구(rename 포함), windows_exporter·sql_exporter, L6 로그. 이 PC의 SQL Server 컨테이너로 확인. **실제 Windows Server·MSI 설치는 운영 배포 때 확인**. CU·GDR 패치 적용 v0.5.84(실제 적용 확인 전), 엔진 설치 v0.5.85(개발 PC에서 2019 Developer 실제 설치 확인 v0.5.86, 실제 Windows Server 확인 전) |
| 비밀번호 교체 | 구현 완료(v0.5.71, [credential-rotate.md](credential-rotate.md)): MySQL·MongoDB·MSSQL·PostgreSQL, 수동(웹·dbactl)과 주기 교체(기본 꺼짐). 실습 환경 db-stg-01(MySQL)·db-dev-01(MongoDB)에서 확인(2026-12-25) |
| 비밀 복원·재설정·vault 봉인 | 구현 완료(v0.5.73, [credential-reset.md](credential-reset.md)): `secret_restore`(vault 값으로 서버 비밀 파일 복원), `credential_reset`(vault도 틀렸을 때, MySQL·MongoDB는 인증 없는 임시 기동), vault `sealed` 모드(passphrase로 unseal). 실습 환경에서 확인(2026-12-25) |
| PostgreSQL | 구현 완료(v0.5.72, [postgresql.md](postgresql.md)): 설치·업데이트, physical(`pg_basebackup`)·logical(`pg_dump`) DB백업, WAL 전송과 시점 복구, DB 단위 partial 복구, 비밀번호 교체, 서버 로그 수집, postgres_exporter, 서버진단·복제 상태·메이저 업그레이드(`pg_upgrade --link`, v0.5.78). PostgreSQL 17 컨테이너와 실습 환경 db-dev-01(PostgreSQL 19.0 rpm)에서 확인(2026-12-25) |
| 설정 적용 | 구현 완료(v0.5.74·v0.5.79·v0.5.81·v0.5.82, [config-apply.md](config-apply.md)): MySQL·PostgreSQL·MongoDB·MSSQL, 웹 화면, 여러 서버 롤아웃, MSSQL 재시작(SQL Server Express에서 실제 재시작 확인) |
| 지표 장기 보관 | 구현(v0.5.78, [metrics-longterm.md](metrics-longterm.md)): Thanos 설정·알림, 실습 S3에서 동작 확인. **운영 설치용 `thanos0` rpm은 rpmbuilder에 아직 없음** |
| 운영 배포 | 예정 |

**2차 (순서)**: 비밀번호·vault(v0.5.71·v0.5.73) → 설정 적용(v0.5.74~v0.5.82) → 메이저 업그레이드 2차(v0.5.75) → 이중화 연동(v0.5.76~v0.5.83) → 다른 환경 DB복구 마스킹(v0.5.77·v0.5.79) → 지표 장기 보관(v0.5.78, Thanos 패키지 대기). Windows(MSSQL)는 v0.5.70, PostgreSQL은 v0.5.72에 구현했습니다. **모두 구현됨.** 남은 것: rpmbuilder 패키지(thanos0, PostgreSQL 다음 메이저). 로그분석·진단분석은 분석 서버로 따로 만듭니다.

## 8. 자세한 문서

- [webui-guide.md](webui-guide.md), [operator-manual.md](operator-manual.md): 웹 UI 사용 가이드, 운영자 매뉴얼
- [DESIGN.md](DESIGN.md): 전체 설계와 변경 이력
- [operations.md](operations.md): 운영 절차
- [webui.md](webui.md): 화면 설계
- [backup-redesign.md](backup-redesign.md), [conf-backup-redesign.md](conf-backup-redesign.md): DB백업·파일백업 설계
- [major-upgrade.md](major-upgrade.md), [diag.md](diag.md), [log-collection.md](log-collection.md), [ha.md](ha.md), [masking.md](masking.md): 메이저 업그레이드, 서버진단, 로그 수집, 이중화, 마스킹
- [mssql-patch.md](mssql-patch.md), [mssql-install.md](mssql-install.md): SQL Server 패치(CU·GDR), SQL Server 설치
- [windows-mssql.md](windows-mssql.md), [credential-rotate.md](credential-rotate.md), [credential-reset.md](credential-reset.md), [config-apply.md](config-apply.md), [postgresql.md](postgresql.md): Windows(MSSQL), 비밀번호 교체, 비밀 복원·재설정·vault 봉인, 설정 적용, PostgreSQL
- [server-edit.md](server-edit.md), [server-maintenance.md](server-maintenance.md), [package-view.md](package-view.md): 서버 수정·유지관리·패키지 화면
- [mysql-ops.md](mysql-ops.md), [mongodb-ops.md](mongodb-ops.md), [deploy-controller.md](deploy-controller.md), [deploy-monitoring.md](deploy-monitoring.md): 엔진별 운영, 배포

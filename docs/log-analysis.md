# 로그 분석 (2차) 설계

- 상태: 설계 초안 v0.13 (2026-12-23). **구현 전.** 14장의 "정할 것"이 정해지면 v1.0으로 올리고 단계(13장)를 시작한다.
  - v0.13: EC2 PostgreSQL 서버의 `log_line_prefix`는 `%t:%r:%u@%d:[%p]:`(RDS 기본과 같음)로 LQ1b를 닫음.
  - v0.12: 실제 CloudWatch agent 설정 두 벌을 받아 EC2 CloudWatch 경로를 "배치 규칙 여러 개"로 바꿈(LA34, 3.5.1): `/aws/ec2/instance/{host}/{type}`(새 서버 권장), 공용 그룹 `/datadog/ec2` + stream `{host}/{type}`, 그룹 = hostname + stream 이름. `timestamp_format`이 없어 시각은 줄에서 읽고, 여러 줄은 slow만 묶여 와서 나머지는 이어 붙임. Windows ERRORLOG 원본은 UTF-16LE(BOM)이고 예시는 UTF-8로 바꾼 파일을 올림(CloudWatch agent `encoding: utf-16le` 권장).
  - v0.11: EC2에 env 태그 없음 → env·엔진은 같은 hostname의 S3 업로드 키 또는 `dbactl log ec2 map`으로 정하고, 정해지지 않은 서버는 수집하지 않음. `{type}`은 RDS와 같은 `error`·`slowquery`·`general`·`audit`. CloudWatch agent에 여러 줄·시각 설정 있음. S3 업로드는 지금 새 배치로 바꿈(옛 경로는 읽지 않음).
  - v0.10: `{db}`는 서버 hostname, 업로드 도구는 CloudWatch agent(LA34). Slack bot token 받음(LQ7, LA37). 외부 모델에 prod 로그 원문을 보냄(LQ8, LA38).
  - v0.9: EC2 서버의 CloudWatch 업로드 규칙 `/aws/ec2/instance/{db}/{type}`(LA34), S3 업로드는 백업과 같은 배치 `backups/<env>/<host>/logs/...`(LA35), RDS 로그를 S3에 올리는 사내 파이프라인은 없음(LQ19, LA36). 수집 agent env는 prod.
  - v0.8: 수집 담당 agent는 controller 서버에 하나 두고 모든 env의 원격 출처를 맡으며, ClickHouse에 직접 넣는다(LA3·LA21·LA33). DB 서버 agent의 로그는 양이 적어 중계로 보낸다.
  - v0.7: 보내는 곳을 "중계"(기본)와 "ClickHouse 직접" 중에서 고른다(LA4). 중계는 dba-controller 프로세스 안의 기능으로, 기존 agent API(8443)에 받는다(5.5).
  - v0.6: RDS MSSQL audit은 수집 담당 agent가 SQL로 읽음(LA31), Vector는 지금 쓰지 않음(LA32).
  - v0.5: RDS MSSQL audit이 S3로 가는 방식 확인(3.4.2). LQ21·LQ22 제안대로(LA29·LA30). EC2 서버(MySQL·MSSQL·MongoDB·PostgreSQL)의 S3 업로드 반영(3.5). Vector 검토(1.2).
  - v0.4: env마다 데이터베이스(LA19), OS 로그 범위(LA20) 결정. 기본값이 있던 항목(LQ2·5·10·12·14·16·18·20)도 기본값대로 결정(LA21~LA27).
  - v0.3: 답을 받아 반영. ClickHouse는 DBA팀이 최신 버전으로 운영(LA10), 보존(LA16)·slow 기준(LA17)·general·audit(LA15)은 제안대로. RDS(MySQL·PostgreSQL·MSSQL)·Aurora(MySQL·PostgreSQL)는 서버마다 정해진 경로 규칙으로 CloudWatch·S3에서 찾고, 없으면 수집하지 않음(LA18, 3.4). 수집 주기(7.1). 정할 것 다시 정리.
  - v0.2: exporter로 로그를 읽을 수 있는지 확인(3.1). 수집 대상을 넓힘: MySQL general·binlog·audit, MongoDB audit·oplog, OS 로그, Windows(MSSQL·OS), RDS·Aurora의 slow·error·general·audit, 서버가 aws cli로 S3·CloudWatch에 올린 파일(3.2~3.5). 표 `query_events`·`change_events` 추가(6.2). 단계·정할 것 다시 정리.
- 관련: DESIGN D22(로그 분석 방향)·D24·11.2-1(로드맵)·11.2-8(Windows)·3.4(IAM)·3.5(비밀)·7.4·7.8(binlog·oplog 전송)·9.6(controller 알림), [diag.md](diag.md)(정책·agent 루프·보고 패턴), [conf-backup-redesign.md](conf-backup-redesign.md)(서버별 정책), [webui.md](webui.md)
- 바꾸는 결정: D22의 "수집기 배포를 agent가 관리"를 **dba-agent가 직접 수집**으로 바꾼다(LA1, DESIGN D24). D22의 나머지(ClickHouse, 마스킹 없음, AI 모델, 첫 기능)는 그대로다.

DB 서버의 로그를 ClickHouse 한 곳에 모아 SQL로 찾고 묶어 보며, 알림이 왔을 때 관련 로그를 AI가 요약하게 하는 기능이다. 로그는 세 곳에서 온다.

| 출처 | 무엇 | 누가 읽나 |
|---|---|---|
| 로컬 | dba-agent가 관리하는 서버의 DB 로그(error, slow, general, audit, binlog, oplog)와 OS 로그 | 그 서버의 dba-agent |
| CloudWatch Logs | RDS·Aurora가 내보낸 slow, error, general, audit. 서버가 aws cli로 올린 로그 | controller가 정한 **수집 담당 agent** |
| S3 | 서버가 aws cli로 올린 로그 파일(slow, error, general, binlog, audit, messages) | 수집 담당 agent |

## 1. 결정

| ID | 결정 | 근거 |
|---|---|---|
| LA1 | 로그를 **dba-agent가 직접 읽어 ClickHouse에 넣는다**. 별도 수집기(Vector·Fluent Bit 등)를 설치하지 않는다 | S3·CloudWatch까지 한 모델로 다룸. 정책·비밀·지표·상태 보고를 이미 있는 agent 구조로 씀. rpmbuilder 패키지·설정 템플릿이 늘지 않음 |
| LA2 | **로컬 로그는 그 서버의 agent**가 읽는다 | 파일은 그 서버에만 있음 |
| LA3 | **S3·CloudWatch 출처는 출처마다 수집 담당 agent 하나**를 controller가 정한다. 담당은 보통 controller 서버의 수집 agent이고(LA21), 그 agent는 **모든 env의 출처**를 맡는다. 줄의 env는 agent 인증서가 아니라 출처 정의의 env로 정한다 | 같은 로그를 여러 서버가 중복으로 읽지 않음. 읽기 IAM 권한을 controller 서버 한 곳에만 줌. controller 서버는 이미 CA·vault를 가진 가장 강하게 보호하는 서버 |
| LA4 | agent가 보내는 곳은 **`relay`(로그 중계, 기본)와 `direct`(ClickHouse 직접) 중에서 고른다**. 중계는 **dba-controller 프로세스 안의 기능**이다. 따로 띄우는 바이너리·서비스·실행 옵션이 없고, 기존 agent API로 받아 agent 인증서로 env를 확인해 ClickHouse에 넣는다(5.5, 2026-12-23 결정) | 중계: ClickHouse 계정이 중계에만 있음, env 위조 불가, ClickHouse 접근을 한 곳에서만 엶. controller 하나·바이너리 하나로 운영. 직접: 한 번 거쳐 지연이 짧고 controller 부하가 없음. 양이 controller에 부담이면 env마다 direct로 바꿀 수 있게 둠 |
| LA5 | **읽은 위치는 넣기가 성공한 뒤에만 앞으로 옮긴다.** agent에 별도 디스크 버퍼를 두지 않는다. 원본(로컬 파일·S3·CloudWatch)이 곧 버퍼다 | ClickHouse가 멈춰도 agent 디스크가 차지 않음. 다시 보내도 중복은 6.3의 `row_id`로 합침 |
| LA6 | agent가 **줄을 구조로 나눠** 넣는다: 시각(UTC), 등급, 구성요소, 본문, slow query의 수치와 지문(fingerprint) | AI 요약과 집계가 SQL 한 번으로 끝남. 형식 지식이 Go 코드와 시험에 남음 |
| LA7 | 로그는 **가리지 않는다**(D22). 대신 읽기 권한을 env·역할로 나눈다(9장). 쿼리 원문이 있는 prod 로그(slow, general, audit, DDL)는 operator 이상 | diag Q4·E5와 같은 판단 |
| LA8 | controller는 **이벤트**(Job, 변경, 감사, 파일백업 변경, 알림 이력, 진단 수집)를 ClickHouse에 넣는다 | "그 사이 누가 무엇을 했나"를 로그와 같은 시간축에서 봄(첫 기능) |
| LA9 | 정책은 **서버별, 기본 꺼짐**. 원격 출처(S3·CloudWatch)는 따로 등록한다 | 진단·파일백업 정책과 같은 방식. 켜기 전에는 ClickHouse에 아무것도 가지 않음 |
| LA10 | ClickHouse는 **DBA팀이 운영**한다(최신 버전, DB 서버·controller에서 접속 가능, 2026-12-23 답). 설치·업그레이드는 dba-agent 기능이 아니다. 이 시스템은 스키마 파일(`deploy/clickhouse/`)과 접속·권한 규칙을 정한다 | D22의 "별도 로그 분석 시스템". DB 서버와 다른 수명·운영 |
| LA11 | **Prometheus exporter로는 로그를 읽지 않는다.** 확인해 보니 쓰는 exporter 모두 로그 파일을 읽는 기능이 없다(3.1) | exporter는 지표(숫자)만 만든다. 위치를 알려 줘도 줄을 넘기지 않음 |
| LA12 | **binlog·oplog는 행 내용을 넣지 않고 변경 요약만** 넣는다: 분마다 테이블(컬렉션)·작업별 건수·행 수·크기, DDL과 큰 트랜잭션은 건별(3.2, 6.2 `change_events`) | 행 내용은 데이터 원본 그 자체라 양과 노출이 너무 큼. 장애 분석에는 "언제 어느 테이블에 얼마나 쓰였나"와 DDL이 필요함 |
| LA13 | **한 서버의 한 종류 로그는 한 길로만** 모은다. dba-agent가 관리하는 서버는 로컬로 읽고, 원격 출처(aws cli 업로드)에서는 그 서버를 건너뛴다(`skip_managed`, 기본 켬) | 같은 줄이 두 번 들어가지 않게. 로컬이 지연이 짧고 위치 관리가 정확함 |
| LA14 | **Windows 서버의 로컬 수집은 Windows dba-agent(DESIGN 11.2-8) 뒤**로 미룬다. 그전에는 Windows 서버가 aws cli로 올린 파일(3.5)로 모은다 | Windows dba-agent가 아직 없음. 업로드는 이미 있음 |
| LA15 | general log와 audit log는 따로 표 `query_events`에 넣고 **서버에서 켜는 것은 이 기능이 하지 않는다**(설정 변경은 서버 수정·파일백업으로). 지금 기본(general 꺼짐, audit 꺼짐·`CONNECT`)을 그대로 두고, 수집 기능은 만든다(LQ13 답) | 둘 다 기본 꺼짐이고 켜면 양이 크게 늚. 켤지는 DBA가 서버마다 정함 |
| LA16 | 보존: `logs` 30일, `slow_queries` 90일, `query_events` general 7일·audit 400일, `change_events` 90일, `events` 400일(LQ4 답) | 6.2 |
| LA17 | slow 기준은 지금 값 그대로: MySQL `long_query_time = 2`초, MongoDB `slowms` 100ms(LQ11 답). 기준을 바꾸는 것은 서버 설정 변경이다 | 3.2 |
| LA19 | ClickHouse는 **env마다 데이터베이스**를 둔다: `dba_logs_prod`·`dba_logs_stg`·`dba_logs_dev`(표 구조 같음), env 없는 controller 이벤트는 `dba_logs_global`, env를 넘는 조회는 `dba_logs_all`의 `merge` 뷰(LQ9 답, 6.1) | 넣기 계정이 자기 env 데이터베이스에만 `INSERT` 권한을 가져 쓰기가 격리됨. 읽기는 데이터베이스 권한으로 나눔. env마다 보존을 따로 둘 수 있음 |
| LA20 | OS 로그는 journal에서 **커널 메시지 + warning 이상 + 유닛 시작·종료·실패 + 인증(sshd, sudo)**만 넣는다. 그 밖의 info·debug는 넣지 않는다. 등급과 더 넣을 유닛은 정책으로 바꿀 수 있다(LQ15 답, 3.2) | DB가 죽은 이유(OOM, 디스크 오류)와 누가 들어왔는지가 필요하고, 나머지는 양만 큼 |
| LA21 | 수집 담당 agent는 **controller 서버에 dba-agent를 하나 설치**해 맡긴다(엔진 없음). RDS 발견·CloudWatch·S3 읽기 IAM은 controller 서버의 Instance Role에 붙인다(2026-12-23 변경, 7.3). 양이 늘면 같은 역할의 agent를 다른 EC2에 더 두고 출처를 나눈다 | 새 EC2가 필요 없음. DB 서버에 부하와 넓은 권한을 주지 않음 |
| LA22 | 원격 출처는 **dba-agent와 같은 AWS 계정**만 읽는다. 리전은 여럿 둘 수 있다(LQ5 답, 7.4). 다른 계정은 필요할 때 assume-role로 더한다 | 1차 범위를 좁힘 |
| LA23 | CloudWatch는 **끌어오기만** 한다. 구독 필터(밀어 넣기)는 만들지 않는다(LQ10 답, 7.0). 할당량 안에서 주기가 너무 길어지면 다시 본다 | AWS 쪽 구성이 늘지 않음 |
| LA24 | binlog·oplog는 **요약만** 넣고(LA12), binlog 행 수는 Go 라이브러리 `go-mysql-org/go-mysql`(MIT)로 센다. PITR이 꺼진 MongoDB는 oplog 요약용 연결 하나를 더 쓴다(LQ12 답) | 행 수까지 정확히 셈. 의존성 하나 늘어남 |
| LA25 | MongoDB audit은 **대상 없음**(Community에 기능 없음). 인증 성공·실패는 mongod log(`c: ACCESS`)로 본다(LQ14 답) | 3.1 확인 |
| LA26 | dba-agent가 로컬로 읽는 서버·종류는 **원격 출처에서 건너뛴다**(`skip_managed` 기본 켬, LA13). 그 서버의 aws cli 업로드는 다른 용도가 없으면 끈다(LQ16 답) | 같은 줄이 두 번 들어가지 않음 |
| LA27 | 올린 Windows 이벤트 로그는 **XML(`wevtutil qe /f:xml`)과 JSON(`Get-WinEvent \| ConvertTo-Json`)만** 읽는다. `.evtx` 그대로 올린 것은 읽지 않으며, 업로드 쪽에 XML로 올려 달라고 요청한다(LQ18 답) | Linux 담당 agent에 evtx 해석기를 두지 않음 |
| LA28 | RDS MSSQL은 **error·agent 로그**를 CloudWatch에서 수집한다. slow는 RDS가 내보내지 않아 범위 밖이다. audit은 S3로 가는 것을 확인했고(3.4.2), 읽는 방법은 LA31(LQ20 답) | slow는 DB 접속이 필요함 |
| LA29 | RDS·Aurora PostgreSQL 로그 머리는 **RDS API로 파라미터 그룹의 `log_line_prefix`를 읽어 맞춘다**. 읽지 못하면 RDS 기본(`%t:%r:%u@%d:[%p]:`)으로 보고, 맞지 않는 줄은 `text`로 넣는다(LQ21 답) | 인스턴스마다 다를 수 있음 |
| LA31 | RDS MSSQL audit은 **수집 담당 agent가 그 인스턴스에 읽기 전용 로그인으로 접속해 `msdb.dbo.rds_fn_get_audit_file`을 SQL로 호출해** 읽는다. 위치는 마지막으로 읽은 `event_time`과 파일 이름. S3의 파일은 읽지 않고 그대로 보관된다(LQ23 답: A) | `.sqlaudit` 바이너리를 Linux에서 해석하지 않아도 됨. ClickHouse에서 감사 기록을 검색할 수 있음 |
| LA32 | **Vector는 지금 쓰지 않는다.** dba-agent가 없는 EC2 서버의 로그는 S3 업로드를 dba-agent 수집 담당이 읽는다. 업로드 지연이 문제 되는 서버 무리가 생기면 그 서버에만 Vector를 다시 검토한다(LQ24 답, 1.2) | 수집 경로를 하나로 유지 |
| LA33 | **보내는 곳은 agent의 역할로 기본값이 갈린다.** DB 서버 agent(로컬 출처)는 `relay`, 수집 agent(원격 출처)는 `direct`. 수집 agent는 넣기 계정 `ingest_collector`(모든 env 데이터베이스에 `INSERT`만)를 쓴다 | DB 서버의 로그는 양이 적어 controller 중계로 충분하고 ClickHouse 계정을 DB 서버에 두지 않음. S3·CloudWatch는 양이 많아 controller 프로세스를 거치지 않게 함. 수집 agent는 controller와 같은 서버라 계정을 둬도 노출 범위가 늘지 않음 |
| LA34 | EC2 서버가 CloudWatch에 올린 로그는 **배치 규칙 여러 개**로 찾는다(출처 kind `ec2`, 3.5.1). 규칙마다 그룹 모양과 stream 모양에 `{host}`·`{type}` 자리를 둔다. 기본 규칙은 셋: `/aws/ec2/instance/{host}/{type}`(새로 올리는 서버의 권장 배치), 공용 그룹 `/datadog/ec2` + stream `{host}/{type}`, 그룹 = `{host}` + stream 이름으로 종류를 정함. 2026-12-23에 받은 실제 설정 두 벌이 뒤의 둘이다 | 서버마다 이미 올리고 있는 배치를 바꾸지 않고 읽음. 한 규칙에 맞추라고 하면 업로드 설정을 서버마다 고쳐야 함 |
| LA35 | EC2 서버가 S3에 올리는 로그는 **DB백업·파일백업과 같은 버킷·배치**를 쓴다: `s3://<backup.bucket>/backups/<env>/<hostname>/logs/<type>/<YYYY>/<MM>/<DD>/<원래 파일 이름>-<올린 시각>.gz`(3.5.2). 키에서 env·서버·종류를 바로 안다 | 버킷·IAM·경로 규칙을 새로 만들지 않음(DB 서버 Role에 이미 `PutObject`가 있고 Delete는 없음, controller 서버 Role에 이미 읽기·지우기가 있음). env가 키에 있어 env 판단이 정확함 |
| LA36 | RDS·Aurora MySQL·PostgreSQL 로그를 S3에 올리는 사내 파이프라인은 **없다**(LQ19 답). RDS·Aurora는 CloudWatch만 읽고, S3는 MSSQL audit(옵션 그룹에서 자동)만 본다 | — |
| LA37 | AI 요약은 **Slack bot token**(`chat.postMessage`)으로 원래 알림의 스레드에 답글로 붙인다(LQ7 답: token 있음). token은 vault `slack.bot_token`에만 둔다(설정 파일·저장소·문서에 두지 않음). 기존 알림 전송은 webhook 그대로 두고, bot token이 있으면 서버(host)가 있는 알림만 bot으로 보내 `ts`를 받는다 | webhook은 `ts`를 돌려주지 않아 스레드를 달 수 없음 |
| LA38 | 요약 모델(외부 API)에 **prod 로그 원문을 마스킹 없이** 보낸다(LQ8 답, D22와 같음). 보낸 입력·응답은 `alert_log`와 연결해 남긴다(10장 3) | 원문이 있어야 원인 줄을 짚을 수 있음 |
| LA30 | CloudWatch API는 **초당 3회**를 그룹마다 돌아가며 나눠 쓴다. 이벤트가 없는 그룹은 최대 5분까지 쉰다(LQ22 답, 7.0) | 같은 계정의 다른 도구와 할당량을 나눠 씀 |
| LA18 | RDS·Aurora 로그는 **인스턴스(클러스터)마다 정해진 경로 규칙으로 CloudWatch·S3에서 찾고, 없으면 수집하지 않는다**. 로그 내보내기는 엔진·서버마다 선택이라 빠진 것은 오류가 아니다(3.4) | 로그 내보내기 옵션이 서버마다 다름(2026-12-23 답) |

### 1.1 버린 방식

- **전용 수집기를 agent가 배포(옛 D22)**: 로컬 tail은 잘하지만 S3·CloudWatch 읽기를 서버마다 따로 설계해야 하고, ClickHouse 비밀번호가 수집기 설정 파일에 남는다. 패키지를 하나 더 따라가야 한다.
- **exporter에 로그 위치를 알려 주어 읽게 함**: exporter에 그런 기능이 없다(3.1). 로그를 지표로 바꾸는 도구(mtail, grok_exporter)도 건수만 만들고 줄을 넘기지 않아 목적에 맞지 않는다.
- **모든 서버가 S3·CloudWatch를 읽음**: 같은 로그를 여러 번 읽어 비용·중복이 늘고, 모든 DB 서버 Instance Role에 읽기 권한이 필요하다.
- **controller가 S3·CloudWatch를 읽음**: controller EC2 역할에 env마다의 읽기 권한이 몰리고, 양이 많은 데이터가 controller를 지난다(LA4와 같은 이유).
- **CloudWatch 구독 필터 → Firehose → ClickHouse(밀어 넣기)**: 지연은 짧지만 AWS 쪽 구성이 env·계정마다 늘고, 실패한 묶음의 재처리를 따로 운영해야 한다. 끌어오기(7.2)의 지연(1분 안팎)으로 첫 기능은 충분하다. 양이 많은 출처가 생기면 다시 본다(LQ10).
- **binlog 행 내용까지 넣기**: 데이터 원본을 한 벌 더 두는 것과 같다. 필요하면 PITR용으로 이미 올린 binlog(DESIGN 7.4)를 `mysqlbinlog`로 그때 본다(LQ12).

### 1.2 Vector 검토 (2026-12-23)

파일 형태 로그 수집에 Vector(Datadog의 오픈소스 수집기)를 쓸지 검토했다. Vector 문서에서 확인한 것:

| 필요한 일 | Vector | 이 설계(dba-agent) |
|---|---|---|
| 로컬 파일 tail, 여러 줄 묶기, 읽은 위치 저장 | 됨(`file` 소스, stable: `multiline`, `data_dir`에 체크포인트) | 됨(4.2) |
| journald | 됨(`journald` 소스) | 됨 |
| Windows 이벤트 로그 | 됨(`windows_event_log` 소스, **beta**, Windows에서만) | Windows dba-agent 뒤(LA14) |
| ClickHouse에 넣기 | 됨(`clickhouse` 싱크) | 됨(4.4) |
| 줄 파싱 | VRL 스크립트(`parse_regex`, `parse_json` 등) | Go 파서와 골든 시험(LA6) |
| **S3 읽기** | **S3 이벤트 알림을 받는 SQS 큐가 있어야 한다**(`aws_s3` 소스). 버킷을 주기적으로 목록 조회하는 방식은 없다 | 목록 조회로 읽음(7.1). AWS 쪽 구성 없음 |
| **CloudWatch Logs 읽기** | **소스가 없다.** CloudWatch는 싱크로만 있고, 받으려면 구독 필터 → Firehose(`aws_kinesis_firehose` 소스)로 밀어 넣어야 한다 | 끌어오기(7.2, LA23) |
| RDS 인스턴스 찾기, 경로 규칙, 없으면 건너뛰기 | 없음 | 됨(3.4) |
| binlog·oplog 요약, `.sqlaudit` | 없음 | 됨(3.2) / SQL로 읽음(LA31) |
| 서버별 정책·상태·지연 알림·웹 화면 | 없음(설정 파일과 자체 지표) | 됨(5장) |

**판단**
- dba-agent가 관리하는 서버와 원격 출처(RDS·CloudWatch·S3)에는 **Vector를 쓰지 않는다.** S3는 버킷마다 SQS 알림을, CloudWatch는 Firehose를 새로 만들어야 하고(LA23과 반대), RDS 발견·binlog·정책은 어차피 dba-agent가 해야 한다. 두 수집 경로를 함께 운영하게 된다.
- **dba-agent가 없는 EC2 서버**(PostgreSQL, Windows의 MSSQL, dba-agent를 깔지 않은 MySQL·MongoDB)는 Vector가 맞는 자리다. 지금 aws cli로 S3에 올리는 대신, 그 서버에 Vector를 두어 ClickHouse에 바로 넣으면 지연이 업로드 주기(분~시간)에서 초 단위로 준다. 특히 Windows는 Windows dba-agent보다 먼저 쓸 수 있다.
- 다만 그렇게 하면 같은 로그 형식을 Go 파서와 VRL로 **두 번 구현**하게 되고(표 열·지문·`row_id` 규칙을 맞춰야 함), Vector 설치·설정·ClickHouse 비밀번호를 서버마다 따로 관리해야 한다(D24에서 피한 일).
- 결정(LA32): **처음에는 지금 있는 S3 업로드를 dba-agent 수집 담당이 읽는다**(새 소프트웨어 없음). 업로드 주기 때문에 지연이 문제가 되는 서버 무리가 생기면 그 서버에만 Vector를 두고, VRL은 표 형식에 맞춘 최소 파싱(시각·등급·본문)만 하고 slow 지문 등은 ClickHouse 쪽에서 채운다.

## 2. 흐름

```
DB 서버 agent                        수집 agent(controller 서버)             controller
 로컬 출처 루프(파일·journal마다)        원격 출처 루프(출처마다)                 ├ GET /v1/agents/{id}/log-plan ◀── agent 1분마다
  error·slow·general·audit·mongod       S3 목록·읽기 / CloudWatch 조회          │   (정책, 맡은 원격 출처, 접속 정보)
  OS journal, binlog·oplog 요약          RDS·Aurora 로그, aws cli 업로드         ├ POST /v1/agents/{id}/log-status ◀── 위치·지연·오류
   │ 읽기 → 구조 나누기 → 묶음          │ 읽기 → 구조 나누기 → 묶음           │   → log_status, 지연·실패 알림
   ▼ (relay, 양 적음)                   │ (direct, 출처의 env로)               ├ 이벤트 내보내기(Job·감사·변경·알림)
 controller의 로그 중계 (agent API mTLS) │ ◀──────────────────────────────────── └ 알림 → 요약 Job(첫 기능, 10장)
   │ 인증서로 env·서버 확인             │
   ▼                                    ▼
 ClickHouse  dba_logs_<env>.logs · slow_queries · query_events · change_events · events
```

## 3. 수집 대상과 형식

### 3.1 exporter로 읽을 수 있나 (확인, 2026-12-23)

exporter에 로그 파일 위치를 알려 주면 읽을 수 있는지 확인했다. **모두 읽을 수 없다.** Prometheus exporter는 지표(숫자)를 만드는 프로그램이고, 로그 줄을 읽어 넘기는 기능이 없다.

| exporter | 확인한 버전·방법 | 로그 읽기 | 파일·로그와 관련된 기능(모두 지표) |
|---|---|---|---|
| mysqld_exporter | 0.17.2, 실습 서버에서 `--help` | 없음 | `--config.my-cnf`(접속 정보 파일), `collect.binlog_size`(`SHOW BINARY LOGS`로 binlog 개수·크기), `collect.perf_schema.file_*`(파일 I/O 통계), `exporter.log_slow_filter`(수집 쿼리를 slow log에서 빼는 옵션) |
| mongodb_exporter | 0.55.0, 실습 서버에서 `--help` | 없음 | `--collector.profile`(`system.profile` 건수) |
| node_exporter | 1.13.0, rpmbuilder RPM을 임시 컨테이너에서 풀어 `--help` | 없음 | `textfile`(`*.prom` 지표 파일만 읽음), `systemd`·`logind`(유닛·세션 상태), `filefd`(열린 파일 수) |
| windows_exporter | 0.32.1(rpmbuilder `dist/windows`). Windows 실행 파일이라 여기서 실행하지 않고 수집기 목록으로 확인 | 없음 | OS·서비스 지표, `textfile` |
| sql_exporter | 0.25.0(rpmbuilder `dist/windows`). 위와 같음 | 없음 | 설정한 SQL 결과를 지표로 바꿈 |

- 그래서 로그는 dba-agent가 읽는다(LA1, LA11). exporter 지표는 지금처럼 Prometheus에 남고, 로그와 같은 시간축에서 함께 본다(예: mysqld_exporter의 `perf_schema.events_statements` 집계는 slow log를 보완한다).
- 함께 확인한 것: AL2023 실습 서버에는 rsyslog가 없어 `/var/log/messages`·`/var/log/secure`가 **없다**. OS 로그는 systemd journal에만 있다(3.2). MongoDB Community 8.3(rpmbuilder)의 `mongod --help`에는 audit 옵션이 없다.

### 3.2 로컬 Linux (dba-agent가 관리하는 서버)

파일 위치는 agent가 이미 읽는 엔진 설정(`mysqleng`·`mongoeng`의 conf 해석)에서 가져온다. 정책에 경로를 직접 쓰는 칸은 두지 않는다(엉뚱한 파일을 읽지 않게). 단, 엔진 설정에 없는 OS 파일(rsyslog의 `/var/log/messages`)은 정해진 경로만 고를 수 있다. 설정이 바뀌면 다음 계획 주기에 따라간다.

**MySQL**

| 종류 | source | 위치 (rpmbuilder 기본) | 읽는 방법·형식 | 표 | 기본 상태 |
|---|---|---|---|---|---|
| error | `mysql_error` | my.cnf `log_error` (`/data/mysql/logs/error.log`) | 텍스트. `2026-12-23T07:58:39.123456+09:00 0 [Note] [MY-010116] [Server] …`. `log_timestamps=SYSTEM`(rpmbuilder 기본)이면 서버 현지 시각이므로 오프셋으로 UTC로 바꾼다 | `logs` | 항상 있음 |
| slow | `mysql_slow` | `slow_query_log_file` (`/data/mysql/logs/slowquery.log`) | `# Time:`·`# User@Host:`·`# Query_time:` 머리와 `SET timestamp=…;`·쿼리 본문이 여러 줄로 한 건 | `slow_queries` | 켜짐(`slow_query_log=ON`, `long_query_time=2`) |
| general | `mysql_general` | `general_log_file` (`/data/mysql/logs/general.log`) | 텍스트. `시각 연결ID 명령 인자` 한 건, 쿼리가 여러 줄일 수 있음 | `query_events` | **꺼짐**(`general_log=OFF`). 켜진 서버에서만 파일이 생김(LA15) |
| audit | `mysql_audit` | `server_audit_file_path` (`/data/mysql/logs/audit.log`) | rpmbuilder `server_audit` 플러그인(MariaDB 감사 플러그인 계열). 한 줄 CSV: `시각,서버,사용자,호스트,연결ID,쿼리ID,작업,DB,대상,결과`. 크기로 회전(`audit.log.1`~`.9`) | `query_events` | **꺼짐**(플러그인은 적재, `server_audit_logging=OFF`, `server_audit_events=CONNECT`). 켜기는 `SET GLOBAL`로 재시작 없이 됨(LA15) |
| binlog | `mysql_binlog` | `log_bin` (`/data/mysql/binlog/mysql-bin.NNNNNN`, dba-agent install이 켬, DESIGN 7.2) | 바이너리. agent가 Go로 이벤트 머리를 해석한다: GTID, Query(DDL·BEGIN), Table_map, Rows 이벤트(행 수만 세고 값은 버림). `binlog_transaction_compression`이 켜져 있으면 풀어서 센다 | `change_events` (요약, LA12) | 켜짐(PITR 쓰는 서버) |

- binlog는 PITR 전송(DESIGN 7.4)이 이미 같은 파일을 읽는다. 로그 분석은 따로 위치를 두고 같은 파일을 한 번 더 읽는다(전송과 서로 기다리지 않게).

**MongoDB**

| 종류 | source | 위치 (rpmbuilder 기본) | 읽는 방법·형식 | 표 | 기본 상태 |
|---|---|---|---|---|---|
| 로그(error 포함) | `mongod` | mongod.conf `systemLog.path` (`/data/mongodb/logs/mongod.log`) | 한 줄 JSON(`t`, `s`, `c`, `id`, `ctx`, `msg`, `attr`). **MongoDB는 error log를 따로 두지 않는다.** 같은 파일의 `s`가 `E`·`F`인 줄이 오류다 | `logs` | 항상 있음 |
| slow | (`mongod`) | 같은 파일 | **slow log 파일이 따로 없다.** `id` 51803("Slow query", 기준 `slowms` 기본 100ms)을 `slow_queries`에도 넣는다. profiler(`system.profile`)는 컬렉션이라 읽지 않는다 | `logs` + `slow_queries` | 항상 있음 |
| audit | `mongod_audit` | `auditLog.path` | **MongoDB Community에는 audit 기능이 없다**(3.1 확인). Enterprise·Percona Server for MongoDB만 JSON 파일로 남긴다. 그런 서버가 생기면 한 줄 JSON 파서로 읽는다 | `query_events` | 지금은 대상 없음(LQ14) |
| oplog | `mongod_oplog` | 파일이 아니라 `local.oplog.rs` 컬렉션 | agent가 드라이버로 읽는다. PITR이 켜진 서버는 PITR 전송(DESIGN 7.8)과 같은 읽기에서 요약을 만들고, 꺼진 서버는 따로 tailable cursor로 읽는다. `op`(i·u·d·c)·`ns`별 건수·크기, `c`(명령: 인덱스·컬렉션 생성·삭제 등)는 건별 | `change_events` (요약, LA12) | replica set이면 있음(DESIGN D7) |

**OS**

| 종류 | source | 위치 | 읽는 방법·형식 | 표 |
|---|---|---|---|---|
| 시스템 로그 | `journal:system` | systemd journal | `journalctl -o json`과 커서. 커널(`_TRANSPORT=kernel`) + priority warning 이상 + 유닛 시작·종료·실패 + 인증(`SYSLOG_FACILITY` 4·10: sshd, sudo)만 넣는다(LA20, 근거는 14.3). AL2023은 rsyslog가 없어 `/var/log/messages`가 없으므로 이것이 "messages"에 해당한다 | `logs` |
| messages 파일 | `os_messages` | `/var/log/messages` (rsyslog를 깐 서버만) | 텍스트 syslog 형식(`Dec 23 07:58:39 host proc[pid]: msg`, 연도가 없어 수집 시각으로 채움). `journal:system`과 내용이 같으므로 **둘 중 하나만** 켠다 | `logs` |
| dba-agent | `journal:dba-agent` | journal의 `dba-agent.service` | 위와 같음 | `logs` |

- dba-controller의 journal은 controller가 이벤트와 함께 넣는다(8장).

### 3.3 로컬 Windows (Windows dba-agent 뒤, LA14)

Windows dba-agent는 아직 없다(DESIGN 11.2-8). 아래는 그 agent가 생길 때 무엇을 어떻게 읽는지의 설계다. 그전까지 Windows 서버의 로그는 서버가 aws cli로 올린 것(3.5)으로만 모은다.

| 종류 | 있나 | 위치 | 읽는 방법·형식 | 표 |
|---|---|---|---|---|
| MSSQL error log | 있음 | `<인스턴스>\MSSQL\Log\ERRORLOG`, 회전본 `ERRORLOG.1`~ (위치는 `SERVERPROPERTY('ErrorLogFileName')`) | **UTF-16LE** 텍스트. `2026-12-23 07:58:39.12 spid51 메시지`, 여러 줄 메시지 있음. SQL Agent 로그 `SQLAGENT.OUT`도 같은 방식 | `logs` |
| MSSQL slow | **파일 없음** | — | MSSQL에는 slow log가 없다. Extended Events 세션(예: `duration > 2초`, `.xel` 파일)을 만들어 두고 `sys.fn_xe_file_target_read_file`로 SQL로 읽는다. `.xel`은 바이너리라 파일로 직접 읽지 않는다. Query Store는 집계라 건별이 아니다 | `slow_queries` |
| MSSQL general | **없음** | — | 모든 쿼리를 남기는 기본 로그가 없다. XE 세션(`sql_batch_completed` 전부)으로 만들 수는 있지만 양이 너무 커서 권하지 않는다 | (`query_events`) |
| MSSQL binlog | **없음** | — | MSSQL의 트랜잭션 로그(`.ldf`)는 읽는 로그가 아니다. 변경 추적(CDC)은 1차 범위 밖 | — |
| MSSQL audit | 있음(설정 시) | SQL Server Audit의 `.sqlaudit` 파일 | 바이너리. `sys.fn_get_audit_file`로 SQL로 읽는다 | `query_events` |
| OS | 있음 | Windows 이벤트 로그(System, Application, Security). `.evtx`는 바이너리 | Windows Event Log API(`EvtQuery`, 북마크를 위치로). "messages" 같은 텍스트 파일은 없다 | `logs` |
| MySQL·MongoDB on Windows | 있음 | 엔진 설정의 경로 | 3.2와 같은 텍스트 형식, 같은 파서 | 3.2와 같음 |

- SQL로 읽는 것(XE, audit)은 dba-agent의 MSSQL 계정(DESIGN 3.5.2 `dba_agent`)에 권한이 더 필요하다: XE 파일 읽기는 `VIEW SERVER STATE`, audit 파일 읽기는 `CONTROL SERVER`(LQ17).

### 3.4 RDS·Aurora (CloudWatch·S3)

대상 엔진은 **RDS MySQL·PostgreSQL·MSSQL, Aurora MySQL·PostgreSQL**이다. 로그 내보내기는 엔진·서버마다 선택이다. 내보낸 로그는 CloudWatch나 S3에 있고, 그 경로는 서버마다 정해진 규칙을 따른다(2026-12-23 답).

**찾는 방법 (발견)**
1. 수집 담당 agent가 10분마다 RDS API로 인스턴스·클러스터 목록을 받는다(`DescribeDBInstances`, `DescribeDBClusters`): 식별자, 엔진, 클러스터 소속, 태그(`env`), CloudWatch로 내보내는 로그 종류(`EnabledCloudwatchLogsExports`).
2. 인스턴스마다 **경로 규칙**(3.4.1)으로 후보 경로를 만든다: 로그 종류마다 CloudWatch 그룹·stream, S3 prefix.
3. 후보가 실제로 있는지 본다: CloudWatch는 `DescribeLogGroups`(그룹 접두어), S3는 `ListObjectsV2`(`MaxKeys=1`).
4. **있으면 수집하고, 없으면 수집하지 않는다**(LA18). 없는 것은 상태에 `absent`로 남기고 알리지 않는다. 다음 발견 때 생기면 그때부터 읽는다(처음 읽을 때는 그 시점부터, `backfill_hours`를 주면 그만큼 앞에서).
5. 인스턴스가 지워지면 그 경로는 끝까지 읽고 멈춘다.

#### 3.4.1 경로 규칙

규칙은 env마다(필요하면 엔진마다) 하나씩 등록한다(`log_sources`의 `kind = rds`, 5.2). 변수는 `{env}`, `{engine}`, `{instance}`, `{cluster}`, `{type}`(아래 표의 로그 종류), `{yyyy}`·`{mm}`·`{dd}`다.

| 어디 | 기본 규칙 | 비고 |
|---|---|---|
| CloudWatch, RDS | 그룹 `/aws/rds/instance/{instance}/{type}`, stream `{instance}` | AWS가 정한 이름이라 바꿀 수 없다 |
| CloudWatch, Aurora | 그룹 `/aws/rds/cluster/{cluster}/{type}`, stream `{instance}` | 같음. 클러스터 안 인스턴스마다 stream |
| S3, MSSQL audit | 옵션 그룹 `SQLSERVER_AUDIT`의 `S3_BUCKET_ARN` | RDS API(`DescribeOptionGroups`)로 읽어 자동으로 찾는다 |

- RDS·Aurora MySQL·PostgreSQL 로그를 S3에 올리는 사내 파이프라인은 없다(LA36). 그래서 MSSQL audit을 빼면 CloudWatch만 읽는다.
- 태그 `env`가 없는 인스턴스는 규칙에 정한 env를 쓴다. 수집 agent는 모든 env의 인스턴스를 다루고, 줄의 env는 이렇게 정한 인스턴스의 env다(LA3).

#### 3.4.2 엔진별 로그

| 엔진 | 로그 종류(`{type}`) | 형식 | 나누는 곳 |
|---|---|---|---|
| RDS MySQL, Aurora MySQL | `error` | MySQL error log, 시각 UTC | `logs` |
| | `slowquery` | MySQL slow log(여러 줄 한 건이 이벤트 하나) | `slow_queries` |
| | `general` | MySQL general log | `query_events`(general) |
| | `audit` | RDS: MariaDB 감사 플러그인(옵션 그룹 `MARIADB_AUDIT_PLUGIN`). Aurora: Advanced Auditing(`server_audit_logging`). 둘 다 `시각,서버,사용자,호스트,연결ID,쿼리ID,작업,DB,대상,결과` 꼴의 CSV라 로컬 `server_audit` 파서의 변형으로 읽는다 | `query_events`(audit) |
| RDS PostgreSQL, Aurora PostgreSQL | `postgresql` | **로그 하나에 모두 들어 있다.** 줄 머리는 `log_line_prefix`(RDS 기본 `%t:%r:%u@%d:[%p]:`)를 따르고, 본문으로 나눈다: `ERROR`·`FATAL`·`PANIC`·`WARNING` → error, `duration: … ms statement:`(`log_min_duration_statement`) → slow, `statement:`(`log_statement`) → general, `AUDIT: SESSION,…`·`AUDIT: OBJECT,…`(pgaudit) → audit, `connection authorized`·`authentication failed` → audit(접속) | `logs`·`slow_queries`·`query_events` |
| | `upgrade` | 엔진 업그레이드 기록 | `logs` |
| RDS MSSQL | `error` | SQL Server error log(텍스트) | `logs` |
| | `agent` | SQL Server Agent 로그 | `logs` |
| | (slow·general) | **없다.** RDS MSSQL은 slow·general log를 내보내지 않는다. 필요하면 DB에 접속해 Extended Events·Query Store를 읽어야 한다(범위 밖, LQ20) | — |
| | (audit) | **S3로 간다(확인).** 옵션 그룹에 `SQLSERVER_AUDIT`를 넣으면 인스턴스의 `D:\rdsdbdata\SQLAudit`에 쓰고, 파일이 닫히거나 크기 한도에 닿으면 옵션의 `S3_BUCKET_ARN`(버킷·prefix)으로 올린다. 버킷은 인스턴스와 같은 계정·리전이어야 한다. 파일은 기본 `.zip`(압축 켬), 압축을 끄면 `.sqlaudit`. 내용은 SQL Server Audit 바이너리다. **수집 담당 agent가 인스턴스에 접속해 `msdb.dbo.rds_fn_get_audit_file`로 읽는다**(LA31). 인스턴스에 파일이 남아 있는 동안만 읽을 수 있으므로 옵션의 보관(`RETENTION_TIME`)을 수집 주기보다 길게 둔다 | `query_events`(audit) |

- PostgreSQL은 로드맵 2차-7(PostgreSQL 관리)과 별개로, 로그 읽기만 여기서 한다. 파서는 `log_line_prefix`를 인스턴스(파라미터 그룹)마다 받아야 정확하다(LQ21).
- 선행 조건(AWS 쪽, 이 시스템 밖): 원하는 종류의 로그 내보내기, MySQL `slow_query_log=1`·`log_output=FILE`, PostgreSQL `log_min_duration_statement`·pgaudit. 꺼져 있으면 그 로그는 없는 것으로 보고 수집하지 않는다(LA18).
- dba-agent가 관리하는 서버가 아니므로 `managed = false`. `engine`은 `mysql`·`postgresql`·`mssql`, `attrs`에 `rds_instance`, `cluster`, `service`(`rds`·`aurora`)를 넣는다.

### 3.5 서버가 aws cli로 올린 파일 (S3·CloudWatch)

Linux·Windows 서버가 스크립트로 로그를 올린다(`aws s3 cp`, `aws logs put-log-events`). 종류는 **slow, error, general, binlog, audit, messages**다. **대부분은 EC2의 MySQL·MSSQL·MongoDB·PostgreSQL 서버가 error·slow·messages를 S3로 올린다**(2026-12-23 답).

| 엔진(EC2) | 올리는 로그 | 형식 |
|---|---|---|
| MySQL | error, slow (+ general, audit, binlog 일부) | 3.2와 같음 |
| MongoDB | mongod log(error·slow가 한 파일) | 3.2와 같음 |
| PostgreSQL | 서버 로그. `log_line_prefix = '%t:%r:%u@%d:[%p]:'`(2026-12-23 확인, RDS 기본과 같아 RDS와 같은 해석기를 씀). (`log_destination`: `stderr`는 `log_line_prefix` 머리의 텍스트, `csvlog`는 CSV, `jsonlog`는 한 줄 JSON). error·slow(`duration:`)·문장 기록이 한 파일 | 3.4.2 PostgreSQL과 같은 분류. 서버별 `log_line_prefix`를 출처에 적는다 |
| MSSQL(Windows) | ERRORLOG(UTF-16LE), SQL Agent 로그 | 3.3과 같음 |
| OS | Linux `/var/log/messages`(rsyslog 서버) 또는 journal 내보내기, Windows 이벤트 로그 | `syslog`, LA27 |
 dba-agent가 관리하지 않는 서버(Windows 등)의 로그를 모으는 길이다. dba-agent가 관리하는 서버는 로컬로 읽으므로 같은 종류를 여기서 다시 받지 않는다(LA13).

**읽는 규칙**
- **S3**: 객체 하나를 파일 하나로 본다. 키에서 서버·종류를 알 수 있어야 한다(`host_from`, 3.6).
  - 다 쓴(회전된) 파일을 올리는 것을 기본으로 본다. 쓰는 중인 파일을 같은 키로 덮어 올리면 ETag가 바뀌어 처음부터 다시 읽는다. `row_id`가 키와 offset으로 정해지므로(6.3) 앞부분은 중복되지 않는다. 회전된 파일을 다른 키로 다시 올리면 중복이 생긴다.
  - binlog는 바이너리라 **S3로만** 받는다(CloudWatch는 텍스트만). 담당 agent가 3.2와 같은 해석기로 요약한다(LA12).
- **CloudWatch**: 이벤트 하나가 한 줄이다. slow log처럼 여러 줄 건이 이벤트 여러 개로 쪼개져 올라오면 같은 stream 안에서 시각 순으로 다음 머리까지 이어 붙인다. 건 하나를 이벤트 하나로 올리면 그대로 쓴다.
- **인코딩**: Windows ERRORLOG는 UTF-16LE다. BOM을 보고 UTF-8로 바꾼다. BOM이 없으면 출처에 정한 인코딩을 쓴다.
- **Windows 이벤트 로그**: 어떤 형식으로 올리는지(`.evtx` 파일, `wevtutil` XML·텍스트, JSON)에 따라 형식을 정한다(LQ18). `.evtx`는 Linux에서 읽으려면 별도 해석기가 필요하므로 XML이나 JSON으로 올리는 것을 권한다.

#### 3.5.1 CloudWatch 경로 (LA34)

올리는 도구는 **CloudWatch agent**다. 2026-12-23에 받은 실제 설정 두 벌(아래 예 B·C)을 보면 배치가 서버 무리마다 다르므로, 한 규칙이 아니라 **배치 규칙 여러 개**를 출처(kind `ec2`)에 둔다.

| 규칙 | 그룹 | stream | `{type}` 위치 | 예 |
|---|---|---|---|---|
| A (새 서버 권장) | `/aws/ec2/instance/{host}/{type}` | 아무것 | 그룹 이름 | `/aws/ec2/instance/db-prod-05/audit` |
| B (공용 그룹) | `/datadog/ec2` | `{host}/{type}` | stream 이름 | stream `mysql-a-01/slowquery`, `.../error`, `.../messages` (CloudWatch agent `{local_hostname}`) |
| C (서버마다 그룹) | `{host}` | `{type}` (별칭) | stream 이름 | 그룹 `tup1-gamedb-02`, stream `errorlog1`(ERRORLOG), `system`(Windows 이벤트 XML) |

- 규칙은 출처에 더하고 뺄 수 있다(`dbactl log source set ec2-cw --rule 'group=/datadog/ec2,stream={host}/{type}'`). 같은 그룹이 두 규칙에 맞으면 앞의 규칙을 쓴다.
- 규칙 C는 그룹 이름에 공통 접두어가 없다. 그래서 **아는 hostname과 같은 이름의 그룹만** 읽는다(아래 순서 1~3으로 아는 서버). 모르는 이름의 그룹은 다른 용도의 그룹일 수 있어 `unmapped`로도 올리지 않는다. 새 서버는 `dbactl log ec2 map`으로 알려 주면 다음 발견부터 읽는다.
- 발견: 수집 agent가 10분마다 `DescribeLogGroups`(규칙 A는 접두어, B는 그룹 이름, C는 아는 hostname마다)와 `DescribeLogStreams`(B·C)를 부른다. 새 그룹·stream은 다음 발견부터 읽고, 90일 동안 이벤트가 없는 것은 쉬게 둔다(7.2).
- 읽기는 그룹 단위다(`FilterLogEvents` 한 번이 그룹의 모든 stream을 돌려줌, 7.2). 규칙 B처럼 여러 서버가 한 그룹에 있어도 그룹 하나로 읽고 줄마다 stream 이름으로 서버·종류를 나눈다.

**`{type}` 별칭** (출처에서 바꿀 수 있음)

| 별칭 | 종류 | 형식 |
|---|---|---|
| `error`, `errorlog`, `errorlog1`… (`errorlog\d*`) | error | 엔진의 error 형식(`mysql_error`·`mongod`·`postgresql`·`mssql_error`) |
| `slowquery`, `slow` | slow | `mysql_slow`(MongoDB는 `mongod`, PostgreSQL은 `postgresql`) |
| `general` | general | `mysql_general` |
| `audit` | audit | `mysql_audit`·`mssql_audit` |
| `messages`, `syslog` | os | `syslog` |
| `system`, `application`, `security` | os(Windows) | `windows_event_xml`(CloudWatch agent `event_format: xml`, LA27) |
| 그 밖 | — | `text` |

**시각과 여러 줄**
- 받은 설정에는 `timestamp_format`이 없다. 그래서 이벤트 시각은 **올린 시각**이고, 줄 안의 시각을 읽어 `ts`로 쓴다(시각이 없는 줄은 앞 줄의 시각). 이벤트 시각은 위치(커서)에만 쓴다.
- `multi_line_start_pattern`은 slow에만 있다(`# Time: `). slow는 이벤트 하나가 건 하나다. error·messages·ERRORLOG는 이벤트가 한 줄이므로 3.5의 읽는 규칙대로 같은 stream 안에서 다음 머리까지 이어 붙인다(스택, ERRORLOG의 이어지는 줄).
- `timestamp_format`과 `multi_line_start_pattern`을 넣으면 위 처리가 필요 없어지고 시각이 정확해진다. 새로 올리는 서버(규칙 A)는 넣기를 권한다.

**Windows**
- MSSQL ERRORLOG 원본은 **UTF-16LE(BOM 있음)**이다(2026-12-23 확인). 예 C는 이것을 UTF-8로 바꾼 파일(`ERRORLOG-utf8.log`)을 올린다.
- CloudWatch Logs의 이벤트는 언제나 UTF-8 문자열이므로 **CloudWatch로 받는 쪽(수집 agent)은 인코딩을 신경 쓰지 않는다.** 인코딩은 CloudWatch agent가 파일을 읽을 때만 문제다. 원본을 UTF-8로 읽게 두면 글자 사이에 NUL이 끼어 깨진다.
- 바꾼 파일을 따로 만드는 대신 CloudWatch agent의 `collect_list` 항목에 `"encoding": "utf-16le"`를 주고 원본 `ERRORLOG`를 직접 올리는 것을 권한다(변환 스크립트·중간 파일이 없어짐). 적용 전에 그 서버의 CloudWatch agent 버전에서 동작을 확인한다.
- S3로 원본 파일을 올리는 경우(3.5.2 `mssql_error`)는 수집 agent가 BOM을 보고 UTF-16LE로 읽어 UTF-8로 바꾼다. BOM이 없으면 출처·`log_host_map`의 `encoding`을 쓴다.
- Windows 이벤트는 CloudWatch agent가 XML로 올리고(`event_format: xml`), 등급은 WARNING·ERROR·CRITICAL이다. LA20(OS 로그 범위)과 같다. Security 로그온 기록은 올리지 않고 있다(필요하면 `event_name: Security`를 더함).

**`{host}`를 서버·env·엔진으로 바꾸는 순서** (EC2에는 `env` 태그가 없다, 2026-12-23 답)
  1. dba-agent 등록 서버의 hostname과 같으면 그 서버. env·엔진은 인벤토리에서. 그 서버가 로컬로 읽는 종류면 건너뛴다(`skip_managed`, LA26).
  2. 같은 hostname이 S3 업로드 키 `backups/<env>/<hostname>/logs/<type>/`에 있으면 그 `<env>`, 엔진은 `<type>`의 앞부분(`mysql_`·`mongod`·`postgresql`·`mssql_`)으로 정한다(3.5.2).
  3. 운영자가 정해 준 값: `dbactl log ec2 map <hostname> --env <env> --engine <engine>`(메타DB `log_host_map`, 감사 `log.map`).
  4. 셋 다 없으면 **수집하지 않는다**. 규칙 A·B의 그 서버는 `unmapped`로 상태에 남고(`dbactl log ec2 list --unmapped`), 새로 생기면 하루 한 번 info 알림으로 알린다. env를 짐작해 잘못된 데이터베이스에 넣지 않기 위해서다.

**받은 설정에서 본 그 밖의 것**
- `retention_in_days: -1`(CloudWatch에 영구 보관). ClickHouse에 들어간 뒤에는 CloudWatch 보관을 줄여도 되지만(비용), 다른 도구(그룹 이름으로 보아 Datadog)가 쓰고 있으면 그쪽과 정한다. 이 설계는 보관 기간을 바꾸지 않는다.
- `/datadog/ec2`를 Datadog이 구독 필터로 가져가고 있어도 이 설계의 끌어오기(`FilterLogEvents`)와 부딪히지 않는다. 다만 Datadog이 API로 끌어오고 있으면 초당 호출 한도를 나눠 쓴다(LA30).

#### 3.5.2 S3 경로 (LA35)

DB백업·파일백업(DESIGN 8장 레이아웃, 8.2)과 같은 버킷, 같은 `backups/<env>/<hostname>/` 아래에 둔다.

```
s3://<backup.bucket>/backups/<env>/<hostname>/<engine>/full/...          DB백업 (그대로)
s3://<backup.bucket>/backups/<env>/<hostname>/conf/...                   파일백업 (그대로)
s3://<backup.bucket>/backups/<env>/<hostname>/logs/<type>/<YYYY>/<MM>/<DD>/<원래 파일 이름>-<올린 시각>.gz   로그 (새로)
```

- `<type>`: `mysql_slow`, `mysql_error`, `mysql_general`, `mysql_binlog`, `mysql_audit`, `mongod`, `postgresql`, `mssql_error`, `mssql_agent`, `mssql_audit`, `os_messages`, `windows_event`. 이 이름이 곧 형식이다.
- `<hostname>`은 서버의 hostname(백업과 같음), `<env>`는 prod·stg·dev.
- 발견: 수집 agent가 1분마다 `backups/<env>/` 아래를 구분자 `/`로 훑어 `logs/`가 있는 서버를 찾고, 서버·종류마다 날짜 prefix 순으로 새 객체를 읽는다. 서버를 따로 등록하지 않는다.
- 다 쓴(회전된) 파일을 한 번만 올리는 것을 권한다. 같은 키로 덮어 올리면 처음부터 다시 읽는다(위 읽는 규칙).
- 보존: 백업 보존 주기는 manifest가 있는 백업만 지우므로 로그 객체는 건드리지 않는다. 로그 객체는 controller의 보존 실행이 `log.s3_keep_days`(기본 30일)가 지났고 수집 위치가 지난 것만 지운다(controller 서버 Role의 기존 `s3:DeleteObject`).
- 권한: DB 서버 Role은 이미 백업 버킷에 `PutObject`가 있다(Delete 없음). dba-agent가 없는 서버(PostgreSQL, Windows 등)는 그 서버 Role에 `backups/<env>/<hostname>/logs/*`의 `PutObject`만 더한다. 읽기는 controller 서버 Role에 이미 있다.
- **S3 업로드는 지금 이 배치로 바꾼다**(2026-12-23 답). 옛 경로는 읽지 않는다(옛 파일을 ClickHouse로 옮기지 않음). 꼭 필요한 옛 경로가 생기면 kind `s3` 출처와 `host_from`으로 따로 등록할 수 있다(3.6).

### 3.6 원격 출처 정의

원격 출처는 이름을 붙여 등록한다(`log_sources`, 5.2). 한 출처는 한 형식이고, 줄마다 **어느 서버 것인지**를 정하는 규칙(`host_from`)을 가진다.

| kind | 위치 | 읽는 단위 | host_from 예 |
|---|---|---|---|
| `s3` | bucket, prefix, region (이름 붙인 `storages`를 쓸 수 있음) | 객체 하나(`.gz`·`.zst`는 풀어서) | 키 정규식 `logs/prod/(?P<host>[^/]+)/mysql_slow/.*` |
| `cloudwatch` | log group(들) 또는 그룹 접두어, stream 접두어, region | 로그 그룹 조회(7.2) | stream 이름, 또는 그룹 이름 정규식 |
| `rds` | env, region, 엔진 범위, 경로 규칙(3.4.1: CloudWatch·S3) | RDS API로 인스턴스를 찾아 인스턴스·로그 종류마다 CloudWatch 또는 S3 경로 하나 | 인스턴스 식별자(자동) |
| `ec2` | region, 배치 규칙(그룹·stream 모양, 기본 A·B·C), `{type}` 별칭 표 | 그룹마다(규칙 B·C는 줄마다 stream 이름으로 서버·종류를 나눔) (3.5.1) | `{host}` → 등록 서버, S3 업로드 키, `log_host_map` |
| `upload` | 백업 버킷(기본 `backup.bucket`), region | 서버·종류마다 `backups/<env>/<hostname>/logs/<type>/` (3.5.2) | 키의 `<hostname>`(자동) |

- 형식(`format`): `mysql_error`, `mysql_slow`, `mysql_general`, `mysql_audit`(server_audit·MariaDB·Aurora 변형), `mysql_binlog`, `mongod`, `postgresql`(`log_line_prefix`를 받음, 3.4.2), `mssql_agent`, `mssql_error`, `syslog`(messages), `windows_event_xml`·`windows_event_json`, `json`(필드 이름을 정해 줌), `text`(줄마다 그대로, 시각은 수집 시각). RDS·Aurora 형식은 같은 이름에 `variant: rds`를 붙인다(시각 UTC, 머리 차이).
- 출처의 env는 등록할 때 정한다(`ec2`·`upload`·`rds`는 서버·인스턴스마다 정해짐). 담당 agent의 env와 같을 필요는 없다(LA3).
- `host_from`으로 찾은 이름이 dba-agent에 등록된 서버가 아니면 `managed = false`로 넣는다. 등록된 서버면 기본으로 건너뛴다(`skip_managed`, LA13).

## 4. agent (`internal/agent/logship/`)

### 4.1 계획 받기

- `GET /v1/agents/{id}/log-plan`을 1분마다 받는다. 응답: 로컬 정책(켜진 source 목록과 한도), 맡은 원격 출처(정의와 시작 위치), ClickHouse 주소, 넣기 계정 이름. 비밀번호는 같은 mTLS 응답에 담아 받고 **메모리에만** 둔다. 상태 디렉터리에는 비밀번호를 뺀 계획만 `log-plan.json`으로 남긴다.
- controller가 멈추면 마지막 계획으로 계속 읽는다. 비밀번호를 잃은 채(agent 재시작) controller가 멈춰 있으면 보내지 않고 기다린다(위치는 그대로라 잃는 것은 없음).

### 4.2 로컬 출처 루프 (파일·journal마다 goroutine 하나)

1. 위치를 agent 상태 DB(bbolt, 버킷 `logship`)에서 읽는다. 파일은 `(dev, inode, offset)`, journal은 커서, binlog는 `(파일 이름, offset)`, oplog는 `ts`. 처음 켤 때는 **끝**에서 시작한다. 정책 `backfill_hours`를 주면 그만큼 앞에서 시작한다(파일 안에서 시각으로 찾음).
2. 새 줄을 읽어 한 건으로 묶는다. slow log는 다음 `# Time:`(또는 `# User@Host:`)이 나올 때까지, general log는 다음 줄 머리(시각·연결ID)가 나올 때까지가 한 건이다. 마지막 건은 5초 동안 이어지는 줄이 없으면 끝난 것으로 본다.
3. 묶음이 1,000건 또는 압축 전 4MiB가 되거나 5초가 지나면 보낸다(4.4). 성공하면 위치를 저장한다(LA5). binlog·oplog 요약은 1분 단위로 모아 보낸다.
4. **로그 회전**: inode가 바뀌거나 크기가 위치보다 작아지면, 열어 둔 옛 파일 핸들로 끝까지 읽고 보낸 뒤 새 파일의 처음부터 읽는다(`server_audit`의 번호 회전, logrotate의 이름 바꾸기·copytruncate 모두). 옛 파일이 이미 지워져 끝까지 못 읽었으면 그 사실을 상태에 남긴다(`gap`). binlog는 index 파일 순서로 다음 파일로 넘어간다.
5. 파일이 없으면(엔진 정지, general·audit 꺼짐) 30초마다 다시 본다.

### 4.3 원격 출처 루프

- 맡은 출처마다 goroutine 하나. 위치는 **controller가 가진다**(`log_status.cursor`). 시작할 때 계획에서 받고, 보낼 때마다 상태 보고로 올린다. 그래서 담당을 다른 agent로 바꿔도 이어서 읽는다(7.3).
- S3·CloudWatch 읽기는 7장.

### 4.4 보내기

- 보내는 곳은 계획(4.1)의 `sink`를 따른다. 묶음 형식은 둘 다 같다(표 이름 + JSONEachRow 줄, gzip).
  - `relay`(기본): controller에 `POST /v1/agents/{id}/logs/<table>`, 지금 쓰는 agent API 연결·인증서 그대로. ClickHouse 계정은 받지 않는다. `503`이면 `Retry-After`만큼 기다렸다 다시 보낸다.
  - `direct`: `POST https://<clickhouse>:8443/?query=INSERT INTO dba_logs_<자기 env>.<table> FORMAT JSONEachRow`, `async_insert=1`·`wait_for_async_insert=1`, env별 넣기 계정(계획으로 받아 메모리에만).
- 성공 응답은 ClickHouse에 들어간 뒤에만 온다(둘 다). 그래서 위치 규칙(LA5)은 보내는 곳과 상관없다.
- 보내는 부분은 하나의 인터페이스(`sink`) 뒤에 두어 두 구현을 바꿔 끼운다.
- 실패하면 1초부터 두 배씩 최대 1분까지 기다렸다가 같은 묶음을 다시 보낸다. 그동안 그 출처는 더 읽지 않는다. 중계가 ClickHouse 오류를 그대로 돌려주므로 판단은 같다. 4xx(스키마·권한 오류, 중계의 env·서버 거부)는 재시도해도 소용없으므로 그 출처를 멈추고 상태에 오류를 올린다(controller가 알림).
- 한 줄(건)은 64KiB까지, 쿼리 본문(slow·general·audit·DDL)은 1MiB까지 넣고 넘으면 자르고 `truncated = 1`로 표시한다.

### 4.5 안전장치

- **부하**: 출처마다 초당 5,000건·5MiB를 넘지 않는다(정책으로 낮출 수 있음). 넘으면 늦게 읽을 뿐 버리지 않는다. agent 전체 CPU가 한 코어의 20%를 넘으면 쉬어 가며 읽는다. general log는 양이 커서 기본 한도를 초당 2,000건으로 둔다.
- **DB 접속**: 파일 로그는 DB에 접속하지 않는다. oplog 요약만 드라이버로 읽고, PITR 전송과 같은 연결을 쓴다(PITR이 꺼져 있으면 연결 하나).
- **잠금**: 백업·Job과 함께 돈다. 인스턴스 잠금을 잡지 않는다.
- **메모리**: 출처마다 묶음 하나(4MiB)와 읽는 중인 건 하나만 들고 있는다. binlog는 이벤트 머리와 행 수만 남기고 행 값은 바로 버린다.

### 4.6 지표 (agent `/metrics`)

- `dba_log_lines_total{source,result}` (result: `sent`·`dropped_truncated`·`parse_failed`)
- `dba_log_lag_seconds{source}`: 지금 시각 − 마지막으로 보낸 건의 시각(원격 출처는 원본 시각)
- `dba_log_send_errors_total{source,code}`
- `dba_log_gap_total{source}`: 회전으로 못 읽은 파일 수

### 4.7 상태 보고

- `POST /v1/agents/{id}/log-status`를 1분마다(그리고 오류가 생길 때) 보낸다: 출처마다 상태(`ok`·`waiting`·`failing`·`stopped`), 지연, 마지막 보낸 시각, 마지막 오류, 원격 출처의 위치.

## 5. controller

### 5.1 설정 (`controller.yaml`)

```yaml
log:
  clickhouse_url: https://clickhouse.internal.example:8443   # 비우면 로그 분석 전체가 꺼짐
  database_prefix: dba_logs                                   # dba_logs_prod·_stg·_dev·_global·_all (LA19)
  ca_file: /etc/dba-controller/clickhouse-ca.crt              # 사설 CA일 때
  export_every: 30s                                           # 이벤트 내보내기 주기 (8장)
```

```yaml
  sink: relay                                                 # DB 서버 agent: relay(기본) | direct
  sink_env: {}                                                # env마다 바꾸려면. 예: {dev: direct}
  collector_sink: direct                                      # 수집 agent: direct(기본) | relay (LA33)
  relay:
    max_inflight: 32                                          # 동시에 처리하는 묶음 수
    max_inflight_bytes: 256MiB                                # 받는 중인 본문 합계. 넘으면 503
```

- 계정 비밀번호는 vault(`global_secrets`)에 둔다: `clickhouse.relay`(중계 넣기용), `clickhouse.events`(controller 이벤트 넣기용), `clickhouse.reader`(웹·요약 읽기용), `clickhouse.ingest.collector`(수집 agent 넣기용), `direct`를 쓰는 env만 `clickhouse.ingest.<env>`(DB 서버 agent 넣기용). `dbactl log secret set <이름>`으로 넣는다(Datadog API 키와 같은 방식).
- `sink`를 바꾸면 agent가 다음 계획(1분 안)부터 새 곳으로 보낸다. 보내던 묶음은 끝까지 옛 곳으로 보낸다.

### 5.2 메타DB (마이그레이션 `00xx_log.sql`)

```
log_policies(agent_id, enabled, sources JSON /* ["mysql_error","mysql_slow","mysql_general","mysql_audit","mysql_binlog",
             "mongod","mongod_oplog","journal:system","journal:dba-agent"] */,
             backfill_hours, max_lines_per_sec, updated_by, updated_at)            -- 서버별, 없으면 꺼짐
log_sources(name UNIQUE, env, kind[s3|cloudwatch|rds|ec2|upload], location JSON /* rds는 경로 규칙 */, format, variant, encoding, host_from, skip_managed,
            collector_agent_id, start_at, enabled, note, updated_by, updated_at)   -- 원격 출처
log_host_map(hostname PK, env, engine, pg_prefix, encoding, updated_by, updated_at)  -- dba-agent 없는 EC2 서버(3.5.1)
log_status(agent_id, source, state, lag_sec, last_sent_at, cursor JSON, error, updated_at)  -- PK(agent_id, source)
log_export_cursor(kind, position, updated_at)                                      -- 이벤트 내보내기 위치 (8장). position은 kind마다 형식이 다름
```

모든 테이블·컬럼에 한국어 comment를 단다(DESIGN 4).

### 5.3 감시와 알림 (DESIGN 9.6에 더함)

| 사건 | 등급 |
|---|---|
| 출처가 15분 넘게 `failing`이거나 지연이 15분을 넘음 (출처마다 한 번, 회복하면 info) | warning |
| 원격 출처의 담당 agent가 오프라인 (`offline_after`) | warning |
| 회전으로 못 읽은 파일 생김(`gap`) | info |

### 5.4 운영자 API

| 경로 | 권한 |
|---|---|
| `GET/PUT /v1/log-policies`, `GET/PUT /v1/log-policies/{host}` | 읽기 viewer, 쓰기 그 env operator |
| `GET/PUT/DELETE /v1/log-sources`, `/v1/log-sources/{name}` | 읽기 viewer, 쓰기 그 env admin(IAM 권한이 걸린 일이라) |
| `GET /v1/log-status` | viewer |
| `GET /v1/logs/search?host=&source=&since=&until=&q=&level=` | 9장 |
| `GET /v1/logs/slow?host=&since=&until=&group=fingerprint` | 9장 |
| `GET /v1/logs/queries?host=&kind=general\|audit&user=&op=&since=&until=` | 9장 |
| `GET /v1/logs/changes?host=&since=&until=&object=` | 9장 |

controller는 검색·집계 요청을 정해진 SQL 틀로만 ClickHouse에 보낸다(읽기 계정). 사용자가 SQL을 직접 보내는 경로는 없다. 직접 SQL은 ClickHouse 클라이언트로 한다(9장).

### 5.5 로그 중계

agent가 보낸 묶음을 받아 ClickHouse에 넣는 기능이다. 기본 보내는 곳이다(LA4).

**배치**
- **dba-controller 프로세스 안에서 돈다.** 따로 띄우는 바이너리·systemd 서비스·실행 옵션이 없다. `log.clickhouse_url`이 있고 `sink`가 `relay`인 env가 있으면 켜진다.
- 기존 agent API 리스너(8443, mTLS)의 새 경로 `POST /v1/agents/{id}/logs/{table}`로 받는다. 새 포트·보안 그룹이 없다.
- 인증서 확인은 다른 agent API와 같은 미들웨어를 쓴다: controller CA가 발급한 인증서, CN = 경로의 `{id}`, 메타DB `agents`의 `cert_serial`·`pending_serial`과 맞음. 지워진 agent·교체된 인증서는 거부된다.
- 디스크·메타DB에 쌓지 않는다. 받은 묶음을 ClickHouse에 넣고 성공하면 그때 agent에 성공을 돌려준다. controller가 멈추면 agent는 위치를 옮기지 않고 기다린다(LA5).

**controller를 보호하는 장치** (로그 양이 Job·웹·알림 처리를 밀어내지 않게)
- 동시 처리 묶음 수(`relay.max_inflight`, 32)와 받는 중인 본문 합계(`relay.max_inflight_bytes`, 256MiB)에 상한을 둔다. 넘으면 바로 `503`과 `Retry-After`를 돌려준다. agent는 그 시간 뒤 다시 보낸다(4.4).
- 묶음 하나는 16MiB까지(넘으면 413). 본문은 메모리에 한 번만 두고 그대로 ClickHouse에 흘려 보낸다(gzip을 풀지 않고 넘김, 줄 확인은 풀면서 흐름으로).
- ClickHouse용 HTTP 클라이언트를 따로 두고 시간 제한(30초)을 건다. ClickHouse가 느려도 다른 API의 연결·고루틴을 잡지 않는다.
- 그래도 양이 controller에 부담이면 그 env를 `direct`로 바꾼다(5.1 `sink_env`). controller를 늘리지 않는다.

**확인 (묶음마다)**
1. 인증서: 위 미들웨어. CN이 agent ID, OU가 env다.
2. 표 이름이 넣을 수 있는 표(`logs`, `slow_queries`, `query_events`, `change_events`)인지.
3. 로컬 출처의 줄은 `env`가 인증서 env와, `host`가 그 agent의 hostname과 같아야 한다. 원격 출처(`s3:`·`cw:`·`rds:`)의 줄은 그 agent가 그 출처의 수집 담당이고 `env`가 그 출처의 env여야 한다(메타DB `log_sources`, 1분 캐시). 어긋나면 묶음 전체를 403으로 거부한다.
   - 넣을 데이터베이스는 그 줄의 env(위에서 확인한 값)로 정한다. 수집 agent는 기본이 `direct`라 보통 이 경로를 쓰지 않는다(LA33).
4. `dba_logs_<줄의 env>.<표>`에 `INSERT … FORMAT JSONEachRow`, `async_insert=1`·`wait_for_async_insert=1`, 계정 `relay`(vault `clickhouse.relay`, 6.5). 여러 agent의 작은 묶음을 ClickHouse가 모아 큰 조각으로 쓴다.

**지표·알림**: controller `/metrics`에 받은 묶음·줄·거부(이유별)·503·ClickHouse 오류·지연을 더한다. Prometheus 규칙: 중계의 ClickHouse 넣기 실패가 5분 이어지면 `DBALogRelayFailing`, 거부·503 급증은 경고(DESIGN 9.3). controller 자체가 멈추면 기존 controller 다운 알림이 간다.

## 6. ClickHouse

### 6.1 배치

- DBA팀이 운영하는 ClickHouse(최신 버전, LA10). 처음에는 노드 하나.
- 데이터베이스(LA19):

| 데이터베이스 | 들어 있는 것 |
|---|---|
| `dba_logs_prod`, `dba_logs_stg`, `dba_logs_dev` | 6.2의 표 다섯 개(`logs`, `slow_queries`, `query_events`, `change_events`, `events`). 구조는 같고 이름만 다르다 |
| `dba_logs_global` | `events`만: env가 없는 controller 이벤트(vault, 보존 주기, controller 로그) |
| `dba_logs_all` | 조회용 뷰만: `CREATE VIEW dba_logs_all.logs AS SELECT * FROM merge('^dba_logs_(prod\|stg\|dev)$', '^logs$')` 등. env를 넘어 볼 사람만 권한을 받는다 |

- 표 안의 `env` 열은 그대로 둔다(뷰에서 env를 구분하려고). agent·controller는 데이터베이스와 같은 env만 넣는다.
- 네트워크: DB 서버 → controller 8443(이미 열려 있음), controller 서버(중계·수집 agent) → ClickHouse 8443. `direct`를 쓰는 env만 그 env의 DB 서버 → ClickHouse 8443도 연다.
- 접속은 HTTPS(8443)만 연다. 보안 그룹은 controller 서버·운영자 접속 서버에서만(`direct` env는 그 env의 DB 서버도).
- 스키마는 `deploy/clickhouse/schema.sql`(env 이름을 변수로 둔 한 벌)과 번호 붙인 변경 파일로 둔다. 운영자가 env마다 `clickhouse-client --param_env=prod`처럼 적용한다. 보존(TTL)은 env마다 다르게 둘 수 있다. controller는 시작할 때 각 데이터베이스의 `schema_version`을 읽어 기대 버전과 다르면 경고 로그·알림을 남긴다(로그 분석만 멈추고 controller는 뜬다).

### 6.2 표

모든 표에 공통 열 `ts DateTime64(6,'UTC')`, `env`, `host`, `managed Bool`, `engine`, `source`, `row_id UInt64`, `ingested_at DateTime64(3,'UTC') DEFAULT now64(3)`이 있다(아래에서는 줄임). 엔진은 모두 `ReplacingMergeTree(ingested_at)`, 문자열 본문은 `CODEC(ZSTD(3))`.

| 표 | 넣는 것 | 고유 열 | 정렬 키 · 파티션 · 보존(기본) |
|---|---|---|---|
| `logs` | error log, mongod log, OS·journal, MSSQL ERRORLOG, Windows 이벤트 | `level`, `component`(MySQL `[Server]`·`[InnoDB]`, mongod `c`), `code`(MY-010116, mongod `id`, 이벤트 ID), `message`, `attrs Map(String,String)` | `(env, host, source, ts, row_id)` · 일 · 30일 |
| `slow_queries` | MySQL·RDS slow log, mongod Slow query, MSSQL XE | `user`, `client`, `db`, `ns`, `op`, `duration_ms`, `lock_ms`, `rows_sent`, `rows_examined`, `keys_examined`, `plan`, `fingerprint UInt64`, `fp_text`, `query`, `truncated` | `(env, host, ts, row_id)` · 일 · 90일 |
| `query_events` | general log, audit log(MySQL server_audit, RDS·Aurora audit, MSSQL audit, MongoDB audit) | `kind`(`general`·`audit`), `user`, `client`, `conn_id`, `query_id`, `op`(CONNECT·QUERY·Query·Connect …), `db`, `object`, `retcode Int32`, `query`, `truncated` | `(env, host, kind, ts, row_id)` · 일 · general 7일, audit 400일(LQ13) |
| `change_events` | binlog·oplog 요약(LA12) | `kind`(`summary`·`ddl`·`big_txn`), `db`, `object`(테이블·컬렉션), `op`(insert·update·delete·ddl·command), `events`, `rows`, `bytes`, `pos`(GTID·binlog 위치 또는 oplog `ts`), `statement`(DDL·명령만) | `(env, host, ts, row_id)` · 일 · 90일 |
| `events` | controller 이벤트(8장) | `kind`(job·audit·conf_change·alert·diag·controller_log), `ref`, `actor`, `action`, `state`, `text`, `attrs` | `(env, host, ts, row_id)` · 월 · 400일 |

- `change_events`의 `summary`는 1분마다 `(db, object, op)` 한 행: 그 분의 이벤트 수·행 수·크기. `big_txn`은 한 트랜잭션이 1만 행 또는 64MiB를 넘을 때 건별. `ddl`은 DDL·oplog `c` 명령 건별.
- general log는 양이 가장 크므로 보존을 짧게 둔다. audit은 감사 목적으로 길게 둔다(LQ13).
- 실제 `CREATE TABLE` 문은 L0에서 `deploy/clickhouse/schema.sql`로 쓴다.

### 6.3 중복 (`row_id`)

같은 건을 두 번 보내도(재시도, agent 재시작, 담당 교체) 한 행으로 남도록 건마다 정해진 `row_id`를 붙인다.

| 출처 | row_id = xxhash64 of |
|---|---|
| 로컬 파일 | host, source, 파일 inode, 건이 시작하는 byte offset |
| journal | host, `__CURSOR` |
| binlog 요약 | host, 분, db, object, op (건별 행은 binlog 파일 이름과 이벤트 offset) |
| oplog 요약 | host, 분, ns, op (건별 행은 oplog `ts`) |
| S3 | 출처 이름, 객체 키, 건이 시작하는 byte offset (ETag는 넣지 않음, 3.5) |
| CloudWatch | 출처 이름, 건의 첫 `eventId` |
| Windows 이벤트 로그 | host, 채널, `EventRecordID` |
| controller 이벤트 | kind, 메타DB 행의 키(id, object_key, capture ID) |

ReplacingMergeTree는 병합 때 중복을 지운다. 병합 전의 짧은 창을 위해 요약·화면의 조회는 좁은 시간 범위에 `FINAL`을 붙인다. binlog 요약은 분이 끝난 뒤 한 번 보내므로 같은 분의 행이 갈라지지 않는다.

### 6.4 지문 (fingerprint)

- MySQL: 숫자·문자열 리터럴을 `?`로, `IN (?, ?, …)`을 `IN (...)`로, 공백을 하나로 바꾸고 소문자로 만든 문장의 xxhash64. pt-query-digest의 지문과 같은 규칙을 따른다. general·audit의 `query`에도 같은 지문을 붙일 수 있다(L1 실측 후).
- MongoDB: `command`의 모양(키 이름과 연산자, 값은 `?`)을 정렬한 문자열의 xxhash64.
- MSSQL: MySQL 규칙에 `N'…'` 문자열, `@변수`를 더한다.
- PostgreSQL: MySQL 규칙에 `$1` 같은 자리표시자, `'…'::type` 형 변환을 더한다.
- 지문 코드는 `internal/logparse/`에 두고, 실측 샘플로 골든 시험을 한다.

### 6.5 계정과 권한

| 계정 | 권한 | 쓰는 곳 |
|---|---|---|
| `relay` | 모든 env 데이터베이스의 `logs`, `slow_queries`, `query_events`, `change_events`에 `INSERT`만 | controller의 로그 중계(기본, 5.5). env는 controller가 인증서로 정한다 |
| `ingest_collector` | 모든 env 데이터베이스의 같은 표에 `INSERT`만 | controller 서버의 수집 agent(LA33) |
| `ingest_prod`·`ingest_stg`·`ingest_dev` | 자기 env 데이터베이스의 같은 표에 `INSERT`만 | `direct`를 쓰는 env의 DB 서버 agent만. `relay`만 쓰면 만들지 않는다 |
| `events` | 모든 env와 `dba_logs_global`의 `events`에 `INSERT` | controller |
| `reader` | `dba_logs_*` 전부 `SELECT` | controller(화면·요약). 권한 판단은 controller API가 한다(9장) |
| 사람 계정 | 볼 env의 데이터베이스에 `SELECT`. env를 넘어 볼 사람만 `dba_logs_all` | ClickHouse 클라이언트로 직접 조회 |

- 기본 구성에서는 ClickHouse 넣기 계정이 controller 서버(중계의 `relay`, 수집 agent의 `ingest_collector`)에만 있고 DB 서버에는 없다. ClickHouse 8443은 controller 서버·운영자 접속 서버에서만 열면 된다.
- `direct`에서는 dev 넣기 계정이 새어도 prod 데이터베이스에는 쓸 수 없다(LA19). 이때는 DB 서버·수집 담당 서버에서도 8443이 열려 있어야 한다.

## 7. 원격 출처 읽기

### 7.0 수집 주기

| 출처 | 확인 주기 | ClickHouse에 보이기까지 | 정하는 것 |
|---|---|---|---|
| 로컬 파일·journal | 계속 읽음(새 줄이 오면 바로) | 5초 안팎(묶음 5초) | — |
| CloudWatch | 그룹마다 30초(기본) | 이벤트가 CloudWatch에 들어온 뒤 30초~1분. RDS가 CloudWatch에 올리는 지연이 더해진다 | API 할당량(아래) |
| S3 | 출처마다 1분(기본) | 파일이 S3에 올라온 뒤 1~2분. **파일을 올리는 주기가 지연을 정한다**(1시간마다 회전·업로드하면 최대 1시간 늦음) | 올리는 쪽의 주기 |
| RDS 발견(3.4) | 10분 | 새 인스턴스·새로 켠 내보내기를 10분 안에 따라감 | — |

- 주기는 출처마다 바꿀 수 있다(CloudWatch 10초~10분, S3 30초~1시간).
- **CloudWatch API 할당량**: `FilterLogEvents`는 계정·리전마다 초당 호출 수 할당량이 있고, 그 계정의 다른 도구와 나눠 쓴다(값은 서비스 할당량 콘솔에서 확인, LQ22). 담당 agent는 할당량의 일부(기본 초당 3회)만 쓰고, 그룹을 돌아가며 읽는다. 그래서 그룹이 많으면 그룹마다의 실제 주기가 길어진다: `실제 주기 = max(설정 주기, 그룹 수 ÷ 초당 호출 수)`. 예: 그룹 400개(인스턴스 100개 × 종류 4개)를 초당 3회로 읽으면 그룹마다 약 2분 13초. 이벤트가 없는 그룹은 주기를 두 배씩 늘려 최대 5분까지 쉬고, 이벤트가 생기면 원래 주기로 돌아간다.
- 지연이 더 짧아야 하거나 그룹이 아주 많으면 구독 필터로 밀어 넣는 방식을 쓴다(LQ10).

### 7.1 S3

- `ListObjectsV2(prefix)`로 새 객체를 찾는다. 위치는 "처리를 끝낸 가장 큰 키"와 그 뒤로 끝낸 키·ETag 집합(최근 1,000개)이다. 키가 시각 순이 아닌 출처도 있으므로 매번 `start_after = 위치 − lookback`(정책, 기본 24시간 분량의 키 접두어)부터 다시 보고, 끝낸 집합에 같은 ETag로 있는 것은 건너뛴다.
- 객체 하나를 끝까지 읽어 보낸 뒤 끝낸 것으로 친다. 큰 객체(압축 전 256MiB 넘음)는 묶음마다 객체 안 offset을 위치로 남겨 중간부터 이어 읽는다. binlog 객체는 이벤트 경계를 위치로 쓴다.
- `.gz`·`.zst`는 풀어서 읽는다. 다른 압축은 `parse_failed`.
- 주기는 1분. 한 번에 객체 100개까지.

### 7.2 CloudWatch Logs

- `FilterLogEvents(logGroupName, logStreamNamePrefix, startTime, endTime)`로 끌어온다. 위치는 마지막으로 보낸 이벤트의 `timestamp`. CloudWatch는 늦게 도착하는 이벤트가 있으므로 다음 조회는 `위치 − 5분`부터 하고, 겹친 건은 `eventId`로 만든 `row_id`가 합친다(6.3).
- 그룹 접두어로 등록한 출처(RDS 인스턴스 전체 등)는 `DescribeLogGroups`로 10분마다 그룹 목록을 새로 받는다.
- 주기는 30초. 한 번에 1MB(응답 한 쪽) 단위로 `nextToken`을 따라간다.
- API 제한(계정·리전 공통 TPS)에 걸리면(`ThrottlingException`) 기다렸다 다시 한다. 출처가 많아지면 출처마다 주기를 늘린다.

### 7.3 담당 agent

- 담당은 출처마다 `collector_agent_id` 하나다. 기본 담당은 **controller 서버에 설치한 dba-agent**다(LA21). 이 agent는 엔진이 없고, 인벤토리에 `log_collector: true`로 표시된다(`dbactl log collector set <host>`, 감사 `log.collector`).
- 수집 agent는 **모든 env의 출처**를 맡을 수 있다. 줄의 `env`는 출처 정의의 env를 쓴다. agent 자신의 env(인증서 OU)는 **prod**로 등록한다(2026-12-23 결정). 그래서 이 agent의 상태·알림·감사는 prod로 다뤄지고, 수집 담당 지정(`dbactl log collector set`)은 prod 권한이 필요하다. 중계로 보낼 때(`collector_sink: relay`)는 중계가 "줄 env = 인증서 env" 대신 "줄 env = 그 출처의 env"를 확인한다(5.5 3번).
- 수집 agent는 DB Job을 받지 않는다(엔진이 없음). OS 패치처럼 서버 단위 Job은 controller 서버에서는 하지 않는다(운영자가 직접).
- controller 서버의 CPU·메모리에 수집 부하(S3 내려받기·압축 풀기·해석)가 더해진다. **systemd 자원 제한은 두지 않는다**(2026-12-23 결정). 대신 agent 코드가 사용량을 묶는다: 동시에 읽는 원격 출처는 4개, S3 객체는 내려받으며 흐름으로 풀고 해석(전체를 메모리에 올리지 않음), 묶음은 16MiB까지. agent `/metrics`의 CPU·메모리와 수집 지연을 보고, 부족하면 같은 역할의 agent를 다른 EC2에 더 두고 출처를 나눈다.
- 담당이 오프라인이면 알림(5.3)을 보내고, 사람이 `dbactl log source set <이름> --collector <host>`로 바꾼다. 위치는 controller에 있으므로 새 담당이 이어서 읽는다. 자동 교체는 하지 않는다(두 대가 같은 출처를 읽는 시간을 피함).

### 7.4 IAM과 등록 확인

- 담당 agent의 Instance Role에 더한다. **정적 access key는 쓰지 않는다**(DESIGN 3.4).
  - S3: 백업 버킷은 controller 서버 Role에 이미 읽기가 있다(`backups/*/*/logs/`). 그 밖의 출처 경로에 `s3:GetObject`, `s3:ListBucket`(prefix 조건). 쓰기는 없다.
  - CloudWatch: `logs:FilterLogEvents`, `logs:DescribeLogStreams`, `logs:DescribeLogGroups`. 대상 그룹은 `/aws/rds/*`, `/aws/ec2/instance/*`, `/datadog/ec2`, 그리고 규칙 C의 hostname 그룹들이다. 규칙 C는 접두어가 없어 서버를 더할 때마다 정책에 그룹을 더하거나, 이 세 동작(읽기만)을 계정의 모든 그룹에 허용해야 한다(LQ25).
  - EC2 발견(3.5.1): `ec2:DescribeInstances`(태그 읽기만).
  - RDS 발견(3.4): `rds:DescribeDBInstances`, `rds:DescribeDBClusters`, `rds:ListTagsForResource`, `rds:DescribeDBParameters`(PostgreSQL 머리, LA29), `rds:DescribeOptionGroups`(MSSQL audit 버킷). 모두 읽기만.
  - controller 서버의 Instance Role에 붙인다. 모든 env의 출처를 읽으므로 env 태그 조건 대신 **출처로 등록할 버킷·prefix·로그 그룹을 정책에 나열**한다(`*` 금지). 쓰기·삭제는 없다.
- 다른 AWS 계정의 로그는 1차 범위가 아니다(LQ5).
- 등록할 때 controller는 `log_source_check` Job을 담당 agent에 보내 목록·첫 객체(또는 첫 이벤트) 읽기와 형식 해석을 시험한다. 실패하면 출처를 켜지 않는다(`storage_check`와 같은 방식).

## 8. controller 이벤트 내보내기

- `export_every`마다 메타DB에서 `log_export_cursor`의 위치 다음부터 읽어 env의 `dba_logs_<env>.events`(env가 없으면 `dba_logs_global.events`)에 넣고, 성공하면 위치를 옮긴다(LA5와 같음).

| kind | 메타DB | 위치 | 넣는 것 |
|---|---|---|---|
| `job` | `job_events` (+ `jobs`) | `id` | Job ID, 종류, 상태 변화, 메시지, 실행자. 변경(change)·롤아웃 단계도 Job이라 여기에 들어온다(`change_id`·`rollout_id`는 attrs) |
| `audit` | `audit_log` | `id` | actor, action, target, params(비밀 값은 원래 없음) |
| `conf_change` | `conf_copies` (`change_kind`가 있는 것) | `(detected_at, object_key)` | 파일, 바뀐 종류(직접 수정·Job), job_id |
| `alert` | `alert_log` | `id` | 등급, 내용. 결과는 넣을 때의 값이다(나중에 바뀐 결과는 따라가지 않음) |
| `diag` | `diag_captures` | `(started_at, id)` | 트리거, 값, capture ID |

- 시각 기준 위치는 같은 시각에 늦게 쓰인 행을 놓칠 수 있으므로 1분 겹쳐 읽는다. 겹친 행은 `row_id`가 합친다(6.3).
- controller 여러 대가 떠 있으면 `log_export_cursor` 행을 `SELECT … FOR UPDATE`로 잡은 한 대만 내보낸다.
- dba-controller 자신의 로그는 `slog` 핸들러 하나를 더 두어 warn 이상만 `kind = controller_log`로 같은 경로에 넣는다.

## 9. 보기와 권한

- **웹 '로그' 메뉴** (단계 L4):
  - 검색: 서버·출처·등급·기간·포함 검색어. 결과는 시각순, 100건씩.
  - slow query: 지문별 묶음(건수, 합계·p95 시간, 처음·마지막 시각), 지문을 누르면 그 건들.
  - 쿼리 기록(general·audit): 사용자·작업·DB·대상·결과로 거름. 로그인 실패(audit `FAILED_CONNECT`)만 보기.
  - 변경: 테이블(컬렉션)별 분당 쓰기량 그래프, DDL 목록.
  - 서버 상세에 "최근 오류 로그" 카드.
- **권한**: viewer는 dev·stg 전부와 prod의 error·mongod·OS 로그, 변경 요약(건수·크기)을 본다. **prod의 쿼리 원문(slow `query`, general·audit `query`, DDL `statement`, mongod slow의 `command`)은 operator 이상**이다(LA7, diag Q4와 같음). 이 판단은 controller API가 한다. prod 원문을 본 것은 감사 로그 `log.view`(하루 한 번, 서버마다)로 남긴다. audit의 접속 기록(사용자·호스트·결과, 원문 없음)은 viewer가 본다.
- **ClickHouse 직접 조회**: 사람 계정에 볼 env의 데이터베이스 권한만 준다(LA19). prod 원문을 볼 사람에게만 `dba_logs_prod`를 연다. 계정 관리는 ClickHouse 운영 쪽 일이다(LA10).

## 10. 첫 기능: 알림 요약 (단계 L5)

D22·DESIGN 11.2-1의 첫 기능을 이 수집 위에 얹는다.

1. controller가 알림(9.6)을 보낼 때, 서버(host)가 있는 알림이면 요약 작업을 큐에 넣는다. Slack 전송이 thread `ts`를 돌려받도록 bot token 방식(`chat.postMessage`)을 쓴다. incoming webhook은 `ts`를 주지 않는다(LA37).
2. ClickHouse에서 알림 시각 전후 30분, 같은 host의 `logs`(warning 이상과 그 앞뒤 줄), `slow_queries` 상위 지문 10개, `change_events`(쓰기량이 튄 테이블, DDL), `query_events`의 로그인 실패 건수, `events`를 읽는다. 입력은 64KiB 안으로 줄인다(같은 줄 반복은 개수로 접음).
3. 모델에 보내 요약(무슨 일, 근거 줄, 같은 시간대의 작업, 볼 곳)을 받아 같은 스레드에 붙인다. 요약도 **글자만** 쓴다(이모지·아이콘·이미지 없음, DESIGN 9.6). 모델은 외부 API로 시작한다(D22). 프롬프트·응답은 `alert_log`와 연결해 남긴다.
4. **읽고 요약만 한다.** Job을 만들거나 설정을 바꾸지 않는다. 같은 서버의 요약은 10분에 한 번만 한다.

외부 API에 prod 원문을 마스킹 없이 보낸다(LQ8 답, LA38). 모델 API 키는 vault에 둔다. bot token은 vault `slack.bot_token`이다(LA37).

## 11. dbactl

```bash
dbactl log policy set db-prod-01 --enable --sources mysql_error,mysql_slow,mysql_audit,mysql_binlog,journal:system
dbactl log policy list
dbactl log source add rds-prod --env prod --kind rds --region ap-northeast-2 \
       --collector dba-controller-01                      # RDS·Aurora 인스턴스를 찾아 있는 로그만 읽음(3.4)
dbactl log source add ec2-cw --kind ec2 --region ap-northeast-2 --default-env prod --collector dba-controller-01   # 3.5.1
dbactl log source add ec2-s3 --kind upload --collector dba-controller-01                                        # 3.5.2
dbactl log rds list --env prod                          # 인스턴스·로그 종류마다 찾은 경로(cloudwatch·s3·absent)
dbactl log source add win-errorlog --env prod --kind s3 --bucket dba-logs --prefix prod/ --format mssql_error \
       --encoding utf-16le --host-from 'key:prod/(?P<host>[^/]+)/mssql_error/' --collector dba-controller-01
dbactl log source set rds-prod --collector dba-collector-02
dbactl log status                       # 출처마다 상태·지연·오류
dbactl log search --host db-prod-01 --since -1h --level error
dbactl log slow --host db-prod-01 --since -24h --top 20
dbactl log queries --host db-prod-01 --kind audit --op FAILED_CONNECT --since -24h
dbactl log changes --host db-prod-01 --since -1h
dbactl log secret set clickhouse.ingest.prod
```

## 12. 시험

- **파서**(`internal/logparse`): 실측 샘플로 골든 시험과 fuzz.
  - MySQL 8.4·9.7·26.10: error, slow, general, server_audit, binlog(행 기반, 트랜잭션 압축 켬·끔, 큰 트랜잭션, DDL).
  - mongod 8.3·9.0 JSON log(Slow query 포함), oplog 요약.
  - journal JSON, rsyslog messages.
  - RDS MySQL·Aurora MySQL의 error·slowquery·general·audit, RDS·Aurora PostgreSQL의 postgresql 로그(기본·사용자 `log_line_prefix`, pgaudit), RDS MSSQL의 error·agent(CloudWatch 이벤트 그대로).
  - MSSQL ERRORLOG(UTF-16LE), Windows 이벤트 XML·JSON 내보내기(LQ18 형식).
  - 여러 줄 건, 잘린 건, 현지 시각 → UTC, 지문.
- **agent**: 회전(이름 바꾸기·copytruncate·server_audit 번호 회전·binlog 다음 파일), 끝부분 건 완성 시간, 재시작 뒤 위치, ClickHouse 실패 중 위치가 그대로인지, 4xx에서 출처 멈춤, 한도, binlog 해석 중 메모리.
- **원격**: S3는 SeaweedFS(실습 `dbaagent-lab-s3`)나 MinIO, CloudWatch·RDS API는 가짜 서버(HTTP)로 목록·토큰·늦은 이벤트·쪼개진 여러 줄 건·throttling·그룹 접두어·발견(있음·없음·생김·지워짐)·할당량 나눠 쓰기.
- **ClickHouse**: 시험용 컨테이너(`DBA_TEST_CLICKHOUSE_URL`)로 스키마 적용, 넣기, 중복 합치기(`FINAL`), 권한(ingest·relay 계정의 SELECT 거부).
- **중계**: 다른 CA·교체된 인증서·지워진 agent 거부, env·host가 다른 줄 거부, 수집 담당이 아닌 원격 출처 줄 거부, ClickHouse 실패 시 agent에 실패를 돌려줌(위치가 그대로인지), 상한을 넘으면 503이고 그동안 Job·웹 API가 정상 응답하는지, `relay`↔`direct` 전환.
- **e2e**: controller(메모리 store) + agent + ClickHouse 컨테이너로 정책 켜기 → 줄 쓰기 → 화면 검색까지.
- **실습**: MySQL 9.7·26.10, MongoDB 9.0 서버에서 부하를 걸고 slow·general·audit·binlog 양, agent CPU, 지연을 잰다.

## 13. 단계

| 단계 | 내용 | 끝났다는 기준 |
|---|---|---|
| L0 | ClickHouse 준비(env별 데이터베이스, 계정, 스키마), 실측 로그 샘플 모으기(로컬·RDS·Aurora·업로드 파일) | 샘플과 스키마 v1이 저장소에 있음 |
| L1 | 로컬 Linux 텍스트 로그: MySQL error·slow·general·audit, mongod, OS journal. 파서·지문, 정책·계획·상태 API, 메타DB, 로그 중계와 `direct` | 실습 서버의 로그가 1분 안에 ClickHouse에 보임, 회전·재시작·ClickHouse 정지 시험 통과 |
| L2 | 원격 텍스트 로그: RDS·Aurora 발견과 수집(CloudWatch, MSSQL audit), EC2 업로드 발견과 수집(`ec2` CloudWatch, `upload` S3). 담당 agent, `log_source_check`, IAM 문서 | 엔진마다(MySQL·PostgreSQL·MSSQL) RDS 인스턴스 하나와 업로드 출처 하나 수집, 내보내기를 끈 종류는 `absent`, 담당 교체 시 이어 읽기 |
| L3 | binlog·oplog 변경 요약(로컬, S3에 올린 binlog) | 실습에서 일부러 낸 대량 쓰기·DDL이 `change_events`에 보임, agent 메모리 한도 안 |
| L4 | controller 이벤트 내보내기, 웹 '로그' 화면, dbactl, 권한·감사 | 화면에서 서버 하나의 1시간 로그·slow 지문·쿼리 기록·변경량을 봄 |
| L5 | 알림 요약(10장) | 실습에서 일부러 낸 장애 알림에 요약이 스레드로 붙음 |
| L6 | Windows 로컬(MSSQL·OS 이벤트 로그). Windows dba-agent(DESIGN 11.2-8) 뒤 | Windows 시험 서버의 ERRORLOG·XE slow·audit·이벤트 로그 수집 |

## 14. 정할 것

항목은 **막는 단계**(13장) 순서로 둔다. 종류가 "사실"이면 조사해서 답이 나오고, "결정"이면 고를 사람이 정한다. "답이 없으면"은 그 단계를 시작할 때까지 답이 없을 때 쓰는 값이다.

### 14.0 정한 것 (2026-12-23)

| # | 답 | 반영 |
|---|---|---|
| LQ3 | ClickHouse는 DBA팀이 운영, 최신 버전, DB 서버·controller에서 접속 가능 | LA10, 6.1 |
| LQ4 | 보존은 제안대로 | LA16, 6.2 |
| LQ11 | slow 기준은 지금 값 그대로 | LA17 |
| LQ13 | general·audit은 서버에서 켜지 않고 수집 기능만 만든다 | LA15 |
| LQ1a | RDS는 MySQL·PostgreSQL·MSSQL, Aurora는 MySQL·PostgreSQL. 로그 내보내기는 엔진·서버마다 선택. 경로는 서버마다 규칙이 있으니 추정해서 찾고, 없으면 수집 안 함 | LA18, 3.4 |
| LQ9 | env마다 데이터베이스 | LA19, 6.1 |
| LQ15 | OS 로그 범위는 제안대로 | LA20, 3.2 |
| LQ2 | 수집 담당은 controller 서버의 dba-agent 하나(2026-12-23 변경. 처음 답은 env마다 전용 EC2) | LA21 |
| LQ5 | 같은 AWS 계정만(리전은 여럿) | LA22 |
| LQ10 | CloudWatch는 끌어오기만 | LA23 |
| LQ12 | binlog·oplog 요약만, Go 라이브러리로 행 수 | LA24 |
| LQ14 | MongoDB audit 대상 없음 | LA25 |
| LQ16 | 관리 서버는 원격에서 건너뜀 | LA26 |
| LQ18 | Windows 이벤트 로그는 XML·JSON만 | LA27 |
| LQ20 | RDS MSSQL은 error·agent만(audit은 LQ23) | LA28 |
| LQ21 | PostgreSQL 머리는 파라미터 그룹에서 읽음 | LA29 |
| LQ22 | CloudWatch API 초당 3회 나눠 씀 | LA30 |
| LQ23 | RDS MSSQL audit은 SQL로 읽음(A) | LA31 |
| LQ24 | Vector는 지금 쓰지 않음 | LA32 |
| LQ19 | RDS 로그를 S3에 올리는 사내 파이프라인 없음 | LA36 |
| LQ7 | Slack bot token 있음. vault `slack.bot_token`, 스레드 답글 | LA37 |
| LQ8 | 외부 모델에 prod 로그 원문(마스킹 없음) | LA38 |
| LQ1b | EC2의 CloudWatch는 배치 규칙 A·B·C, S3는 백업과 같은 배치, ERRORLOG 원본 UTF-16LE(BOM), PostgreSQL 머리 `%t:%r:%u@%d:[%p]:` | LA34, LA35, 3.5 |
| (v0.2) LQ6 | general·audit·binlog를 넣는다 | LA12, LA15 |

### 14.1 한눈에 (남은 것)

| # | 항목 | 막는 단계 | 종류 | 답할 사람 | 답이 없으면 |
|---|---|---|---|---|---|
| LQ25 | 규칙 C(그룹 = hostname) 때문에 CloudWatch 읽기 IAM을 계정의 모든 그룹에 줄지, 서버를 더할 때마다 그룹을 정책에 더할지 | L2 (규칙 C) | 결정 | DBA팀·보안 담당 | 정책에 그룹을 하나씩 나열(`*` 없음) |
| LQ17 | Windows dba-agent 시기와 MSSQL 권한 | L6 | 결정 | DBA팀 | 업로드로만 모음(LA14) |

이제 **L0·L1은 바로 시작할 수 있다**(막는 항목 없음). L2도 RDS·Aurora(CloudWatch)와 EC2 업로드의 경로 규칙이 정해져 시작할 수 있다. 남은 것은 규칙 C의 IAM 범위(LQ25)다.

**LQ1b. EC2 업로드** (정함)
- 정함: CloudWatch는 배치 규칙 A·B·C(LA34, 3.5.1), S3는 백업과 같은 배치(LA35). 둘 다 서버 목록 없이 발견한다.
- 남은 것:
  - 정함(2026-12-23): `{db}`는 서버 hostname, 올리는 도구는 CloudWatch agent, 배치는 규칙 A·B·C(실제 설정 두 벌, 3.5.1), `{type}`은 `error`·`slowquery`·`general`·`audit`와 별칭, `timestamp_format`은 없고 여러 줄은 slow만, EC2에 env 태그 없음(→ S3 키·`dbactl log ec2 map`, 없으면 수집 안 함), S3 업로드는 지금 새 배치로 바꿈(3.5.1, 3.5.2).
  - 정함: EC2 PostgreSQL 서버의 `log_line_prefix`는 `%t:%r:%u@%d:[%p]:`(RDS 기본과 같음). 시각(`%t`, 초 단위·시간대 이름), 클라이언트 주소·포트(`%r`), 사용자@DB(`%u@%d`), PID(`%p`)를 머리에서 나눈다. 다른 머리를 쓰는 서버가 생기면 `dbactl log ec2 map <hostname> --pg-prefix '<값>'`으로 정한다.
  - 정함: MSSQL ERRORLOG 원본은 UTF-16LE(BOM). CloudWatch로 받으면 이미 UTF-8이라 수집 쪽은 할 것이 없다. S3 원본 파일은 BOM으로 판단한다. CloudWatch agent는 변환 파일 대신 `"encoding": "utf-16le"`로 원본을 올리기를 권한다(3.5.1).

**LQ23 결정에 따라 L2에서 할 일 (LA31)**
- RDS MSSQL 인스턴스마다 읽기 전용 로그인을 DBA가 만든다. 비밀번호는 controller vault에 둔다(`dbactl log secret set rds.mssql.<인스턴스>`, 같은 이름의 로그인을 쓰면 env마다 하나). RDS SQL Server는 IAM 인증이 없어 비밀번호 방식이다.
- 그 로그인에 필요한 최소 권한(`rds_fn_get_audit_file` 실행)과 controller 서버 → 인스턴스 1433 포트 접근을 L2에서 확인한다.
- 옵션 그룹의 보관(`RETENTION_TIME`)을 켠다. 꺼져 있으면 파일이 S3로 올라간 뒤 인스턴스에서 지워져 SQL로 읽을 수 없다.

### 14.2 LQ9. env 격리 수준 (정함: B, LA19)

ClickHouse에 env(prod·stg·dev)를 어떻게 나눠 담을지다. 막고 싶은 것은 두 가지다: (가) dev 넣기 계정이 새어도 prod 행을 쓰거나 지우지 못하게, (나) dev만 볼 사람이 prod를 못 보게.

| | A. 데이터베이스 하나 + env 컬럼 | B. env마다 데이터베이스 | C. env마다 ClickHouse |
|---|---|---|---|
| 구성 | `dba_logs.logs`에 `env` 열 | `dba_logs_prod.logs`, `dba_logs_stg.logs`, `dba_logs_dev.logs` (표 구조는 같음) | 서버(클러스터)를 env마다 |
| (가) 쓰기 격리 | **안 됨.** ClickHouse는 넣는 행의 값을 검사하지 못해 dev 계정이 `env='prod'` 행을 넣을 수 있다 | **됨.** 계정마다 자기 데이터베이스에만 `INSERT` 권한 | 됨 |
| (나) 읽기 격리 | row policy(`env IN (...)`)로. 정책을 빠뜨리면 다 보인다 | 데이터베이스 권한(`GRANT SELECT ON dba_logs_dev.*`)으로. 단순하고 빠뜨리기 어렵다 | 접속 자체를 나눔 |
| env를 넘는 조회 | 그냥 됨 | `merge('^dba_logs_(prod\|stg\|dev)$', 'logs')`나 그것으로 만든 뷰로 됨 | 따로 조회해 합쳐야 함 |
| 보존 | env마다 다르게 두려면 TTL 식이 복잡 | 데이터베이스마다 TTL을 따로 둠 | 따로 |
| 운영 | 표 5개 | 표 15개(같은 스키마 파일을 env 이름만 바꿔 적용) | 서버 3벌 |

- **제안을 A에서 B로 바꾼다.** ClickHouse를 DBA팀이 직접 운영하니 데이터베이스를 셋 두는 부담이 작고, 쓰기 격리(가)를 권한만으로 지킬 수 있다. controller의 화면·요약은 env를 알고 조회하므로 데이터베이스를 고르기만 하면 된다. env를 넘는 조회는 `dba_logs_all`에 `merge` 뷰를 둔다.
- C는 prod 데이터가 물리적으로 따로 있어야 하는 규정이 있을 때만 의미가 있다.
- 스키마를 만든 뒤 바꾸기 어려우므로 L0에서 정한다.

### 14.3 LQ15. OS 로그 범위 (정함: 제안대로, LA20)

AL2023 서버의 OS 로그는 systemd journal에 있다(`/var/log/messages` 없음, 3.1). journal의 모든 줄에는 등급(priority 0 emerg ~ 7 debug)과 보낸 곳(유닛, facility)이 붙어 있어서 골라 읽을 수 있다.

| 무엇 | 예 | DB 운영에 쓸모 | 양 | 제안 |
|---|---|---|---|---|
| 커널 메시지 (`_TRANSPORT=kernel`, 등급 무관) | OOM killer가 mysqld·mongod를 죽임, 디스크 I/O 오류, 파일시스템 읽기 전용 전환, NIC 링크 끊김 | **매우 큼**: DB가 갑자기 죽은 이유가 여기에 있음 | 작음 | 넣음 |
| warning 이상 (priority 0~4, 모든 유닛) | 서비스 시작 실패, 시간 동기화 오류, 디스크 부족 경고 | 큼 | 작음 | 넣음 |
| systemd 유닛 상태 변화 | `mysqld.service: Main process exited, code=killed`, `Started dba-agent`, 재시작 | 큼: 재시작 시각이 로그 시간축에 생김 | 작음 | 넣음(유닛 시작·종료·실패 줄, priority와 상관없이) |
| 인증 (facility auth·authpriv) | sshd 로그인 성공·실패, sudo 실행 | 중간: 누가 언제 서버에 들어왔나(보안·장애 조사) | 중간(봇이 SSH를 두드리면 큼) | 넣음 |
| 그 밖의 info (priority 5~6) | cron 실행, dnf, chronyd 동기화, systemd-logind 세션 | 작음 | 큼 | 넣지 않음 |
| debug (priority 7) | — | 없음 | 매우 큼 | 넣지 않음 |

- 제안: **커널 + warning 이상 + 유닛 상태 변화 + 인증**. 서버 한 대에 하루 수백~수천 줄 정도로 본다(L1 실측으로 확인).
- 바꿀 수 있게 둔다: 정책에 등급(기본 4)과 더 넣을 유닛 목록(예: `crond`를 info까지)을 둔다.
- rsyslog를 설치한 서버는 같은 내용이 `/var/log/messages`에도 있으므로 journal만 읽는다(중복 방지). journal을 끄고 rsyslog만 쓰는 서버가 있으면 그 서버만 `os_messages`로 읽는다.
- Windows 이벤트 로그(L6, 업로드는 L2)도 같은 기준을 쓴다: System·Application의 경고 이상 + Security의 로그온 성공·실패.

### 14.4 L2 전 (CloudWatch·S3)

**LQ19. RDS·Aurora 로그의 S3 경로 규칙** (정함: 없음, LA36) — 사내 파이프라인이 없으므로 S3에서는 RDS 로그를 찾지 않는다. MSSQL audit만 옵션 그룹의 버킷에서 읽는다.

**LQ21. PostgreSQL 로그 머리** (정함, LA29)
- RDS·Aurora PostgreSQL 로그는 한 로그에 error·slow·general·audit이 섞여 있고, `log_line_prefix`에 따라 줄 머리가 다르다.
- 받을 것: 파라미터 그룹의 `log_line_prefix`, `log_min_duration_statement`, `log_statement`, pgaudit 사용 여부. 인스턴스마다 다르면 그 목록.
- 발견 때 파라미터 그룹을 RDS API(`DescribeDBParameters`)로 읽어 자동으로 맞출 수도 있다(담당 agent에 `rds:DescribeDBParameters` 권한 추가).

**LQ22. CloudWatch API 할당량과 그룹 수** (정함, LA30)
- 받을 것: 계정·리전의 `FilterLogEvents` 할당량, 다른 도구(Datadog, SIEM 등)가 같은 API를 쓰는지, RDS·Aurora 인스턴스 수와 켠 로그 종류 수.
- 이 값으로 7.0의 실제 주기가 정해진다. 그룹이 수백 개를 넘으면 할당량 증가 요청이나 구독 필터(LQ10)를 검토한다.

**LQ20. RDS MSSQL의 slow·audit** (정함: error·agent만, LA28)
- RDS MSSQL은 error·agent 로그만 내보낸다. slow는 내보낼 수 없고, audit은 `.sqlaudit` 바이너리 파일로 S3에 간다.
- 제안: 1차는 error·agent만. slow는 DB에 접속해 Query Store를 읽는 별도 기능이라 범위 밖. audit은 `.sqlaudit` 해석기(Go로 직접, 또는 RDS에서 `msdb.dbo.rds_fn_get_audit_file`을 SQL로 호출)를 L2 뒤에 따로 정한다.

**LQ16. 관리 서버의 업로드 중복** (정함, LA26) — dba-agent가 로컬로 읽기 시작한 종류는 원격에서 건너뛴다(`skip_managed`). 업로드 스크립트는 다른 용도가 없으면 끈다.

**LQ18. Windows 이벤트 로그 형식** (정함, LA27) — `.evtx` 그대로면 Linux 담당 agent에 evtx 해석기가 필요하다. `wevtutil qe <채널> /f:xml`이나 `Get-WinEvent | ConvertTo-Json`으로 내보내 올리기를 권한다.

**LQ2. 수집 담당 agent의 위치** (정함, LA21) — controller 서버에 dba-agent를 하나 설치해 맡긴다(처음에는 env마다 전용 EC2였으나 2026-12-23에 바꿈). RDS 발견에 `rds:Describe*`, 읽기에 CloudWatch·S3 읽기 권한이 controller 서버에만 붙는다.

**LQ5. 다른 계정·리전** (정함, LA22) — 1차는 같은 계정. 리전은 규칙에 region을 여러 개 두면 된다. 다른 계정은 assume-role로 더한다.

**LQ10. 밀어 넣기** (정함: 끌어오기만, LA23) — LQ22를 보고, 할당량 안에서 주기가 너무 길어지는 출처만 구독 필터로 받는다.

### 14.5 그 밖

- **LQ12. binlog·oplog** (정함, LA24): 요약만 넣고, binlog 행 수는 Go 라이브러리(`go-mysql-org/go-mysql`, MIT)로 센다. 의존성이 하나 는다. PITR이 꺼진 MongoDB도 oplog 요약을 위해 연결 하나를 쓴다.
- **LQ14. MongoDB audit** (정함, LA25): Community에 없으므로 대상 없음. 인증 성공·실패는 mongod log(`c: ACCESS`)로 본다.
- **LQ7. Slack bot token** (정함, LA37): token은 받았다. vault `slack.bot_token`에 넣는다(`dbactl log secret set slack.bot_token`, 값은 표준 입력으로). bot에 `chat:write` 권한과 알림 채널 초대가 필요하다. 요약도 글자만 쓴다.
- **LQ8. 외부 모델에 prod 원문** (정함, LA38): 마스킹 없이 원문을 보낸다.
- **LQ17. Windows dba-agent**: 그전까지는 업로드로 모은다. 생기면 MSSQL `dba_agent`에 `VIEW SERVER STATE`(XE), `CONTROL SERVER`(audit 파일)가 필요하다.

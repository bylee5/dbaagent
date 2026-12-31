# dba-agent 설계 문서 (M0)

- 상태: 초안 v0.5.100 (2026-12-31)
- 범위: 1차 = AL2023(x86_64) 위 MySQL·MongoDB, 웹 UI(M7), 진단 수집(M8, [diag.md](diag.md)). 2차 = 로그 수집·저장, Windows(MSSQL), PostgreSQL, 메이저 업그레이드 2차(새 서버로 전환, 1차 in-place는 [major-upgrade.md](major-upgrade.md)), 이중화 연동 등(11.2).

### 변경 이력

| 버전 | 변경 |
|---|---|
| v0.5.100 | **AWS CLI와 CloudWatch agent**([package-view.md](package-view.md) 2.3): dba-repo의 `aws-cli2`(aws-cli-v2)를 엔진이 없는 도구로, `cloudwatch-agent1`(amazon-cloudwatch-agent)을 모니터링 agent로 넣었다. CloudWatch 설정은 운영자가 `/etc/cwagent/config.json`에 두고 dba-agent는 처음 한 번 적용만 한다. 설정이 없으면 설치만 하고 켜지 않는다. **메타DB는 MySQL 9.7**(D13, 저장소 `mysql97`). 스키마 마이그레이션과 저장소 시험을 9.7.4에서 통과했다. 로그수집 화면의 여백과 막대 색을 다른 화면과 맞추고, 가이드 그림을 `TestGuideShots`로 다시 찍었다. rpmbuilder 저장소의 이름이 dba-repo로 바뀌었다(이 문서의 rpmbuilder는 같은 저장소) |
| v0.5.99 | **알림 조절**(9.7): controller 알림마다 고정 종류 키(`agent.offline` 등)를 붙이고, env마다 종류별 켜기·끄기, 최소 등급, 반복 묶기(같은 종류·서버는 정한 시간에 한 번, 30분·6시간·1일·1주일 등, 기본 30분)를 메타DB `alert_rule`에 둔다. 걸러진 알림은 보내지 않고 알림 이력에 `muted`·`grouped`로 남고, 묶기가 끝난 뒤 보내는 알림에 그동안 건수를 적는다. prod critical도 끌 수 있다. 웹 관리 › 얼럿설정(`/alerts/rules`), `dbactl alert rule`, `/v1/alerts/rules`. Slack Socket Mode(app-level token `slack.app_token`, 나가는 연결만)를 켜면 메시지마다 "반복 묶기" 목록(30분·6시간·1일·1주일·이 종류 끄기)이 붙어 채널의 누구나 바꾸고, 감사로그 `alert_rule.put`(`via: slack`)에 남는다 |
| v0.5.98 | **Slack 알림 모양**(9.3, 9.6): 메시지를 등급 색 막대(critical 빨강, warning 주황, info 파랑, Alertmanager 해결은 초록) + 제목 `[등급][env] <무슨 일>` + 본문으로 보낸다. 본문의 값(서버 이름, 일시, 버전, 검사 결과, 명령어, 경로, ID)은 칩(Slack 인라인 코드)으로 보인다. 알림마다 짧은 한글 제목을 붙이고(`notify.Event.Title`), 값은 `notify.Sprintf`가 형식 문자열의 자리마다 칩으로 감싼다. 알림 이력과 알림 미리보기는 칩 없는 글을 그대로 쓴다. 명령어가 든 알림 4곳은 명령어 전체를 칩 하나로. 본문도 한글로 바꾸고 줄을 나눴다(첫 줄 한 문장, `항목: 값` 줄, `조치:`). 복제 이상 내용·설정 비교 요약처럼 다른 곳에서 만든 값은 그대로. 이모지·아이콘·이미지는 계속 쓰지 않는다. 케이스별 시험 스크립트 `go run ./test/slack`(`-list`, `-dry`, `-channel <ID>`는 bot token, `-webhook`) |
| v0.5.97 | **로그 그룹 고르기를 검색 목록으로**([log-collection.md](log-collection.md) 9 ②): 출처 양식의 로그 그룹 입력칸을 누르면 수집 agent가 읽은 그룹 목록(1,000개까지)이 펼쳐지고 글자를 넣으면 좁혀지며, 눌러서 여러 개를 고르고 칩으로 보인다(↻ 다시 읽기, 칩마다 스트림 보기). 목록이 끊겼으면 입력한 글자로 CloudWatch 검색(`log_source_browse`의 `pattern` = `logGroupNamePattern`). 리전 기본값 `ap-northeast-2`(웹 새 출처, dbactl add·browse). 추가 버튼은 "출처 추가" 하나, 원격 출처 표에 읽는 주기 칸(0 = 기본값 표시, 기본값은 `api.LogReadInterval` 한 곳) |
| v0.5.96 | **원격 출처 찾아보기**([log-collection.md](log-collection.md) 9 ②): Job `log_source_browse`(`POST /v1/log-sources/browse`, 그 env admin)로 담당 수집 agent가 자기 Role로 CloudWatch 로그 그룹(접두어, 200개까지)과 한 그룹의 최근 스트림, S3 버킷의 접두사 아래 "디렉터리"·객체 이름을 읽어 온다(로그 줄은 읽지 않음, 버킷 목록은 읽지 않음). 웹 양식의 "로그 그룹 찾아보기"(누르면 그룹 목록에 넣고 빼기, 그룹마다 스트림 보기)와 "접두사 찾아보기"(눌러서 들어가기), `dbactl log source browse`. 읽어 보기·찾아보기 Job은 prod인 수집 agent에서 돌므로 보낸 사람은 prod 권한이 없어도 그 결과를 읽는다(`GET /v1/jobs/{id}`). 목록 읽기 거부면 IAM 정책 안내(그룹 목록은 `DescribeLogGroups`) |
| v0.5.95 | **DMS 태스크 로그와 서버 이름 고르기**([log-collection.md](log-collection.md) 3.6, 7.4, 9 ②): 형식 `dms_task`(시각 UTC·`:마이크로초`, 구성요소, 수준 E·W·I·D·T, DMS 오류 번호 → `code`, 소스 위치 → `attrs.at`, `engine` = `dms`). `cloudwatch` 출처의 `host_by: group`은 `host_from`을 로그 그룹 이름에 적용해 그룹 하나를 서버 하나로 보고(DMS 복제 인스턴스), 스트림 이름(태스크 ID)을 `attrs.log_stream`에 남긴다(`dbactl log source --host-by group`). 웹 양식의 서버 이름은 정규식 대신 "로그 그룹 이름 그대로"·"스트림 이름에서 접두어를 뺀 나머지"·"객체 키의 n번째 경로"·"정규식 직접 입력"에서 고른다. CloudWatch Role 정책의 대상 그룹은 기본 둘에 따로 등록한 그룹을 하나씩 더한다(LQ25 고침) |
| v0.5.94 | **웹에서 S3·CloudWatch 로그 출처 등록**([log-collection.md](log-collection.md) 9 ②): 로그수집 › 수집 정책에 "CloudWatch 출처 추가"·"S3 출처 추가"와 출처 양식(`/logs/sources/new`, `/logs/sources/{name}`). 저장 전 "읽어 보기"(`log_source_check`) 결과에 스트림마다 처음 5줄(시각·서버·수준·내용·attrs, `LogSourceCheckStream.sample`)을 보이고, 켬으로 저장할 때는 읽어 보기가 통과해야 확인 창이 뜬다. 위치로 수집 agent Role의 읽기 정책 JSON을 만들어 보이며 AWS 거부면 저절로 보인다. 목록에서 켜기(읽어 보기 뒤)·끄기·삭제. 웹 API 허용 목록에 `GET·PUT·DELETE /v1/log-sources/{name}`, `POST /v1/log-sources/{name}/check`(역할은 API가 판단: S3·CloudWatch는 그 env admin). RDS·EC2·업로드 출처는 dbactl 그대로 |
| v0.5.93 | **실습 ClickHouse를 ClickStack(HyperDX)으로 보기**(`lab.sh clickstack up|down`, `test/linux/clickstack/`): ClickStack local 이미지(`clickhouse/clickstack-local`)를 실습 네트워크에 띄우되, 진입 스크립트를 바꿔 이미지 안의 ClickHouse·OTel 수집기는 띄우지 않고 HyperDX와 설정용 MongoDB만 띄운다(메모리 상한 1500m, 화면 `127.0.0.1:18080`, 로그인 없음). 실습 ClickHouse는 ctl의 실습 네트워크 주소에서도 받고(`config.d/lab-listen.xml`, 이곳의 `listen_host`는 기본 목록을 대신하므로 루프백 주소도 다시 적음), 실습 전용 읽기 계정 `clickstack`(readonly=2, `dba_logs_*`·`system` SELECT, 실습 대역만)으로 읽는다. 질의는 HyperDX 서버가 대신 보내므로 ClickHouse 포트를 PC에 열지 않는다. 기본 소스는 DB 로그·슬로우 쿼리·감사 쿼리·변경 요약·controller 이벤트(`sources.json`, `dba_logs_all` 뷰) |
| v0.5.92 | **MySQL 수동 승격 뒤 정리**([ha.md](ha.md) 7.8): `dbactl replica backfill --old --new [--execute]`(`POST /v1/failover-backfills`, Job `failover_backfill`). 새 원본이 과거 원본(`super_read_only=ON`)에 복제 계정으로 접속해 과거 원본에만 있는 GTID를 찾고, 그 binlog를 GTID dump로 받아 pt-binlog-backfill `conflicts`로 비교한다. `--execute`이고 충돌이 없을 때만 `to-sql`·`apply`·`verify`로 새 GTID로 적용한다. 실행이력 패널에 테이블 시점 DB복구 결과를 보이고, 서버 목록 패키지 탭의 exporter 열 묶음이 둘로 갈라지던 것을 고쳤다. 화면·문서의 "옛"을 "과거"로 바꿨다 |
| v0.5.91 | **MySQL 테이블 시점 DB복구**(partial + until, [mysql-ops.md](mysql-ops.md) 4): 논리 DB백업에서 `--include` 테이블만 DB백업 시점으로 불러온 뒤, S3의 binlog에서 그 테이블 행 변경만 DB백업 위치부터 until 직전까지 pt-binlog-backfill(rpmbuilder `pt-binlog-backfill0`, catalog 도구 `TablePITR`)로 다시 적용하고 `verify`로 확인한다. `to-sql`(평범한 INSERT·UPDATE·DELETE)을 쓰므로 binlog를 쓴 서버와 같은 서버에도 적용된다(apply의 server_id 검사는 binlog 이벤트가 있을 때만). controller 확인은 도구가 없으면 거절하고, MongoDB·PostgreSQL의 partial + until도 확인 단계에서 거절한다 |
| v0.5.90 | **실습 환경을 컨테이너 3개로**(`test/linux/lab.sh`): ctl 한 컨테이너에 controller·yum 저장소·메타DB(MySQL 공식 tarball)·S3(SeaweedFS)·ClickHouse(rpmbuilder clickhouse268, controller가 relay), db-prod-01(MySQL·MongoDB), db-stg-01(MySQL·PostgreSQL 19). 복제·replica set 실습은 `lab.sh extra up`으로 prod 서버 2대를 필요할 때만 더한다. 엔진은 작은 메모리 값(MySQL `innodb_dedicated_server=OFF`·버퍼 풀·redo 256M, MongoDB 캐시 0.25GB, PostgreSQL `shared_buffers` 128MB)으로 설치하고, 컨테이너에 메모리 상한(ctl 3g, DB 2g). 전에는 9개였고 MySQL마다 Docker VM 전체를 기준으로 버퍼 풀 7GB·redo 8GB를 잡았다 |
| v0.5.89 | **웹UI UX 개편**([webui.md](webui.md) v0.4, 6장 머리말). A: 상단 메뉴를 할 일 묶음 5개(서버·변경·백업·모니터링·관리)와 하위 메뉴 줄로 바꿈(`webMenu`). 주소는 그대로. C: 첫 화면 **확인할 것**(`/`, 6.16): 시스템 이상, 서버 문제 종류별 카드, 최근 24시간 critical·warning 얼럿. B: **서버 허브**(6.8.1): 서버 상세·수정과 서버 한 대로 거른 목록(DB백업·파일백업·실행이력·로그·진단·얼럿·감사)에 같은 탭 막대. D: DB백업·얼럿로그·감사로그에 **오른쪽 상세 패널**(`?sel=`, 실행이력과 같은 틀), 위험 작업 확인을 **확인 창 하나**(`confirmBox`)로 모으고 브라우저 기본 `confirm()`·`prompt()`를 없앰. E: 화면 낱말 표(6.0.1: 배포·롤아웃·실행·예약·얼럿로그·알림), 실행이력의 `schedule` 글자를 `예약`으로, `static/app.js`를 화면 묶음별 7개 파일로 나눔(순서는 `web.Scripts`) |
| v0.5.88 | **XtraBackup을 rpmbuilder 패키지에 맞춤**(D15, 6.4): 패키지 `percona-xtrabackup`(메이저마다 같은 이름), 저장소는 서버 MySQL 메이저로 고른다(8.4 → `xtrabackup84`, 9.7 → `xtrabackup97`, `catalog.Tool.RepoFor`). 화면 이름은 저장소 이름(`xtrabackup84`), URL·API·dbactl은 rpm 이름. 실행 파일은 `/usr/local/bin/xtrabackup`, `/usr/local/bin/xbstream`(rpm이 `/opt/percona-xtrabackup/bin`에서 링크). 도구 자체의 메이저 업그레이드는 없고 MySQL 메이저 업그레이드가 같이 옮긴다(실패하면 mysqld는 새 메이저로 돌고 Job은 실패로 남는다). 이전 이름 `percona-xtrabackup-84`·`pxb84`는 Percona 공식 rpm이라 사내 저장소에 없었다 |
| v0.5.87 | **수동 패키지 변경 알림**(9.6): controller가 인벤토리(5분마다)의 추적 패키지를 앞 보고와 비교해, 패키지 Job 없이 바뀐 것을 Slack(prod warning, 그 밖 info)으로 알리고 모든 변경을 감사 로그 `package.changed`에 남긴다. agent 칸은 설치된 rpm 버전과 `실행 …` 칩(v1.4.1). 내부 CA 교체를 추후 작업으로 기록(11.3) |
| v0.5.86 | **SQL Server 실제 설치(I5)**([mssql-install.md](mssql-install.md) v0.3, 8장): 개발 PC의 SQLEXPRESS를 지우고 `mssql_install` 전체를 실제로 실행(`TestRealInstall`), 2019 Developer + KB5136060 → 15.0.4520.7, 19분, `dba_agent`·sa 꺼짐까지 통과. 패키지 화면 엔진 페이지에 **DB백업 도구 호환표**(보기만, D15·6.3, [webui.md](webui.md) 6.9). controller 클러스터를 추후 작업으로 기록(11.3) |
| v0.5.85 | **SQL Server 설치**([mssql-install.md](mssql-install.md) v0.2, [windows-mssql.md](windows-mssql.md) WQ1을 바꿈).<br>- rpmbuilder 설치 미디어 저장소 `windows/mssql2019/`·`mssql2022/`(ISO, `SHA256SUMS`, `LATEST`)와 `install-mssql.ps1`의 사내 표준을 agent Job `mssql_install`(Go)로: ISO SHA256 → 마운트한 `setup.exe` 서명·빌드 → 구성 파일(데이터 `D:\MSSQL`, 혼합 인증, 고정 포트, tempdb·메모리, 패치 함께 적용) → setup(0·3010) → TCP 포트·재시작 → `sp_configure` → `dba_agent`(adopt와 같은 escrow 순서) → sa 끔 → 확인(에디션·빌드·혼합 인증·sa 꺼짐).<br>- `POST /v1/mssql/installs`(점검), 권한 dev·stg operator, prod admin + 확인, 에디션은 env 제한 없음(Developer 경고), 감사 `mssql.install`, 끝 알림.<br>- dbactl `mssql install`, 웹 서버 상세 "SQL Server 설치" 카드, 운영자 매뉴얼 11.5(실패 시 정리).<br>- 시험: 가짜 setup·마운트로 모든 결과 경로, 이 PC에서 실제 ISO 마운트·서명, 실습 컨테이너에서 설치 뒤 SQL 설정. 실제 설치(I5)는 아직 |
| v0.5.84 | **SQL Server 패치(CU·GDR) 적용**([mssql-patch.md](mssql-patch.md) v0.3, [windows-mssql.md](windows-mssql.md) WQ1을 바꿈).<br>- 인벤토리: MSSQL 빌드·경로(GDR·CU)·수준·KB, 저장소 `windows/mssql20xx-patch/PATCHES.tsv`에서 맞는 패치, Windows 재부팅 대기(레지스트리 세 곳).<br>- 받기: SHA256SUMS + Authenticode(Microsoft) 확인.<br>- Job `mssql_patch`: 적용 범위·경로 변경·재부팅 대기·다른 설치 프로그램·디스크 점검 → 설치 프로그램(`/Action=Patch`, 0·3010 성공, Summary.txt) → 서비스·접속(18401 재시도)·빌드·DB 상태 확인 → 재부팅 알림 또는 자동 재부팅 후 이어서 확인. 실패는 자동으로 되돌리지 않음.<br>- `POST /v1/mssql/patches`(점검·`backup` → `mssql_patch` 체인·유지관리 시간), 권한(prod admin + 확인, 자동 재부팅·경로 변경 admin), 감사 `mssql.patch`, 재부팅 필요 알림, 연락 없는 패치 감시(30분, Critical).<br>- dbactl `mssql patches`·`mssql patch`(여러 대는 차례로, 실패하면 멈춤), 웹 서버 상세 "SQL Server 패치" 카드와 적용 폼, 패키지 화면의 SQL Server 표, 운영자 매뉴얼 11.4(되돌리기 절차).<br>- 시험: 가짜 설치 프로그램으로 모든 결과 경로, 이 PC에서 인벤토리·Authenticode. 실제 적용(P5)은 아직 |
| v0.5.83 | **PostgreSQL standby 만들기·전환**([ha.md](ha.md) v1.5, 6.4·7.7, [postgresql.md](postgresql.md) 14.1, 2차 로드맵 7번의 남은 것).<br>- `POST /v1/replicas`에 `engine: postgresql`(`restart`), dbactl `replica setup --engine postgresql [--restart]`: `repl_account`(원본: role `dba_repl`, `pg_hba.conf` 표시 줄 사이에 replica IP, 물리 slot `dba_<replica>`, `max_slot_wal_keep_size` 20GB, `listen_addresses`가 localhost뿐이면 `--restart`일 때만 바꾸고 재시작) → `replica_start`(replica: 데이터 디렉터리를 옆으로, `pg_basebackup -X stream -S`, `primary_conninfo`(passfile)·`standby.signal`, streaming까지 기다림, 원본의 `dba_agent`·`dba_exporter` 비밀번호를 받아 escrow·exporter 접속 정보). 실패하면 과거 데이터 디렉터리로 되돌림.<br>- `POST /v1/switchovers`에 `engine: postgresql`, dbactl `replica switchover --engine postgresql`: `switchover_demote`(지연 16MB 미만 → CHECKPOINT → 멈춤 → standby가 shutdown checkpoint를 받았는지 `IDENTIFY_SYSTEM`으로 확인, 못 받으면 다시 시작) → `switchover_promote`(`pg_promote`, 과거 원본용 pg_hba·slot) → `replica_start` rejoin(과거 원본: 복사 없이 standby 설정만, `pg_rewind` 불필요, 실패하면 멈춘 채로 둠). 승격 전 실패면 `switchover_revert`(engine postgresql, `standby.signal`이 없을 때만 시작).<br>- 복제 Job 종류(`repl_account`, `replica_start`, `switchover_*`)를 params의 `engine`으로 엔진별 처리기에 나눔(`agent/enginemux.go`, 없으면 mysql). vault 이름은 `api.ReplSecretFor(engine)`.<br>- **standby의 비밀번호**([credential-rotate.md](credential-rotate.md) 4.4.1): standby는 원본과 같은 role이라 `credential_rotate`·`credential_reset`은 원본에서만(standby 요청은 거절, 주기 교체도 건너뜀). 원본에서 끝나면 컨트롤 서버가 바뀐 escrow 값을 standby vault에 넣고 `secret_restore`를 만든다.<br>- 실습 db-dev-01 → db-dev-02(PostgreSQL 19.0) standby, 양방향 전환(약 10초) 통과 |
| v0.5.82 | **MongoDB replica set 순차 메이저 업그레이드**([ha.md](ha.md) v1.4, 7.6, 2차 로드맵 4·5번의 남은 것): `POST /v1/rolling-upgrades`에 `engine: mongodb`, dbactl `replica upgrade --engine mongodb`. `--replica` → 다른 SECONDARY → `rs_stepdown`(PRIMARY를 `--replica`로) → 과거 PRIMARY 순서의 `major_upgrade`. 모든 멤버가 agent 관리여야 함. agent의 MongoDB `major_upgrade`·`update`가 SECONDARY에서도 돌고(멈추기 전 역할로 다시 기다림), `update` postcheck가 자기 역할을 봄. 실습 db-stg-02·db-stg-03 8.3.17 → 9.0.8 통과(4분).<br>- **MSSQL 재시작 옵션**([config-apply.md](config-apply.md) v1.3, 9.1, 2차 로드맵 3번의 남은 것): `config_apply` engine `mssql`에 `restart`. 재시작이 필요한 `sp_configure` 옵션은 값을 쓴 뒤 SQL Server Agent(돌고 있었으면)를 멈추고 SQL Server 서비스를 재시작, Agent를 다시 시작, 연결을 최대 3분 기다린 뒤 `value_in_use`를 확인. Windows 서비스가 없는 서버(agent.yaml `mssql.server`)는 거부. 웹 설정 적용 화면에서 MSSQL에도 재시작 허락을 보임. 단위 시험과 개발 PC SQL Server Express의 실제 재시작 시험(`TestWinConfigRestart`) 통과 |
| v0.5.81 | **MongoDB 전환·멤버 제거, MySQL replica에서 DB백업, MySQL 순차 메이저 업그레이드**([ha.md](ha.md) v1.3, 7.2~7.5, 2차 로드맵 4·5번).<br>- `POST /v1/switchovers`에 `engine: mongodb`, dbactl `replica switchover --engine mongodb`: PRIMARY에서 Job `rs_stepdown` 하나(대상 SECONDARY의 priority를 가장 높게 올리고 `replSetStepDown`, 2분 안에 PRIMARY가 되는지 확인). 투표권 없는 멤버는 거절.<br>- `POST /v1/replicas/remove`, dbactl `replica remove --primary --member`: PRIMARY에서 Job `rs_member_remove`(PRIMARY 자신·과반을 잃는 제거 거절, 투표 수가 짝수가 되면 동기화를 마친 joining 멤버에 투표권).<br>- `rs_join`이 같은 복제 세트에서 빠진(REMOVED) 서버를 다시 받아들임.<br>- **replica에서 DB백업**(7.4 4번 구현): 복제가 도는 replica의 논리 DB백업은 SQL 스레드를 멈추고 잠금 없이 덤프한 뒤 다시 켠다. manifest `replica_of`, 위치는 replica 자신의 것. inventory `paused`로 그동안 복제 멈춤·지연 알림을 하지 않음.<br>- **순차 메이저 업그레이드** `POST /v1/rolling-upgrades`, dbactl `replica upgrade --primary --replica --repo`: `major_upgrade`(replica) → 전환(demote·promote) → `major_upgrade`(과거 원본) → `replica_start`(과거 원본). 과거 원본은 새 메이저가 된 뒤에 복제를 시작. MySQL 한 쌍만.<br>- 고침: 업그레이드 검사 `plugin`(my.cnf가 읽는 플러그인 라이브러리가 새 빌드에 없으면 BLOCK), my.cnf의 여러 `[mysqld]` 섹션 편집(9.7 패키지 새 설치 실패), 엔진 `service start`가 접속될 때까지 기다림.<br>- **웹에서 설정 롤아웃**([config-apply.md](config-apply.md) 10.1): 설정 적용 화면에서 같은 엔진 서버를 여럿 고르면 패키지 롤아웃 확인 화면으로(동작 `config`).<br>- 시험 고침: `TestServerChangeWeb`이 토요일 02:00~04:30 KST에 돌면 유지관리 시간 안이라 실패하던 것(이틀 뒤 요일로).<br>- 실습 db-dev-01 ↔ db-dev-02 양방향 전환, 제거, 다시 넣기, db-stg-02(replica) DB백업, db-stg-02·db-stg-03(새 컨테이너 db6) 9.7 → 26.10 순차 업그레이드(전환 동안 쓰기 멈춤 9초) 통과 |
| v0.5.80 | **MySQL replica 만들기·MongoDB 멤버 추가·MySQL 전환**([ha.md](ha.md) v1.2, 6·7장, 2차 로드맵 5번 2·3단계).<br>- `POST /v1/replicas`(`dry_run`), dbactl `replica setup --source --replica [--backup] [--confirm] [--plan] [--wait]`. 점검: 같은 env·같은 메이저, 원본 binlog, replica standalone, job key, DB백업(물리 또는 일관성 있는 덤프), DB복구 계획 그대로, 권한은 세 Job 중 가장 높은 것.<br>- Job 3개를 순서대로: `repl_account`(원본, `dba_repl@'%'` REQUIRE SSL) → `restore` new-host(replica) → `replica_start`(replica: `server_id`·`read_only`·`super_read_only`·`report_host`, 물리 복구면 새 `server_uuid`, GTID 자동 위치·SSL, IO·SQL Yes까지 기다림).<br>- **서버 사이 비밀 전달**: 복제 계정 비밀번호는 vault에 원본의 `mysql.dba_repl`, 각 Job에는 그 agent의 job key로 암호화해 넣는다.<br>- MongoDB(`--engine mongodb`): `rs_join`(새 멤버: 원본의 keyFile·agent 비밀번호를 봉인해 받아 escrow, 데이터 디렉터리를 옆으로, 빈 mongod) → `rs_member_add`(PRIMARY: priority 0·votes 0으로 더하고 initial sync를 기다린 뒤 투표 멤버가 홀수로 남는 만큼 투표권).<br>- **MySQL 전환** `POST /v1/switchovers`, dbactl `replica switchover`: `switchover_demote`(원본 super_read_only, replica가 GTID를 따라잡을 때까지, 못 하면 스스로 쓰기 다시 엶) → `switchover_promote`(replica: GTID 적용, 복제에서 빠지고 쓰기 받음) → `replica_start`(과거 원본). 승격 전 실패면 컨트롤 서버가 `switchover_revert`(replica가 읽기 전용일 때만 과거 원본 쓰기 엶)를 만든다. 실습에서 양방향 전환과 따라잡기 실패 되돌림 통과.<br>- 웹 허용 목록에 `/v1/mask-sets` 읽기·쓰기를 더함(v0.5.79 규칙 묶음 화면이 저장하지 못하던 문제).<br>- **MSSQL 고침**([windows-mssql.md](windows-mssql.md) 15.2): 전체 DB백업 중에 받은 로그 백업이 사슬에서 빠지던 것(PITR 범위·DB복구), DB복구 postcheck가 다른 DB의 RESTORING을 보던 것, 설정 가상 파일 기록이 거절되던 것.<br>- **Job 순서** `Job.after`(migration 0032): 앞 Job이 끝나야 가져가고, 실패하면 취소.<br>- 실습: 컨테이너 db4(db-stg-02)를 더해 db-stg-01의 replica로 만듦(복제 Yes, 지연 0, 쓰기 거절) |
| v0.5.79 | **설정 적용 PostgreSQL·MongoDB·MSSQL**([config-apply.md](config-apply.md) v1.1, 7·8·9장). 2차 로드맵 3번의 남은 것.<br>- `config_apply` engine `mssql`: `sp_configure` + `RECONFIGURE`, 바로 반영되는 옵션만(재시작 필요는 거부), 고급 옵션은 `show advanced options`를 잠깐 켬, 외부 코드를 여는 옵션은 막음. SQL Server 2022 시험 컨테이너에서 통과.<br>- 웹 화면 `/config/apply`(10장): 서버·프리셋·`이름=값`·재시작 허락, 확인 창, 서버 상세에서 링크.<br>- 여러 서버(11장): change 동작 `config`(`ChangeItem.settings`·`restart`) → 롤아웃 그대로(동시 대수, env 순서, 실패 시 취소). dbactl `rollout plan|apply --action config --set … [--restart]`. 실습 db-stg-01 롤아웃 통과.<br>- `config_apply` engine `mongodb`: `mongod.conf` 점 표기 키를 주석을 지키며 쓰고, `setParameter.*`·`systemLog.verbosity`·`operationProfiling.slowOpThresholdMs`는 명령으로 바로, 나머지는 `restart`로. 경로·포트·복제·보안·로그 키는 막음. 실습 db-dev-01 시험 통과.<br>- `config_apply` engine `postgresql`: `conf.d/zz-config-apply.conf`에 쓰고 reload 전에 `pg_file_settings`로 오류·재시작 필요·ALTER SYSTEM에 가려짐을 확인, `pg_reload_conf()` 또는 `restart`로 재시작. 경로·WAL 보관·복구·로그 형식 설정은 막음. agent는 엔진별로 처리기를 고름.<br>- 실습 db-dev-01 시험 통과(live, 재시작 거부·허락, 잘못된 값).<br>- **MSSQL 마스킹**([masking.md](masking.md) v1.1, 8장, 2차 로드맵 6번의 남은 것): 규칙 묶음 엔진 mssql(`schema.table`, 기본 dbo), `HASHBYTES`·`REPLICATE` 방언, 복구 뒤 컬럼마다 UPDATE.<br>- 규칙 묶음 화면 `/masks`: 목록·편집기(`db.table.column=방법[:값]` 줄), prod admin만 저장·지우기.<br>- 로드맵 표 1번을 실제 상태로 고침(C1~C3·L6 구현됨) |
| v0.5.78 | **PostgreSQL 나머지**([postgresql.md](postgresql.md) v1.1). 2차 로드맵 7번.<br>- 서버진단(13장): 트리거 source `pg_stat`(`active`·`lock_waits`·`idle_in_xact`·`longest_xact`·누적 `xact_commit`·`deadlocks` 등), `replica_lag`. 수집 파일 `pgstat`(1초, `diag_status`), `pg-activity`·`pg-lock-waits`(1초, `diag_sessions` kind `pg_activity`·`pg_lock_wait`), `pg-settings`·`pg-stat-database`·`pg-replication`(시작·끝). agent는 `psql` 한 번에 쿼리 하나. 정책 기본은 꺼짐.<br>- 복제 상태(14장): 인벤토리 `replication`에 standby(`replica`)·primary·standalone, 재생 멈춤, 지연. 알림은 MySQL과 같음([ha.md](ha.md) v1.1).<br>- 메이저 업그레이드(15장): `major_upgrade` engine `postgresql`, 같은 서버에서 `pg_upgrade --link`. 새 메이저 rpm을 풀어(설치 않고) initdb·pg_upgrade 실행 → 패키지 교체 → 데이터 디렉터리 교체. 링크 뒤 실패는 `pg_control.old`로 과거 클러스터를 되살림, 새 서버가 뜨지 않으면 DB복구 필요. 변경 전 DB백업이 없으면 계획 block. 실제 pg_upgrade 16→17 lab 시험(되돌림 포함) 통과. rpmbuilder 다음 메이저가 없어 실습은 못 함.<br>- **지표 장기 보관**([metrics-longterm.md](metrics-longterm.md) v1.0, 2차 로드맵 9번): Thanos sidecar 방식(Mimir 아님), 모니터링 서버 한 대에 sidecar·store·query·compact, 클라우드마다 버킷(S3 인스턴스 역할, OSS RAM 사용자). 보존 원본 90일·5분 1년·1시간 3년, Prometheus 로컬 15일. Grafana 데이터소스 uid는 그대로 두고 주소만 Query로. 설정·단위 파일·알림 4개(`deploy/monitoring/thanos/`, promtool 시험). 실습 S3에서 실제 Thanos(v0.37.2) 구동 시험: 업로드·S3 실패 뒤 재시도·store 조회·compactor·알림·Grafana 데이터소스 통과(다운샘플링·보존 삭제는 시간이 필요해 못 함). rpmbuilder `thanos0` 패키지는 아직 없음.<br>- `prometheus.yml`에 job `postgres`(postgres_exporter)와 `scrape_config_files` 추가, `DBAExporterDown`에 postgres·windows·mssql 추가, `dba-fleet` CPU 패널 `$__rate_interval` |
| v0.5.77 | **다른 환경 DB복구 마스킹**([masking.md](masking.md) v1.0). 2차 로드맵 6번.<br>- 규칙 묶음(mask set, 메타DB `mask_sets`, 마이그레이션 0031): 엔진별 `db.table.column` + 방법 `hash`·`email`·`keep_last4`·`fixed`·`null`. 만들기·바꾸기는 prod admin. `dbactl mask`.<br>- prod DB백업을 stg·dev 서버로 복구할 때 `mask_set` 또는 `no_mask`가 필수(계획 점검 `mask`). 컨트롤 서버가 규칙을 Job params `mask`에 복사.<br>- agent는 복구 뒤 같은 Job에서 마스킹(MySQL·PostgreSQL `UPDATE`, MongoDB `updateMany`·bulk write). 소금은 Job마다 임의. 복구되지 않은 표는 건너뛰고, 규칙이 맞지 않으면 Job 실패("NOT fully masked").<br>- 복구 화면에 묶음 선택. MSSQL은 아직 없음 |
| v0.5.76 | **이중화 연동 1단계: 복제 상태 보기·알림**([ha.md](ha.md) v1.0). 2차 로드맵 5번의 첫 단계.<br>- 인벤토리 `instances[].replication`: MySQL(`SHOW REPLICA STATUS`·`SHOW REPLICAS`·read_only), MongoDB(`replSetGetStatus`)의 역할·source·IO/SQL·지연·멤버.<br>- 컨트롤 서버가 인벤토리를 받을 때 직전 값과 비교해 복제 멈춤·멤버 이상·지연 300초 이상과 그 복구를 알림.<br>- 서버 목록 칩·문제 필터 `복제 이상`, 서버 상세 `복제` 카드.<br>- 자동 failover는 하지 않음. replica 만들기·멤버 추가(2단계), 계획된 전환·순차 업그레이드(3단계)는 설계만 |
| v0.5.75 | **메이저 업그레이드 2차**([major-upgrade.md](major-upgrade.md) 11장). 2차 로드맵 4번.<br>- 변경 전 수동 DB백업: `db_backup`을 켜면 엔진 업데이트·메이저 단계 앞에 그 엔진의 수동 `backup` 단계(백업 정책의 방식·저장 위치, 메모 `<변경 ID>: 변경 전 DB백업`). 실패하면 뒤 단계 취소. 엔진 단계가 없으면 막음.<br>- dba-agent 메이저 교체: `--item dba-agent:major@dba-agent2` → `agent_update`에 `repo`. 저장소를 바꾸고 dnf, 새 agent가 이어받아 원래 저장소 정리. 실패하면 원래 저장소로. `repo`가 든 `agent_update` 직접 생성은 400.<br>- 새 서버 전환·복제 순차 업그레이드는 기능으로 만들지 않고 이중화 연동(5번)과 절차로 넘김 |
| v0.5.74 | **설정 적용 `config_apply` 구현**([config-apply.md](config-apply.md) v1.0). 2차 로드맵 3번(첫 판은 MySQL).<br>- `my.cnf` `[mysqld]` 옵션을 쓰고(`loose-` 형태 유지) `SET GLOBAL`로 반영. 읽기 전용 변수는 `restart`가 있을 때만 재시작, 없으면 파일까지 원래대로. 재시작 실패 시 원래 파일로 다시 띄움. 끝에 실행 중인 값을 확인.<br>- PITR·경로 관련 옵션은 막음. `SET PERSIST`는 쓰지 않음. 파일 변경은 Hold로 Job에 붙음.<br>- `dbactl conf apply`(프리셋 `mysql-audit`·`mysql-audit-off`). 권한 operator, prod admin+`confirm`, `restart`는 `confirm` |
| v0.5.73 | **비밀 복원·비밀번호 재설정·vault 봉인 구현**([credential-reset.md](credential-reset.md) v1.0). 2차 로드맵 2번 끝.<br>- Job `secret_restore`(`dbactl secret restore`): escrow 최신 값으로 로컬 비밀 파일을 다시 쓴다. DB는 안 바꿈, escrow 값으로 접속돼야 함. agent 자신의 파일은 없으면 새로 만들고, 설치 안 된 exporter·파일 없는 계정은 건너뜀. operator, prod는 admin과 `confirm`.<br>- Job `credential_reset`(`dbactl credential reset`): escrow를 믿을 수 없을 때 지금 비밀번호 없이 새 값으로. escrow 먼저 → MySQL은 임시 유닛의 `mysqld --skip-grant-tables --skip-networking`, MongoDB는 standalone `mongod`(127.0.0.1, 임시 포트, 인증 없음), PostgreSQL은 peer 인증으로(재시작 없음) → 서버 유닛 다시 시작 → 로컬 파일. MSSQL은 거부(runbook). 모든 env의 admin과 `confirm`.<br>- vault `sealed` 모드(`dbactl vault status|seal|unseal`, `seal --disable`): master key를 passphrase로 암호화한 `master.key.sealed`로만 둔다. 봉인 상태로 뜬 controller는 vault가 필요한 요청을 503으로 거부. 봉인 모드에서 `rekey` 거부, `vault export`는 메모리의 키를 넣는다 |
| v0.5.72 | **PostgreSQL 구현**([postgresql.md](postgresql.md) v1.0).<br>- 설치(`conf.d/dba-agent.conf`, 계정 `dba_agent`·`dba_exporter`, 비밀번호는 Go가 만든 SCRAM-SHA-256 verifier로만 서버에 감), 같은 메이저 안 업데이트, postgres_exporter·postgresqltop.<br>- DB백업: physical(`pg_basebackup` tar를 zstd로 바로 S3에, 자동 DB백업 기본)과 logical(`pg_dumpall -g` + DB마다 `pg_dump -F c`). WAL은 `archive_command`로 로컬에 모으고 agent가 30초마다 `postgresql/wal/<system_id>/`로 올림.<br>- DB복구: physical new-host·in-place(시점 지정은 WAL 재생, 항상 새 timeline), logical new-host·in-place·partial(DB 단위, 기존 DB는 `_before_restore_` 이름으로 남김). 같은 메이저만.<br>- 비밀번호 교체 엔진 추가, 로컬 로그 소스 `postgresql`(날짜별 새 파일을 따라감, slow·로그인 실패 분류).<br>- controller: PITR 막대·보존(WAL)·정책(physical 기본, 증분 없음)·DB복구 계획 검사, 패키지 목록(`postgresql19`·`postgres-exporter0`·`postgresqltop0`). 예외: 역할 만들기와 physical 복구 뒤 비밀번호 다시 넣기는 peer 인증(`runuser -u postgres`)으로 한다(3.5.1) |
| v0.5.71 | **비밀번호 교체 구현**([credential-rotate.md](credential-rotate.md) v1.0).<br>- Job `credential_rotate`: escrow → DB → 로컬 파일 → exporter 재시작 → 확인. 실패하면 이전 값으로 되돌리고 새 버전으로 다시 escrow해서, 끝나면 escrow 최신 버전이 항상 DB 값과 같다. 체크포인트로 agent가 죽어도 이어간다.<br>- 엔진: MySQL(`RETAIN CURRENT PASSWORD`, `sql_log_bin=0`), MongoDB(`updateUser`), MSSQL(`ALTER LOGIN`). 권한 operator, prod는 admin과 `confirm`.<br>- 주기 교체: controller 설정 `credential.rotate_days`(기본 0 = 끔). 오래된 엔진에 다음 유지관리 시간으로 Job을 만든다(만든 사람 `scheduler`).<br>- `GET /v1/credentials`, `dbactl credential status|rotate`, 웹 서버 화면 "DB 계정" 카드 |
| v0.5.70 | **Windows·MSSQL 구현**([windows-mssql.md](windows-mssql.md) v1.1, 15장).<br>- Windows dba-agent: 서비스·경로·ACL, `install-dba-agent.ps1`, `dist.sh`의 `windows/dba-agent1/` zip, `agent_update`(exe 바꿔치기와 되돌리기).<br>- MSSQL: `mssql_adopt`, 네이티브 DB백업(전체·5분 로그·수동), 로그 사슬 검사, DB복구(new-host·in-place·rename·시점), restore_test, 과거 DB 정리, `dba_exporter` 로그인과 sql_exporter 설정.<br>- WindowsProvider(6.2): windows_exporter·sql_exporter·mssqltop, `LATEST`(버전만)·`SHA256SUMS`.<br>- 로그 수집 L6: ERRORLOG·SQLAGENT.OUT(UTF-16LE), XE `dba_agent_slow`, audit(있을 때만), 이벤트 로그.<br>- 웹: 엔진 `mssql`의 네이티브 DB백업, rename 복구, DB별 PITR 막대, 파일백업 가상 파일 `mssql-config.txt`. API `PITRInfo.databases`.<br>- 알림 `DBAMSSQLServiceDown`·`DBAWindowsDiskUsageHigh`·`DBAMSSQLLogChainBroken`, `DBAPITRLagHigh`에 mssql 문구. Grafana `dba-fleet`에 Windows 행 |
| v0.5.69 | **C1~C3(로그수집)과 D6(서버진단) 구현**([log-collection.md](log-collection.md) 14장, [diag.md](diag.md) 14장).<br>- C1: 모든 로그 표에 원문·`fingerprint`·`digest`·`norm_ver`(`deploy/clickhouse/0002_normalize.sql`, `schema_version` 2). **digest는 MD5(fingerprint)의 16진 32자 전부, `String`**(Percona Toolkit 3.7 `make_checksum`의 실제 값. v0.5.68의 "마지막 64비트·UInt64"를 고침). 과거 xxhash 값은 `fp_xxhash` 열에 남고 다시 계산하지 않는다. 조회 기간 최대 7일, prod viewer에게 prod의 fingerprint·원문을 가림.<br>- C2: 웹 '로그수집' 4탭(수집 현황·수집 정책·로그 조회·저장소), API `GET /v1/logs/volume`·`/v1/logs/storage`, 조회의 `digest`·`q`·`before`. reader 계정에 `system.tables`·`system.parts` 읽기.<br>- C3: 로그인 실패 급증 알림·알림 요약 기본 꺼짐, dbactl의 집계 옵션 지움.<br>- D6: 진단 수집을 ClickHouse 다섯 표에 저장(`0003_diag.sql`, `schema_version` 3, relay 계정 `INSERT`·`ALTER DELETE`), 메타DB 마이그레이션 `0030_diag_clickhouse.sql`이 `diag_blobs`·`diag_captures`를 지움. 정책 `keep_days` 기본 30일, `diag.max_total_gib` 기본 100. ClickHouse가 없으면 받기 410. 보기 API·요약·그래프·mutex·lsof 요약 지움, 상세 화면은 파일·검색 탭만 |
| v0.5.68 | **서버진단도 수집 관점으로**([diag.md](diag.md) v2.0, [log-collection.md](log-collection.md) v2.1).<br>- 트리거·수집·정책·안전장치는 dba-agent에 그대로. 저장은 메타DB에서 **ClickHouse**로: 원본 묶음 `diag_bundles`와 구조화 행 `diag_sessions`(processlist·currentOp·INNODB_TRX·lock 대기, 쿼리에 fingerprint·digest)·`diag_status`(status·serverStatus 1초 원래 값)·`diag_os`(OS 1초 원래 값)·`diag_captures`. 메타DB에는 `diag_policies`만 남고 `diag_blobs`·`diag_captures`는 지운다(과거 수집은 옮기지 않음). 보존은 `expire_at` TTL로 기본 30일, 전체 상한 기본 100GiB(v1.1은 14일·20GiB). ClickHouse가 없으면 서버진단은 꺼진다.<br>- 요약·그래프·증상 안내·수집 간 비교 화면과 `view` API를 지운다. 화면은 목록·정책·파일 원문·검색·내려받기·삭제. 해석은 로그 분석 시스템의 추후 과제(log-collection.md 16장).<br>- 용어를 Percona Toolkit에 맞춤(log-collection.md 6.4): **fingerprint**는 값을 `?`로 바꾼 추상화 문장(pt-fingerprint와 같은 규칙, 골든은 pt-fingerprint 출력), **digest**는 fingerprint의 MD5 마지막 64비트로 pt-query-digest의 query ID와 같은 값. 모든 표(slow·general·audit·DDL·메시지·진단 세션)에 `fingerprint String`·`digest UInt64`. C1에서 `slow_queries`의 `fp_text`→`fingerprint`, `fingerprint`(xxhash64)→`digest`로 이름을 바꾼다. 단계 D6, 구현 전 |
| v0.5.67 | **로그 수집·저장으로 범위를 좁힘**([log-collection.md](log-collection.md) v2.0, 과거 `log-analysis.md`).<br>- dba-agent는 수집·저장·수집 감시·원문 조회와 분석 시스템과의 계약까지만 맡는다. 패턴 묶기·이상 탐지·원인 분석·AI 요약은 따로 만들 로그 분석 시스템으로 넘기고 추후 과제로 남긴다(LA43, 16장).<br>- 모든 행에 원문·정규화 문장·지문: `logs.msg_norm`·`msg_fp`, `query_events`·`change_events`의 `fingerprint`·`fp_text`, `norm_ver`. 메시지 정규화 규칙(날짜·숫자·UUID·GTID·주소·따옴표 값을 `?`로, 오류 코드는 남김), agent가 넣을 때 계산, 과거 행은 다시 계산하지 않음(LA44·LA45, 6.4). 읽기 전용 계정 `analyzer`(LA46).<br>- 웹 메뉴 '로그분석'을 '로그수집'으로. 탭: 수집 현황(기본)·수집 정책·로그 조회·저장소(LA48, 9장). 웹의 집계(p95·그래프·묶음)는 빼고, 로그인 실패 급증 알림과 알림 요약은 코드를 남기되 기본 꺼짐(LA47).<br>- 단계 C1(정규화·지문)→C2(웹 4탭)→C3(분석 기능 정리), 구현 전 |
| v0.5.66 | **로그 분석 L5 구현: 알림 요약**([log-collection.md](log-collection.md) v1.6, 10.1).<br>- 서버가 있는 warning·critical 알림마다, 그 서버의 알림 전 30분과 뒤 2분 로그(경고 이상 줄, slow 지문, 쓰기량, DDL·보안 사건, 로그인 실패, controller 사건)를 ClickHouse에서 64KiB 안으로 읽어 모델(기본 `claude-opus-5-5`)에 보내고, 요약(무슨 일·근거·같은 시간대의 작업·볼 곳, 글자만)을 알림의 Slack 스레드에 붙인다. 같은 서버는 10분에 한 번, 읽고 요약만 한다.<br>- Slack bot token 전송(`slack.bot_channels`, vault `slack.bot_token`, `chat.postMessage`). 모델 키는 vault `anthropic.api_key`이며 없으면 요약하지 않는다.<br>- 메타DB 0029(`alert_log.host`·`slack_channel`·`slack_ts`, `alert_summary`). `GET /v1/alerts/{id}/summaries`, `dbactl alert summary`, 웹 '알림 이력'의 요약 펼치기 |
| v0.5.65 | **로그 분석 L4 구현**([log-collection.md](log-collection.md) v1.5, 7.7). 웹 '로그' 메뉴(검색·slow query 지문·쿼리 기록·변경 그래프)와 서버 상세 "최근 오류 로그" 카드([webui.md](webui.md) 6.14). API `GET /v1/logs/search·slow·queries·changes`(계정 reader, 고정 SQL 틀, prod 원문은 prod operator 이상, 감사 `log.view`). controller 이벤트(job·audit·conf_change·alert·diag·controller 로그)를 ClickHouse `events`로 내보냄(임대 행으로 한 대만). 로그인 실패 급증 알림(`log.auth_fail`)과 예외 `log_auth_exceptions`(`dbactl log auth-exception`), Prometheus `DBAMySQLAbortedConnects`. `dbactl log search·slow·queries·changes`, `log status --audit`. 메타DB 0028 |
| v0.5.64 | **로그 분석 L3 구현**([log-collection.md](log-collection.md) v1.4, 7.6에 구현 세부). agent가 로컬 binlog(`mysql_binlog`)와 oplog(`mongod_oplog`)를 따로 읽어 분 단위 변경 요약·DDL·큰 트랜잭션·보안 사건(`dcl`·`destroy`·`routine`·`system_table`·`user_admin`)을 `change_events`에 넣음. 업로드 출처의 S3 binlog 객체도 읽음. 모든 로그 파서에 비밀번호 지우기. binlog는 처음 켤 때 가장 새 파일 끝에서 시작(backfill 안 씀), oplog는 PITR 전송과 따로 1초마다 읽음. 의존성 `go-mysql-org/go-mysql` 추가 |
| v0.5.63 | **로그 분석 L2 구현**([log-collection.md](log-collection.md) v1.3, 7.5에 구현 세부). 수집 agent가 RDS·Aurora(MySQL·PostgreSQL·MSSQL, CloudWatch와 MSSQL audit SQL), EC2 CloudWatch 그룹, 백업 버킷 업로드, 따로 정한 S3·CloudWatch 경로를 읽음. 메타DB `log_sources`·`log_host_map`·`log_collectors`·`log_cursors`(마이그레이션 0027). 위치는 controller가 가져 담당을 바꿔도 이어 읽음(다시 읽은 줄은 `row_id`로 합쳐짐). `log_source_check` Job(저장 전 보내지 않고 읽어 봄), 출처 감시 알림(failing·지연 15분, gap, unmapped), 업로드 로그 객체 보존 `log.s3_keep_days`(기본 30일). `dbactl log source·rds·ec2·collector`. MSSQL audit 비밀번호는 vault `mssql.<출처>`. Slack 알림 두 곳에 남아 있던 이모지 코드를 지움(9.6 글자만) |
| v0.5.62 | **로그 분석 L1 구현**([log-collection.md](log-collection.md) v1.2, 4·5·12·14장). 로컬 Linux 로그(MySQL error·slow·general·audit, mongod, journal)를 agent가 읽어 controller 중계나 ClickHouse로 직접 보냄. 메타DB `log_policies`(서버별, env·hostname 키)·`log_status`(마이그레이션 0026), `dbactl log policy·status·secret`, 중계 지표와 Prometheus `DBALogRelayFailing`·`DBALogRelayRejecting`. 위치는 상태 디렉터리의 `logship.db`. 멈춘 사이 회전된 파일은 과거 inode를 찾아 남은 부분을 읽음 |
| v0.5.61 | **로그 분석 L0 구현**([log-collection.md](log-collection.md) v1.1, 6.1·6.3·11.4·14장). ClickHouse 스키마·계정 파일과 적용 스크립트(`deploy/clickhouse/`), 로그 샘플(`internal/logparse/testdata/`). 데이터베이스 이름은 질의 변수로 줄 수 없어 `__ENV__`를 바꿔 적용하고, `merge()` 뷰는 `REGEXP(…)`로, 중복 합치기 조회는 `SETTINGS final = 1`로 한다. audit이 꺼진 MySQL의 로그인 실패는 error log `MY-010926`(verbosity 3)에서도 사용자·주소를 읽는다 |
| v0.5.60 | **로그 분석 설계 v1.0**([log-collection.md](log-collection.md)). 정할 것을 모두 정함: Windows dba-agent(11.2-8)는 로그 분석 L0~L5를 구현한 뒤에 만들고, 그때까지 Windows 로그는 CloudWatch·S3 업로드로 모은다(LQ17). L6(Windows 로컬)과 MSSQL 권한은 Windows dba-agent 때 정한다 |
| v0.5.59 | **로그 분석 설계 v0.19**([log-collection.md](log-collection.md) LA40, 11.2, 11.4). MySQL audit은 설치 기본값(꺼짐) 그대로 두고, 설정 반영 기능(`config_apply`, 로드맵 2차)이 생기면 `CONNECT,QUERY_DDL,QUERY_DCL`로 켠다(LQ26 닫음). 그전에는 켜진 서버의 audit만 있는 그대로 읽고, audit 꺼짐 알림은 두지 않는다. MySQL 로그인 실패는 audit이 켜질 때까지 mysqld_exporter `aborted_connects`로 건수만 본다(Prometheus `DBAMySQLAbortedConnects`, 5분 20/100) |
| v0.5.58 | **로그 분석 설계 v0.18**([log-collection.md](log-collection.md) LA34, 3.5.1). EC2 CloudWatch 그룹 규칙은 `/aws/ec2/instance/{host}/{type}` 하나만 쓴다. 공용 그룹 `/datadog/ec2`(규칙 B)는 해당 없어 지우고, 그룹 이름이 hostname인 서버(규칙 C)는 설정을 바꾼다. 수집 IAM 접두어는 `/aws/rds/*`·`/aws/ec2/instance/*` 둘 |
| v0.5.57 | **로그 분석 설계 v0.17**([log-collection.md](log-collection.md) 3.5.1, 15.2). 그룹 이름이 hostname인 EC2 서버(규칙 C)는 CloudWatch agent 설정을 규칙 A `/aws/ec2/instance/<hostname>/<type>`으로 바꾼다(LQ25). 수집 IAM은 `/aws/rds/*`·`/aws/ec2/instance/*`·`/datadog/ec2` 접두어 셋만. Windows 설정 예(ERRORLOG `encoding: utf-16le`, System 이벤트 XML) |
| v0.5.56 | **로그 분석 설계 v0.16**([log-collection.md](log-collection.md) 11.2). MySQL audit은 DBA가 서버마다 직접 켠다(`SET GLOBAL` + `server_audit.cnf`, `SET PERSIST`는 쓰지 않음). 서버 수정에는 설정 값 변경이 없고 `config_apply`는 로드맵 2차라서다. agent가 `server_audit%` 값을 읽어 꺼진 서버를 `audit_off`·`audit_partial`로 알리고 `dbactl log status --audit`로 보여 준다 |
| v0.5.55 | **로그 분석 설계 v0.15: 보안 점검**([log-collection.md](log-collection.md) 11장, LA39~LA42). binlog·oplog의 보안 사건(DCL, 시스템 표 쓰기, DROP·TRUNCATE, 트리거·루틴, MongoDB 계정·역할, dropDatabase)을 원문·연결 번호와 함께 건마다 `change_events.kind=security`로 넣고 비밀번호·해시는 지움. MySQL audit을 `CONNECT,QUERY_DDL,QUERY_DCL`로 켬(읽기는 LQ26). MongoDB Community는 audit이 없어 읽기를 볼 수 없음을 받아들임. MySQL·MongoDB·PostgreSQL·MSSQL 로그인 실패를 `FAILED_CONNECT`로 맞추고 controller가 1분마다 세어 서버당 5분 20건 warning·100건 critical, 한 주소의 사용자 5개 이상 warning(예외 `log_auth_exceptions`). 장 번호 11~14를 12~15로 |
| v0.5.54 | **로그 분석 설계 v0.14 정리**([log-collection.md](log-collection.md)). 내용은 바꾸지 않고 지금 결정에 맞춰 앞뒤를 맞춤: 판별 메모를 DESIGN 변경 이력으로 넘김, 결정 표 번호 순서, "aws cli 업로드"를 CloudWatch agent·백업 버킷 업로드로, 계획·`direct` 넣기의 env 규칙(수집 agent는 줄의 env), IAM을 controller 서버 Role 한 곳으로, 알림·API·dbactl·시험에 EC2 매핑·수집 agent 지정을 더함, 14장을 남은 것·L2 전에 할 일·정한 것·근거로 다시 묶음 |
| v0.5.53 | **로그 분석 설계 v0.13**([log-collection.md](log-collection.md) 3.5). EC2 PostgreSQL 서버의 `log_line_prefix`는 `%t:%r:%u@%d:[%p]:`(RDS 기본과 같아 해석기 하나). LQ1b 닫음 |
| v0.5.52 | **로그 분석 설계 v0.12**([log-collection.md](log-collection.md) LA34, 3.5.1). 실제 CloudWatch agent 설정 두 벌(Linux 공용 그룹 `/datadog/ec2` + stream `{host}/{type}`, Windows 그룹 = hostname + stream `errorlog1`·`system`)을 보고 EC2 CloudWatch 경로를 배치 규칙 여러 개(A `/aws/ec2/instance/{host}/{type}`, B 공용 그룹, C 서버마다 그룹)와 `{type}` 별칭 표로 바꿈. `timestamp_format`이 없어 시각은 줄에서 읽고, slow 말고는 여러 줄을 이어 붙임. Windows ERRORLOG 원본은 UTF-16LE(BOM): CloudWatch로 받으면 UTF-8이라 수집 쪽은 할 것이 없고, S3 원본은 BOM으로 판단, CloudWatch agent는 `encoding: utf-16le`로 원본을 올리기를 권함. 규칙 C의 IAM 범위(LQ25)는 남음 |
| v0.5.51 | **로그 분석 설계 v0.11**([log-collection.md](log-collection.md) 3.5.1·3.5.2). EC2에 env 태그가 없어 dba-agent가 없는 서버의 env·엔진은 같은 hostname의 S3 업로드 키나 `dbactl log ec2 map`으로 정하고, 정해지지 않으면 수집하지 않는다. CloudWatch `{type}`은 `error`·`slowquery`·`general`·`audit`, CloudWatch agent의 여러 줄·시각 설정을 믿는다. S3 업로드는 지금 새 배치로 바꾸고 과거 경로는 읽지 않는다. PostgreSQL `log_line_prefix`·Windows 인코딩은 확인 중 |
| v0.5.50 | **로그 분석 설계 v0.10**([log-collection.md](log-collection.md) LA34·LA37·LA38). EC2 CloudWatch 그룹의 `{db}`는 서버 hostname, 올리는 도구는 CloudWatch agent. AI 요약은 Slack bot token(vault `slack.bot_token`)으로 알림 스레드에 답글. 외부 모델에 prod 로그 원문을 마스킹 없이 보냄 |
| v0.5.49 | **로그 분석 설계 v0.9**([log-collection.md](log-collection.md) LA34~LA36, 3.5). EC2 서버의 CloudWatch 업로드는 그룹 `/aws/ec2/instance/{db}/{type}`을 발견해 읽는다(출처 kind `ec2`). S3 업로드는 DB백업·파일백업과 같은 버킷·배치 `backups/<env>/<hostname>/logs/<type>/<YYYY>/<MM>/<DD>/`(출처 kind `upload`, 30일 뒤 controller가 지움). RDS 로그를 S3에 올리는 사내 파이프라인은 없어 RDS·Aurora는 CloudWatch만(MSSQL audit 제외). 수집 agent env는 prod |
| v0.5.48 | **로그 분석 설계 v0.8**([log-collection.md](log-collection.md) LA3·LA21·LA33, 7.3). S3·CloudWatch 수집 agent는 controller 서버에 dba-agent 하나로 두고 모든 env의 출처를 맡는다(env마다 전용 EC2에서 바꿈). 줄의 env는 출처 정의로 정한다. 보내는 곳 기본값은 DB 서버 agent `relay`, 수집 agent `direct`(넣기 계정 `ingest_collector`). 읽기 IAM은 controller 서버의 Instance Role에 출처를 나열해 붙인다 |
| v0.5.47 | **로그 분석 설계 v0.7**([log-collection.md](log-collection.md) 5.5). agent가 로그를 보내는 곳을 `relay`(controller의 로그 중계, 기본)와 `direct`(ClickHouse 직접) 중에서 고른다. 중계는 dba-controller 프로세스 안의 기능으로(따로 띄우는 바이너리·서비스·옵션 없음) 기존 agent API(8443) `POST /v1/agents/{id}/logs/{table}`로 받고, agent 인증서(CN agent ID, OU env)로 env·서버를 확인해 ClickHouse에 넣은 뒤에만 성공을 돌려준다. 동시 처리·본문 합계 상한을 넘으면 503. ClickHouse 넣기 계정(`clickhouse.relay`)은 controller vault에만 둔다 |
| v0.5.46 | **로그 분석 설계 v0.3**([log-collection.md](log-collection.md)). ClickHouse는 DBA팀이 최신 버전으로 운영. 보존·slow 기준·general·audit은 제안대로. RDS(MySQL·PostgreSQL·MSSQL)·Aurora(MySQL·PostgreSQL) 로그는 RDS API로 인스턴스를 찾아 경로 규칙으로 CloudWatch·S3에서 찾고, 없으면 수집하지 않음. 수집 주기(CloudWatch 30초, S3 1분, 발견 10분, CloudWatch API 할당량을 나눠 씀). v0.4: env마다 ClickHouse 데이터베이스, OS 로그는 커널·warning 이상·유닛 상태·인증만, 수집 담당은 env마다 전용 EC2, 같은 계정만, CloudWatch 끌어오기만, binlog·oplog 요약만, RDS MSSQL은 error·agent만. v0.5: RDS MSSQL audit은 옵션 `SQLSERVER_AUDIT`로 S3에 감(읽는 방법은 미정), EC2 서버의 S3 업로드 반영, Vector는 원격·관리 서버에 쓰지 않음(S3는 SQS 알림, CloudWatch는 Firehose가 필요). v0.6: RDS MSSQL audit은 수집 담당 agent가 `rds_fn_get_audit_file`로 읽음, Vector는 지금 쓰지 않음 |
| v0.5.45 | **로그 분석 설계 v0.2**([log-collection.md](log-collection.md)). Prometheus exporter(mysqld·mongodb·node·windows·sql)는 로그 파일을 읽는 기능이 없음을 확인. 수집 대상을 MySQL general·audit(server_audit)·binlog, MongoDB oplog, OS journal, Windows(MSSQL·이벤트 로그, Windows dba-agent 뒤), RDS·Aurora의 slow·error·general·audit(CloudWatch), 서버가 aws cli로 올린 파일(S3·CloudWatch)로 넓힘. binlog·oplog는 행 내용 없이 변경 요약만 |
| v0.5.44 | **로그 분석 설계 초안**([log-collection.md](log-collection.md), 구현 전). dba-agent가 로컬 로그(MySQL error·slow, mongod, journal)를 직접 읽고, S3·CloudWatch 출처는 출처마다 정한 수집 담당 agent가 읽어 ClickHouse(`dba_logs.logs`·`slow_queries`·`events`)에 넣는다(D24, D22의 수집기 배포 방식을 바꿈). controller는 Job·감사·파일 변경·알림·진단 이벤트를 넣는다. 정할 것은 log-collection.md 14장 |
| v0.5.43 | **알림 이력**.<br>- controller가 Slack으로 보내는 알림(9.6)마다 메타DB `alert_log`에 1행을 남긴다(0025): 시각, env, 등급, 내용, 결과(보냄·실패·버림·채널 없음·기록만), 채널, 시도 수, 오류.<br>- 웹 '알림 이력' 화면, `dbactl alert list`, `GET /v1/alerts`. 90일 보관(보존 주기가 지움).<br>- Prometheus(Alertmanager) 알림은 기록하지 않는다 |
| v0.5.42 | **로컬 용량 상한**.<br>- DB백업 정책 `local_max_gb`(엔진마다): agent가 DB백업 뒤 `local_keep`에 더해 오래된 자동 사슬부터 지운다.<br>- 파일백업 정책 `local_max_mb`(서버마다): controller가 `conf_delete` Job으로 오래된 자동 사본부터 지운다.<br>- 0은 상한 없음이다.<br>- 가장 최근 전체 사슬, 파일마다 가장 최근 사본, 수동 사본은 지우지 않는다. 그래도 넘으면 보존 주기에서 한 번 알린다.<br>- 메타DB `backup_policies.local_max_gb`, `conf_policies.local_max_mb`, `conf_copies.bytes`(0024). agent가 파일 사본 크기를 보고한다.<br>- 자세한 것은 [backup-redesign.md](backup-redesign.md) 16장, [conf-backup-redesign.md](conf-backup-redesign.md) 14.7 |
| v0.5.41 | 메타DB의 모든 테이블·컬럼에 한국어 comment(마이그레이션 `0023_comments.sql`, 28개 테이블·317개 컬럼). 컬럼 정의는 `SHOW CREATE TABLE` 그대로에 COMMENT만 붙이고 `ALGORITHM=INPLACE, LOCK=NONE`으로 적용(정의가 다르면 다시 만들지 않고 실패). 실습 메타DB에서 comment를 뺀 정의가 적용 전과 같음을 확인. MySQL에는 스키마 comment가 없다. 새 테이블·컬럼은 그 마이그레이션에서 comment를 붙인다(`TestMySQLComments`) |
| v0.5.40 | **진단 수집(diag) 설계**([diag.md](diag.md); 계획 문서 diag-plan.md는 끝난 뒤 diag.md 12장으로 합침). RainGauge(PHP + pt-stalk)를 dbaagent 기능으로 흡수(D23). agent가 서버·엔진별 정책(기본 꺼짐)의 트리거(MySQL global status·복제 지연·CPU, MongoDB serverStatus 경로)를 1초마다 확인하고, N회 연속 넘으면 DB·OS 상태를 Go로 직접 모아(pt-stalk와 같은 파일 이름·`TS` 형식) tar.gz로 묶어 보고에 실어 보내고, controller가 **메타DB**(`diag_blobs`)에 저장한다(8.3, 묶음 16MiB·전체 20GiB 상한). 1차 범위 MySQL + MongoDB. prod 수집 상세(쿼리 원문)는 operator 이상, 감사 `diag.view`. 기존 RainGauge 데이터 import 없음. 수동 수집 Job `diag_capture`, 메타DB `diag_policies`·`diag_captures`·`diag_blobs`(0022), agent API `diag-policy`·`diag-captures`. S3·IAM은 바꾸지 않는다(처음에 정한 S3 `diag/` prefix에서 바꿈). 원본 수집기를 실습에서 돌려 9.7·26.10 클라이언트의 `\G` 거부, 26.10 버전 판별 실패, `INNODB_LOCK_WAITS`·`SHOW SLAVE STATUS` 없음, AL2023의 netstat·iostat 등 없음을 확인했고, 그 출력을 파서 시험 샘플로 남겼다(`internal/diag/parse/testdata`). **D1 파서 구현**(`internal/diag/parse`: 묶음 읽기와 거부 규칙, 페이지·mysqladmin·세로 형식·mutex·lsof·검색·serverStatus·currentOp, 실측 샘플 골든·fuzz). **D2 agent 구현**(`internal/agent/diag`: 엔진별 트리거 루프, MySQL·MongoDB·`/proc` 수집기, 디스크·크기·횟수 안전장치, 16MiB 묶음, `outbox-diag`(10개·500MiB 넘으면 묶음 버림), `diag_capture` Job, `dba_diag_*` 지표. MySQL 8.4·9.7·26.10, MongoDB 9.0 실습 확인). **D3 controller 구현**(0022, store contract, agent 보고 확인(sha256·파일 목록·거부 규칙, 413), 운영자 API(목록·파일·페이지·보기 8종·검색·다운로드·삭제·수동 수집·정책), 묶음 캐시, 전체 상한 `diag.max_total_gib`, 보존(`keep_days`·failed 7일·deleted 30일), Slack 10분 묶음, 감사 `diag.view`·`diag.policy`·`diag.delete`, `dbactl diag`, e2e). **D4 웹 화면**(메뉴 진단: 목록·서버별 14일 막대·지금 수집, 상세 탭(요약·processlist/currentOp·status/serverStatus SVG 그래프·InnoDB·lock 대기·mutex·OS·파일·검색), 정책 목록·수정, 서버 상세 진단 카드, 웹 허용 목록에 진단 API, 권한 표·화면 시험·스크린샷). **D5 실습 검증**(MySQL 9.7·26.10, MongoDB 8.3·9.0에서 수동·트리거 수집, 화면, controller 멈춤 중 outbox 보존. 30초 수집 agent CPU 1~2%·DB 4% 이하, 묶음 MySQL 약 0.2MB·MongoDB 약 1MB. MongoDB `top` 명령 파일을 `mongotop`으로 바꿈(OS `top`과 섞임). 기본 트리거 그대로, diag.md 11.1). 로드맵 M8 |
| v0.5.39 | **메이저 업그레이드 1차**([major-upgrade.md](major-upgrade.md)): 기존 서버에서 바로 올림. 엔진 경로 MySQL 8.4→9.7, 9.7→26.10, MongoDB 8.3→9.0(한 번에 한 단계), 도구·exporter는 같은 계열의 더 큰 메이저. Job `upgrade_check`(점검만, operator)·`major_upgrade`(변경 단계로만, operator+확인, prod admin)·`mongodb_fcv`. 변경 동작 `major`(`--item mysql:major@mysql97`), 엔진 메이저는 남은 시간 60분. 24시간 안 DB백업이 없으면 경고만. 변경 요청 `db_backup`(기본 끔, 켜면 "아직 지원하지 않습니다"로 막음). 새 서버가 데이터를 바꾼 뒤 실패하면 `restore: true`와 Critical 알림. 도구·exporter 업데이트는 설치된 메이저의 저장소에서. 실습에서 MySQL 8.4→9.7→26.10, MongoDB 8.3→9.0과 FCV, 없어진 옵션 실패 주입을 확인(`lab.sh majors`). **agent: bootstrap_token이 비어 있으면 종료 코드 78**(재시도 없이 끝냄). README에 웹 UI 화면 |
| v0.5.38 | **rpm spec에 `major`와 소스 sha256 검증**(6.5): `%global major 1`(버전이 메이저와 다르면 spec 단계에서 거부), `%global source_checksum sha256`, `dist.sh`가 tarball마다 `.sha256`. 실습·컨테이너 시험의 agent 버전을 0.1.x → 1.0.x로 |
| v0.5.37 | **저장소 ID를 메이저 버전에 맞춤**(6.4·6.5): 1.0.0 릴리즈에 맞춰 `dba-agent0` → **`dba-agent1`**, `dba-controller0` → **`dba-controller1`**(사내 규칙: 저장소 ID 끝 숫자 = 메이저). spec은 `packaging/rpm/dba-agent1/`, `dba-controller1/`. 패키지 이름(`dba-agent`, `dba-controller`)은 그대로. 다음 메이저는 `dba-agent2`이고, 메이저를 넘는 agent 자체 업데이트는 그때 다룬다 |
| v0.5.36 | **파일백업 이력 줄마다 복원 버튼**([webui.md](webui.md) 6.5, [conf-backup-redesign.md](conf-backup-redesign.md) 14.5). 최신 사본과 내용이 다른 사본 줄에 `복원…`: 그 사본과 최신 사본 비교를 복원 양식을 펼친 채 연다. 아무것도 쓰지 않은 복원의 빈 "복원 전" 세트도 보관 작업이 1시간 뒤 지운다. **로그인 화면 안내 문구 제거**([webui.md](webui.md) 4.2): 로그인·비밀번호 변경·OTP·OTP 등록 화면의 단계 표시·도움말과 로그아웃·비밀번호 변경 뒤 알림을 없앴다. **서버 화면 안내 카드 제거**([webui.md](webui.md) 6.1): 업데이트 대상 · 문제 있는 서버 · DB백업 정상 카드를 없앴다(필터 개수·칩·저장된 보기로 본다) |
| v0.5.35 | **파일백업 3·4단계와 변경 전 파일백업**([conf-backup-redesign.md](conf-backup-redesign.md) 14.4~14.6). **저장 위치**: 정책 `location`(s3·local·both)·`storage`·`local_path`·`local_keep`, 마이그레이션 0021. 로컬에만 있는 사본은 agent가 보고에 내용을 실어 보내고 controller가 보관해 읽는다(읽기 중계 Job 없음). 로컬 보존은 controller가 정해 `conf_delete` Job으로 지운다. **파일 복원**: `POST /v1/conf/restores`·`conf_restore` Job·`dbactl conf restore`. 가린 값은 지금 파일 값으로 채우고 없으면 거부, 검사(`mysqld --validate-config`·mongod 섹션·파싱), "복원 전" 수동 파일백업, 소유자·모드 유지, 재시작과 실패 시 롤백. operator, prod admin + 서버 이름, 감사 `conf.restore`. **변경 전 파일백업**: 서버 수정 확인 화면 체크박스(기본 켬) → change 1단계 `conf_backup`, API `conf_backup`, dbactl `--no-conf-backup` |
| v0.5.34 | **패키지 메뉴에 배포·실행이력**([webui.md](webui.md) 6.2, 6.9). `변경`·`Job` 메뉴를 없애고 패키지 화면 위 버튼 `목록` · `배포`(`/changes`) · `실행이력`(`/jobs`)으로. 화면 글의 change는 **배포**, Job은 **실행**(실행 ID, "실행 중 N"). 주소·API·dbactl·ID는 그대로 |
| v0.5.33 | **화면 구성 통일**([webui.md](webui.md) 6.4~6.6). 정책은 **백업정책** 메뉴 한 곳: 위 버튼 `DB백업` · `파일백업` · `예약`(`/policies`, `?tab=file`, `?tab=schedules`). 파일백업 정책·파일별 정책은 파일백업 화면에서 옮겼다(`/config?tab=policy`는 `/policies?tab=file`로 넘어감). DB백업·파일백업 화면은 같은 모양의 `전체` · `자동` · `수동` 버튼(DB백업은 왼쪽 "종류" 필터를 버튼으로, `?kind=`; 파일백업은 `?tab=auto`로 자동 사본만). API·dbactl은 그대로 |
| v0.5.32 | **파일별 정책, 용어 "파일백업"(메뉴 "파일" → "파일백업")**([conf-backup-redesign.md](conf-backup-redesign.md) 5.5, 14.3, D9·D10). 서버 정책 안에서 파일마다 백업 켜기/끄기·직접 수정 알림·보존(기간·최소 개수)을 정한다(`conf_policies.file_rules`, 마이그레이션 0020). agent가 인벤토리 `conf_files`로 후보 파일(정책이 끈 것·사본 없는 것 포함)을 보고한다. 화면: 정책 탭 `파일별…`(`/config?tab=policy&edit=`), 서버 카드 "백업 N / M개". dbactl `conf policy file`, `conf files`에 RULE 열. prod에서 파일을 빼려면 admin. 기능 이름 "conf 백업" → **"파일백업"**, "손 수정" → **"직접 수정"**, "백업" → **"DB백업"**, "복구" → **"DB복구"**, 메뉴 "정책·일정"(백업 설정·일정) → **"백업정책"**(화면·문서·도움말·점검 메시지; 명령·API·Job 이름·URL은 그대로) |
| v0.5.31 | **conf 백업 재설계 2단계**([conf-backup-redesign.md](conf-backup-redesign.md) 14.2). **대상 확장**: `catalog.ConfFiles`가 설치된 패키지(exporter 셋, datadog, dba-agent, prometheus, alertmanager, grafana)의 conf 파일을 glob으로 정한다. 파일 식별은 절대 경로, 엔진 파일은 과거 S3 경로 그대로, 그 밖은 `conf/<package>/<path>/`. **형식별 파서·가리기**: ini·yaml·env·text, 항목별 비밀 조각(기본 password·secret·token·api_key), text는 가리지 않고 줄 diff만. **정책 항목**: `off`(패키지 빼기, prod 더하기 admin)·`extra_paths`(`/etc/` 아래, 비밀 파일 거부)·`extra_keys`, 마이그레이션 0019. **Job 귀속**: 모든 Job이 건드리는 패키지를 묶고 끝나면 다시 비교. **Slack**: 직접 수정을 서버별 1분 묶음. **DB 백업 `conf_set`**: manifest에 엔진·exporter 파일 사본 키, 보존이 지우지 않는다. 화면: 파일 목록(칩), 정책에 빼기·추가 경로·추가 키, 서버 상세 "파일 N개". API `GET /v1/conf/files`, `path` 인자. CLI `dbactl conf files`, `--path`, `conf policy set --skip --extra-path --extra-key` |
| v0.5.30 | **새 Job 화면 없앰**([webui.md](webui.md) 6.3): 수동 백업은 백업 화면의 `/backups/new`, 복구·복구 시험은 복구 화면에서만 만든다. Job 메뉴는 목록·상세·취소. 예전 `/jobs/new` 주소는 해당 화면으로 넘긴다. **복구 사전 확인 강제**: `POST /v1/jobs`가 restore·restore_test를 만들 때 `POST /v1/restores/plan`과 같은 확인을 돌려 오류면 400 |
| v0.5.29 | **conf 백업 재설계 1단계**([conf-backup-redesign.md](conf-backup-redesign.md) 14). 메뉴 "설정 이력" → "conf 백업"(이후 "파일"로 바꿈, 탭: 자동 이력·수동 conf 백업·정책). **서버별 conf 백업 정책**(`conf_policies`: 켬·끔, 주기 1~60분, 보존 `keep_days`·`keep_min`, 알림): 기본 꺼짐, 마이그레이션 0018이 엔진이 있는 기존 서버를 켜짐으로 옮긴다. agent는 1분마다 정책을 받아 꺼져 있으면 감시를 멈춘다. agent.yaml `config_every`는 실험용 덮어쓰기로만 남는다(기본 0 = 정책). **수동 conf 백업**(`POST /v1/conf/backups`, `conf_backup` Job, 메모, 보존 없음, 삭제는 dev·stg operator·prod admin). **정책이 꺼진 서버의 DB 백업**은 그때 엔진 conf 사본(`backup`)을 남겨 manifest `config_key`가 비지 않는다. 사본마다 `conf_copies` 행. 보존은 파일마다 기간 + 최소 개수, 수동·백업 사본은 참조되는 동안만. **Slack은 직접 수정만** 보낸다(Job 변경은 감사 로그만). dbactl `conf`(별칭 `config`) `policy`·`backup`. 메타DB 0018 |
| v0.5.28 | **백업 재설계 2~5단계**([backup-redesign.md](backup-redesign.md) 16). **저장 위치**: 백업마다 S3(기본 버킷 또는 이름 붙인 S3 저장소)·로컬(`/backup`)·둘 다. 사본은 manifest `copies`에 위치별로 남고, S3 사본은 controller가, 로컬 사본은 agent가 지운다(최근 `local_keep`개 사슬 정리, `backup_delete` Job). `S3로 복사`(`backup_copy`), 접근 확인(`storage_check`). 이름 붙인 저장소는 `storages` 표(모든 env admin), 일별 사용량은 `storage_usage`(보존 작업이 기록). binlog·oplog는 계속 기본 버킷. **물리 백업**(MySQL, Percona XtraBackup 8.4, `percona-xtrabackup-84`): xbstream + zstd를 10 GiB 조각으로, 증분은 LSN 사슬(`incr_cron`, `incr_max` 기본 13). 보존은 남는 증분의 앞 사슬을 함께 남긴다. 복구는 사슬을 풀고 prepare한 뒤 move-back, 과거 datadir는 옆에 남긴다. **복구 화면**(`/restore`): 3단계, controller 사전 확인(`POST /v1/restores/plan`, dbactl `restore run --plan`), 복구 이력, 과거 데이터 디렉터리 지우기(`restore_cleanup`). **스토리지 화면**(`/storage`). 메타DB 0017 |
| v0.5.27 | **백업 재설계 1단계**([backup-redesign.md](backup-redesign.md) 14): 자동·수동 백업 구분(수동은 Job, 메모 필수, 보존 없음, `DELETE /v1/backups/{id}`로 직접 삭제·prod는 admin). 백업 설정은 서버별이고 기본은 자동 백업·PITR 모두 끔(env 행 없음, 마이그레이션 0016이 기존 서버에 지금 쓰던 값을 옮김: D3). PITR은 설정의 별도 스위치로 binlog·oplog 전송을 켜고 끈다. prod에서 끄려면 admin. 물리 백업·증분은 설정 항목만 있고 XtraBackup 패키지가 준비될 때까지 거부한다. **한 서버에 엔진 여러 개**([server-edit.md](server-edit.md) 3): MySQL과 MongoDB를 한 서버에 함께 설치할 수 있고, 설치된 엔진마다 도구·exporter를 설치할 수 있다. 패키지 화면은 엔진마다 열을 둔다. **엔진 설치는 도구(mysql-shell, mongodb-tools, mongosh)를 함께 설치하지 않는다**(D15 변경): 도구는 서버 수정에서 따로 설치하고, 백업 도구가 없으면 백업·복구 Job이 사전 확인에서, 자동 백업 켜기가 저장할 때 거부된다 |
| v0.5.26 | **웹 로그인 규칙 완화**([webui.md](webui.md) 4.3·4.5·4.6): 비밀번호는 비어 있지만 않으면 된다(길이 제한 없음, ID와 같아도 됨). 임시 비밀번호는 ID와 같다. 비밀번호·TOTP 실패로 계정을 잠그지 않는다(`web.lock` 없음, IP별 1분 10회 제한은 유지). 유휴 로그아웃 없음(`session_idle` 기본 0), 최대 수명 12시간은 유지 |
| v0.5.25 | **서버 유지관리**([server-maintenance.md](server-maintenance.md)): 서버 상세에 유지관리 카드(자동 마이너 업그레이드, 유지관리 시간, 다음 유지관리, env 순서), 보류 중인 유지관리 표(`지금 적용` / `다음 유지관리 시간에 적용`, 예약 취소), 백업 카드. agent 인벤토리에 저장소별 버전 목록(`versions`)을 실어 버전 목록이 바로 뜬다(최신·권장·사용 중 서버 수). 패키지·저장소마다 **권장 버전**(모든 env admin). **자동 마이너 업그레이드**(기본 꺼짐, env 기본값 + 서버별): 권장 버전이 있는 도구·exporter·모니터링·agent를 유지관리 시간 1시간 전에 예약, dev → stg(3일) → prod(6일), 실패하면 전체 멈춤. 엔진은 나중. 유지관리 시간에 요일(`sat 03:00-06:00`). API `/v1/agents/{host}/maintenance·versions·auto-upgrade`, `/v1/recommendations`, `/v1/auto-upgrade`, dbactl `recommend`·`auto-upgrade`. 메타DB 0015 |
| v0.5.24 | **패키지 화면·롤아웃**([package-view.md](package-view.md)): 서버 목록 패키지 보기(서버 × 패키지), 패키지 목록·상세, 패키지 하나를 여러 서버에 거는 **롤아웃**(= 서버별 change 묶음, 기본 동시 1대·실패 시 나머지 취소·env 순서 dev → stg → prod, prod가 있으면 `prod` 입력). 롤아웃에서는 엔진 설치·삭제·중지를 막는다. 웹 `변경` 메뉴(`/changes`), 서버 목록 여러 대 업데이트는 롤아웃 확인 화면으로. 웹 `POST /v1/jobs`는 backup·restore·restore_test·pkg_versions만(패키지 작업은 change·롤아웃으로, 예약은 그대로). catalog에 mysqltop·mongodbtop(도구), **datadog-agent**(모니터링: API 키는 controller vault에 하나, site는 `datadog.site` 하나, 설치·업그레이드 Job 동안만 agent에 내줌, conf.d는 관리하지 않음). API `/v1/rollouts`, `/v1/datadog`, dbactl `rollout`·`datadog`. 메타DB 0013(rollouts)·0014(global_secrets) |
| v0.5.23 | **서버 수정**([server-edit.md](server-edit.md)): 서버 한 대의 프로그램마다 설치·업그레이드·삭제·중지·시작을 골라 **change** 하나로 즉시 또는 그 서버의 유지관리 시간(기본 매일 03:00-06:00 KST, 서버마다 바꿈)에 실행한다. 단계는 정해진 순서로 하나씩, 앞 단계가 실패하면 나머지는 취소. 새 Job `tool_install`·`tool_remove`·`exporter_remove`·`service`·`engine_remove`(5.1), `exporter_install`이 mysqld_exporter·mongodb_exporter도 설치, `pkg_versions`가 여러 저장소를 한 번에. 의도한 중지는 인벤토리 `stopped`로 와서 문제·알림·http_sd에서 빠진다. API `/v1/changes`, `PUT /v1/agents/{host}/maintenance`, dbactl `change`·`agent maintenance`, 웹 서버 상세·수정·요약·진행 화면. 메타DB 0012 |
| v0.5.22 | **`tool_update` Job**(5.1): 엔진과 함께 설치한 도구(mysql-shell, mongodb-tools, mongosh)를 엔진 update 없이 올린다. 백업 도구는 D15 최소 버전 아래로 내려가지 않고, 인스턴스 잠금을 잡아 실행 중인 백업·복구와 겹치지 않는다. 인벤토리 `latest`에 도구도 포함, 웹 서버 화면에 "도구 업데이트" |
| v0.5.21 | **M7 웹 UI 구현**: 상세 설계는 [webui.md](webui.md), 운영 절차는 [operations.md 5장](operations.md#5-웹-ui). 웹 포트 예시는 8444(8443은 agent). 새 API `GET /v1/audit`(dbactl `audit list`)·`GET /v1/pitr`·`GET /v1/jobs/{id}?after=`. agent 인벤토리에 저장소 최신 빌드(`packages[].latest`, 6시간마다 조회) |
| v0.5.20 | **Q12 결정**(D22, 11.2): 로그는 마스킹 없이 AI에 넘기고, 모델은 외부 API로 시작해 자체 로컬 LLM으로 바꾼다. 첫 기능은 알림 시 관련 로그 요약. 미결정 항목 없음 |
| v0.5.19 | **미결정 항목 정리**(12): Q13 웹 UI는 controller 자체 계정(ID·비밀번호 + TOTP, D19, 3.3). Q10 큰 DB RTO는 실측 후 best effort 합의, 이중화는 서비스별 일정(8.1). Q5 `major_upgrade`는 엔진 패키지를 지우고 새 메이저를 설치(D20, 11.2). Q11 MSSQL만 `BACKUP DATABASE` 허용(D21, 7.9). Q7 DBA 개인 DB 계정은 관리하지 않음(7.1). Q12는 별도 로그 분석 시스템 + AI 분석으로 방향을 바꾸고 저장소는 ClickHouse로 정함. 마스킹·모델 위치·첫 활용 범위는 남음 |
| v0.5.18 | **로드맵 조정**(11): 웹 UI를 2차에서 1차 **M7**로 당김(D2, 3.3, 인증 방식은 Q13). 로그 수집(Q12)은 "추후"에서 **2차 로드맵**(11.2)으로 옮김. 2차 로드맵 표 신설. 웹 UI 스크린샷 테스트(3.3): 화면별·역할별 스크린샷과 갤러리 `index.html` |
| v0.5.17 | **M6 설정 이력 구현**(8.2): agent configwatch(`config_every`, 기본 5분), 변경 보고 outbox, Job 귀속(install·update·restore·restore_test가 끝날 때 한 번 더 확인), manifest `config_sha256`·`config_key`, controller 옵션 diff·감사 로그·Slack, history 400일 보존, `dbactl config history\|show\|diff`, 지표·`DBAConfigCheckStale` 알림. 파서는 공용 `internal/configfile`로 옮겼다 |
| v0.5.16 | **엔진 설정 파일 이력(계획, M6)**(8.2): agent가 `my.cnf`·`mongod.conf`를 5분마다 비교해 바뀌면 S3 `config/`에 사본을 남기고, 하루 1회 확인 기록을 남긴다. controller가 옵션 단위 diff를 Slack·감사 로그로 알린다. dbactl `config history|show|diff`. API(3.2), 지표·알림(9.2·9.3·9.6), 로드맵(11) |
| v0.5.15 | **다른 env 백업 복구 구현**(3.4·7.5): agent가 127.0.0.1에 S3 프록시를 띄우고, controller가 Job 진행 중에만 원본 호스트 경로의 목록과 객체별 presigned URL(1시간)을 준다. restore·restore_test 모두 다른 env 백업을 읽을 수 있다. 권한은 그대로(prod → 비prod는 admin, 비prod → prod 금지) |
| v0.5.14 | M5 운영 강화: **restore_test 구현**(8: 시험 서버에 최신 일관 백업을 복구·확인·시간 측정, 처음은 new-host·다음부터 restore_test가 넣은 데이터만 교체, 성공 시 `verified_at`), RTO 지표·알림(9.2·9.3), controller 기동 순서(키 백업 복원 전에는 새 CA를 만들지 않음)와 복원 파일 소유자(3.5.6), 장애 시 동작·키 복구 연습 절차(`docs/operations.md`) |
| v0.5.13 | M4 MongoDB 구현 반영: 계정·파일 경로(3.5.2), 복구 때 계정 처리(3.5.4, 임시 사용자), install·update(7.6·7.7), **oplog는 agent가 드라이버로 직접 읽어 `oplog/<replicaSetId>/<after>-<last>.bson.gz`로 올림**(7.8), 백업 조각 10GiB·sha256, PITR 조건, 보존 주기의 oplog 규칙(8), `dba_pitr_lag_seconds{engine}`(9.2) |
| v0.5.12 | M3 MySQL 구현 반영: 계정 파일 경로·socket을 rpmbuilder에 맞춤(3.5.2), 인스턴스는 인벤토리로 보고(4), install·update 절차(7.2·7.3), **binlog는 로컬 파일을 직접 올림**(7.4, `mysqlbinlog --stop-never` 대체), restore 구현 범위(7.5), 백업 정책과 agent 로컬 스케줄러(7.4.1), 보존 주기 삭제 규칙(8), 백업 지표·알림(9.2·9.3) |
| v0.5.11 | 모니터링 EC2(9.1~9.4): controller Prometheus 리스너(http_sd, `/metrics`, 토큰), agent 주소 기록, 알림 규칙·Alertmanager 라우팅·Grafana 대시보드(`deploy/monitoring/`), `dba_agent_info`에서 env·hostname 라벨 제거 |
| v0.5.10 | agent 인벤토리(3.2), exporter_install/update(5.1), agent `/metrics` 구현 범위(9.2) |
| v0.5.9 | agent 자체 업데이트(`agent_update`) 절차(6.6): transient unit에서 dnf 실행, 재시작 후 Job 이어받기 |
| v0.5.8 | DnfProvider 구현 세부(6.1): OS 저장소는 켜 두고 다른 DBA 저장소만 끔, 저장소 파일 검증, 조회 전용 reposdir. 백업 도구 호환표(6.3)를 rpmbuilder 실제 구성(`mysqlsh` 단일 저장소)에 맞춤. 6.4 저장소 ID 갱신 |
| v0.5.7 | 로그 수집 방식(Q12)을 추후 작업으로 등록 |
| v0.5.6 | controller·agent rpm 패키징(6.5)과 controller 배포 절차(`docs/deploy-controller.md`) |
| v0.5.5 | controller Slack 알림과 오프라인 agent 감지(9.6) |
| v0.5.4 | vault 구현 세부(3.5.6): key_id, 비밀 버전, rekey 중단 복구, 키 백업 형식과 복원 명령 |
| v0.5.3 | controller 예약(schedules) 구체화: env 단위 대상, max_parallel, 실패 시 중단, misfire, 실행 시 권한 재확인(5.3) |
| v0.5.2 | agent 인증서 자동 갱신 절차(3.1.1). 통신 장애 시 agent 동작(3.1.2) |
| v0.5.1 | `dbactl`은 관리 서버(controller EC2)에만 설치. 운영자 API는 네트워크에 열지 않고 로컬 unix socket으로만 제공(3.3) |
| v0.5 | **물리 백업과 EBS snapshot을 제거하고 논리 백업만 사용**: MySQL은 MySQL Shell(`util.dumpInstance`/`util.loadDump`), MongoDB는 mongodump/mongorestore. pxb 제거. RTO 목표 재조정(8.1). 환경 이름 규칙 `prod`/`stg`/`dev` 확정(3.6) |
| v0.4 | RPO/RTO 기본 목표. binlog·oplog 보관 기본 on. 백업 도구 호환 확인(D15). Datadog 중복 수집(9.5). KMS 없이 master key 운영(3.5.5). rpmbuilder `mongod.conf`에 replica set과 keyFile 기본 포함(7.6) |
| v0.3 | DB 접속을 계정·비밀번호 방식으로 통일(`/etc/dba-agent/secrets/<엔진>.cnf`). auth_socket 사용 안 함. agent ↔ controller는 mTLS 유지 |
| v0.2 | Secrets Manager 제거, controller 암호화 보관(escrow). Prometheus 직접 운영. controller와 메타DB를 EC2에 배치 |
| v0.1 | 최초 작성 |

---

## 1. 결정 사항

| ID | 결정 | 근거 |
|---|---|---|
| D1 | 언어는 **Go** (agent, controller, CLI 모두) | 단일 정적 바이너리, Windows 서비스 지원, 스트리밍 파이프라인 |
| D2 | 외부 관리 사이트가 없으므로 **dba-controller + dbactl CLI**를 만든다. 웹 UI는 1차 마지막 단계(M7)에 controller 위에 붙인다 | CLI로 먼저 기능을 완성하고, 웹 UI는 같은 운영자 API·권한 모델을 쓴다 |
| D3 | 패키지는 **rpmbuilder 규칙과 S3 레이아웃을 그대로** 따른다 | 별도 저장소 규약을 만들지 않음 |
| D4 | agent가 controller로 **나가는 연결만** 쓴다. REST + long-poll | 인바운드 포트는 exporter용뿐 |
| D5 | 반복 DB백업은 **agent가 직접 실행**한다(정책은 controller가 배포). 1회성 작업은 **controller가 예약** | controller 장애와 무관하게 DB백업 수행 |
| D6 | **DB백업과 DB복구는 논리 방식이 기본이다.** MySQL은 **MySQL Shell**(`util.dumpInstance` / `util.loadDump`), MongoDB는 **mongodump / mongorestore**. v0.5.28부터 MySQL 8.4는 서버별 선택으로 **물리 DB백업(Percona XtraBackup 8.4, 전체 + 증분)**도 쓸 수 있다([backup-redesign.md](backup-redesign.md) 4). Clone plugin, EBS snapshot은 쓰지 않는다. 예외: MSSQL(D21) | 엔진 제공 도구, 버전 의존성 최소화. 큰 DB의 RTO는 물리로 줄인다 |
| D7 | MongoDB는 **단일 멤버 replica set(rs0)**으로 설치 | `--oplog` 일관성, PITR, 이중화 확장 |
| D8 | **Secrets Manager는 쓰지 않는다.** agent는 **DB 계정과 비밀번호**로 접속하고, 비밀번호는 `/etc/dba-agent/secrets/<엔진>.cnf`(root 0600)에 둔다. auth_socket은 쓰지 않는다. 모든 비밀은 **controller에 암호화해 사본을 보관(escrow)**한다 | 엔진 공통 모델, 외부 비밀 저장소 의존 제거 |
| D9 | **DB백업 삭제 권한은 controller만** 갖는다. agent 역할에는 `s3:DeleteObject`가 없음 | agent가 탈취되어도 DB백업 보존 |
| D10 | 메트릭은 **Prometheus 직접 운영(EC2)** + exporter. **exporter 수명주기는 agent가 관리**한다. Datadog은 같은 지표를 별도로 수집 | |
| D11 | CPU는 x86_64만 | |
| D12 | MSSQL은 **Windows 전용** | SQL Server for Linux는 AL2023 미지원 |
| D13 | controller와 메타DB(MySQL 9.7)는 **EC2**에 둔다. 메타DB도 dba-agent가 관리한다(자체 적용) | |
| D14 | agent ↔ controller 인증은 **mTLS**(내부 CA)로 한다. 공유 keyfile 방식은 쓰지 않는다 | 서버별 차단, 탈취 범위 제한 |
| D15 | **설치된 DB백업 도구는 서버 버전을 따라간다.** DB백업 도구(mysqlsh, mongodb-tools)가 설치된 서버에서는 호환되는 도구가 저장소에 없으면 update, major_upgrade를 사전 확인 단계에서 거부하고, 낮은 도구는 함께 올린다. 엔진 설치는 도구를 설치하지 않는다(v0.5.27): 도구는 서버 수정에서 따로 설치하고, 도구가 없으면 DB백업·DB복구 Job과 자동 DB백업 켜기를 거부한다. 물리 DB백업은 서버 MySQL 메이저와 같은 XtraBackup(`percona-xtrabackup`, 저장소 `xtrabackup84`·`xtrabackup97`)이 있어야 한다(v0.5.28, v0.5.88). MySQL 메이저 업그레이드는 XtraBackup도 다음 메이저 저장소로 옮긴다 | DB백업 없는 운영 서버 방지 |
| D16 | RPO/RTO 기본 목표는 8.1의 표를 따른다 | |
| D17 | KMS를 쓰지 않는다. vault master key는 controller의 파일로 관리한다(3.5.5) | KMS 사용 불가 |
| D18 | 환경 이름은 **`prod` / `stg` / `dev`** 세 가지로 고정한다(3.6) | 경로, IAM, 라벨, 안전 규칙의 기준 |
| D19 | 웹 UI 인증은 **controller 자체 계정(ID·비밀번호 + TOTP)**으로 한다(3.3). 계정 ID는 운영자의 OS 사용자 이름과 같게 둔다 | 외부 인증 시스템 의존 없음. CLI와 웹의 감사 로그가 같은 사람으로 남음 |
| D20 | 메이저 업그레이드는 **엔진 패키지를 지우고 새 메이저를 설치**한다. rpm `%pre`의 메이저 차단은 건드리지 않는다(11.2) | 실수로 메이저를 넘는 `dnf update`는 계속 막힘 |
| D21 | **MSSQL만 예외로 `BACKUP DATABASE`(엔진 고유 형식)를 허용**한다(7.9) | MSSQL에는 실용적인 논리 DB백업 도구가 없음 |
| D22 | 로그는 **별도 로그 분석 시스템(ClickHouse)**에 모으고 AI로 분석한다(v0.5.67: dba-agent는 수집·저장까지, 분석은 따로 만들 시스템이 한다. [log-collection.md](log-collection.md) LA43). 로그는 **마스킹 없이** 넘긴다. 모델은 **외부 API로 시작**해 이후 **자체 로컬 LLM**으로 바꾼다. 첫 기능은 **알림이 왔을 때 관련 로그 요약**(11.2) | 집계·SQL 조회에 유리, 운영자 결정 |
| D23 | **진단 수집은 RainGauge를 흡수**해 agent·controller 기능으로 만든다. 수집은 agent 안의 Go 코드로 하고(mysql 클라이언트·pt-stalk 없음) 파일 형식은 pt-stalk와 같게, 저장은 controller 메타DB(상한 있음), 쿼리 원문은 가리지 않고 prod 상세를 operator 이상으로 제한한다([diag.md](diag.md)) | 인증·비밀·보존·알림 재사용, 클라이언트 버전 차이 회피 |
| D24 | 로그는 **dba-agent가 직접 읽어 ClickHouse에 넣는다**(D22의 "수집기 배포를 agent가 관리"를 바꿈). 로컬 파일은 그 서버의 agent가, S3·CloudWatch는 controller가 출처마다 정한 같은 env의 수집 담당 agent가 읽는다. 읽은 위치는 넣기가 성공한 뒤에만 옮긴다 | S3·CloudWatch까지 한 모델, 별도 패키지 없음, 읽기 IAM을 담당 서버에만. [log-collection.md](log-collection.md) |

---

## 2. 구성 요소

```
[dbactl] ─unix socket─▶ [dba-controller (EC2)] ◀─mTLS long-poll─ [dba-agent] ─▶ dnf (S3 저장소, VPC endpoint)
                          │  메타DB MySQL 9.7 (EC2)               │        ─▶ S3 DB백업 버킷 (Instance Role)
                          │  비밀 보관소 (암호화, 메타DB 안)        │        ─▶ 로컬 비밀 파일 (0600)
                          │  Slack 알림, 웹 UI(HTTPS)              │
                          └─ /sd (http_sd) ◀── [Prometheus·Alertmanager·Grafana (모니터링 EC2)]
                                                    └──────────▶ exporters, agent /metrics
```

| 구성 요소 | 역할 |
|---|---|
| dba-agent | systemd 서비스(Windows 서비스는 2차). 인벤토리, Job 실행, DB백업 스케줄러, binlog·oplog 수집, 파일백업(설정 파일 감시), 진단 수집, exporter·도구 관리, 로컬 비밀 관리, 자체 업데이트 |
| dba-controller | 운영자 API, 웹 UI, 예약(schedules)·변경(change)·롤아웃, Job 큐, DB백업·파일백업·진단 수집 기록, 보존 주기 계산과 삭제, 비밀 보관소, 내부 CA, http_sd, 알림 |
| dbactl | 운영자 CLI (`dbactl job create ...`, `dbactl backup list ...`, `dbactl secret get ...`) |

**저장소 하나에서 바이너리 셋을 따로 빌드하고 따로 배포한다.**

| 바이너리 | 배포 위치 | 패키지 |
|---|---|---|
| `dba-agent` | 모든 DB 서버, controller EC2, 모니터링 EC2 | `dba-agent1` rpm (Windows 배포는 2차) |
| `dba-controller` | controller EC2만 | `dba-controller1` rpm |
| `dbactl` | **관리 서버(controller EC2)에만** | `dba-controller1` rpm에 함께 포함(`/usr/local/bin/dbactl`). 운영자는 관리 서버에 SSH로 접속해서 쓴다 |

- 세 바이너리는 `internal/api`(DTO)만 공유한다.
- **agent 바이너리에는 controller 코드(CA, vault, 보존 주기 삭제)가 링크되지 않는다.** DB 서버가 탈취되어도 CA 키나 vault 로직이 노출되지 않고, 바이너리도 작게 유지된다.

### 2.1 controller 배포 (EC2)

| 항목 | 1차 구성 |
|---|---|
| 인스턴스 | AL2023 EC2 1대. `dba-controller` rpm + systemd. 환경마다 하나씩 두지 않고 **controller 1대가 prod/stg/dev를 모두 관리**한다(환경은 라벨로 구분) |
| 메타DB | 같은 EC2의 MySQL 9.7(`mysql97`). **이 서버에도 dba-agent를 설치**해서 install, update, DB백업을 똑같이 적용한다. 규모가 커지면 별도 EC2로 분리 |
| 접속 주소 | Route 53 private zone 레코드(예: `dba-controller.<내부도메인>`). mTLS는 controller가 직접 처리한다 |
| 보안 그룹 | 8443: agent 서브넷 대역. 9443(`/sd`): Prometheus EC2만. 웹 UI(예 8444, `web.listen`): 운영자 대역. 22(SSH): 운영자 대역. **운영자 API 포트는 열지 않는다**(3.3) |
| 고가용성 | 1차에는 단일 인스턴스. controller가 멈춰도 **agent의 반복 DB백업은 계속 돈다**(D5). 1회성 Job과 보존 주기 삭제만 지연된다. 여러 대 동시 운영(클러스터)은 추후 작업(11.3) |
| controller 자체 DB백업 | ① 메타DB: 일반 서버와 같은 mysqlsh 백업정책. ② **CA 개인키, vault master key, 메타DB 접속 파일은 메타DB백업과 따로** 보관한다(3.5.5) |
| 구축 절차 | `docs/deploy-controller.md` (설치, 메타DB 계정, 운영자 계정, 첫 기동, 키 DB백업, 재구축) |

---

## 3. 통신과 보안

### 3.1 agent 등록
1. 설치할 때 1회용 **bootstrap token**을 넣는다(`/etc/dba-agent/agent.yaml`). `dbactl agent token --host <hostname> --env <prod|stg|dev> [--ttl 24h]`(최대 168h)로 발급한다. **env는 token에 고정**되어 agent가 임의로 바꿀 수 없다.
2. agent가 키쌍을 만들고 `POST /v1/agents/enroll`로 CSR과 token을 보낸다.
3. controller가 내부 CA로 클라이언트 인증서를 발급한다(유효기간 90일, 자동 갱신). CN = agent_id, OU = env.
4. 이후 모든 요청은 mTLS로 보낸다. agent는 controller CA를 고정(pin)한다.

#### 3.1.1 인증서 자동 갱신
- agent는 1시간마다(`cert_renew_check`) 인증서를 확인하고, **남은 기간이 전체의 1/3 미만**이면 갱신한다. 90일 인증서는 30일 남았을 때 갱신하므로 controller가 몇 주 동안 멈춰도 견딘다.
- 갱신 순서:
  1. agent가 새 키를 만들어 `agent.key.next`로 저장한다.
  2. 기존 인증서로 `POST /v1/agents/{id}/cert/renew`에 CSR을 보낸다. env는 요청이 아니라 controller의 agent 기록에서 가져온다.
  3. controller는 새 serial을 `pending_serial`로만 기록한다. **기존 인증서는 계속 유효하다.**
  4. agent는 받은 인증서가 고정한 CA로 발급됐는지, 새 키와 짝인지 확인하고 `agent.crt.next`로 저장한 뒤 key, cert 순서로 교체한다.
  5. agent가 새 인증서로 처음 요청하면 controller가 그것을 현재 serial로 올리고(`cert.promote` 감사 로그), 그때부터 기존 인증서는 거부된다.
- 응답이 중간에 사라지거나 agent가 어느 단계에서 죽어도 쓸 수 있는 인증서가 하나는 남는다. 시작할 때 남은 `.next` 파일을 보고 갱신을 마무리하거나 버린다.
- 갱신이 계속 실패해 남은 기간이 7일 미만이면 매번 ERROR 로그를 남긴다. **만료되면 새 bootstrap token으로 다시 등록해야 한다.** `dbactl agent list`의 `CERT EXPIRES`로 확인한다.

#### 3.1.2 통신 장애 시 agent 동작
- controller에 닿지 않으면 agent는 **프로세스 안에서** 재시도한다. 재시도 간격은 지수 증가 + jitter(등록 5초~5분, Job 조회 1초~1분)라서 DB복구 순간 agent들이 한꺼번에 몰리지 않는다.
- TCP 연결과 TLS handshake는 각각 10초 안에 실패로 처리한다.
- 로그: 장애 시작 1줄, 계속되면 10분마다 요약 1줄, DB복구 시 1줄.
- 사람이 고쳐야 하는 실패(설정 오류, 비어 있거나 이미 쓴 token, 폐기된 인증서, CA 지문 불일치)는 **종료 코드 78**로 끝낸다. systemd unit은 `RestartPreventExitStatus=78`로 이를 재시작하지 않는다.
- 측정(2026-12-08, controller 중지·연결 거부·네트워크 차단 각 240초): CPU 합계 10~30ms, RSS 증가 2MB 이내, 스레드·fd 증가 없음.

### 3.2 agent → controller API (v1)

| 메서드 | 경로 | 용도 |
|---|---|---|
| POST | `/v1/agents/enroll` | 등록, 인증서 발급 |
| POST | `/v1/agents/{id}/heartbeat` | 30초 주기. 인벤토리 요약, 실행 중인 Job |
| PUT | `/v1/agents/{id}/inventory` | 시작할 때, Job이 끝날 때, `inventory_interval`(기본 5분)마다 수집해서 바뀌었으면 보낸다(바뀌지 않아도 1시간마다). OS, 커널, 추적 패키지의 EVR(`catalog.TrackedPackages`), 엔진 인스턴스, exporter(포트, 버전, active/enabled), 의도한 중지(`stopped`), 저장소 최신 빌드·버전 목록, 설치되지 않은 도구·exporter(`available`), DB복구가 옮겨 둔 과거 데이터 디렉터리(`old_dirs`), 파일백업 후보 파일(`conf_files`), `/metrics` 포트. `dbactl agent get <host>`로 본다 |
| GET | `/v1/agents/{id}/jobs/next?wait=30s` | long-poll로 다음 Job 받기 |
| POST | `/v1/jobs/{job_id}/events` | 상태 전이, 진행률, 로그 조각 |
| GET | `/v1/compat` | DB백업 도구 호환표(6.3) |
| GET | `/v1/agents/{id}/backup-policy?engine=` | 그 서버·엔진의 DB백업 설정(7.4.1). 1분마다 받는다 |
| GET | `/v1/agents/{id}/conf-policy` | 파일백업 정책(8.2). 1분마다 받는다 |
| GET | `/v1/agents/{id}/diag-policy?engine=` | 진단 수집 정책 (8.3) |
| POST | `/v1/agents/{id}/backups` | DB백업 기록 보고(manifest). outbox로 보낸다. binlog·oplog 조각은 따로 보고하지 않는다(버킷 목록이 기준, 4) |
| POST | `/v1/agents/{id}/config-changes` | 파일백업 사본 보고 (8.2). outbox로 보낸다. 같은 사본(new_key)은 한 번만 알린다 |
| POST | `/v1/agents/{id}/diag-captures` | 진단 수집 보고와 묶음(tar.gz) (8.3). outbox로 보낸다. 같은 id는 한 번만 받는다 |
| GET | `/v1/agents/{id}/jobs/{job_id}/source/objects`, `.../source/url` | 다른 env DB백업 읽기(3.4) |
| GET | `/v1/agents/{id}/jobs/{job_id}/datadog` | datadog-agent 설치·업그레이드 Job 동안만 API 키 받기([package-view.md](package-view.md) 2.2) |
| PUT | `/v1/agents/{id}/secrets/{name}` | 로컬에서 만든 비밀의 사본 보관(escrow) |
| GET | `/v1/agents/{id}/secrets/{name}` | 비밀 받기. **그 agent 소유 비밀만** |
| POST | `/v1/agents/{id}/cert/renew` | 인증서 갱신 |

### 3.3 운영자 API (dbactl)
- **dbactl은 관리 서버에만 있다.** 운영자 API는 TCP 포트로 열지 않고 **로컬 unix socket** `/run/dba-controller/api.sock`으로만 제공한다.
  - socket 권한: `root:dba-operators 0660`. `dba-operators` 그룹에 속한 OS 사용자만 dbactl을 쓸 수 있다.
- **인증은 OS 사용자로 한다.** controller가 socket의 peer credential(`SO_PEERCRED`)로 호출한 OS 사용자를 확인하고, 그 사용자에게 매핑된 역할로 권한을 판단한다. API 토큰을 발급하거나 보관할 필요가 없다.
  - 전제 조건: **운영자마다 관리 서버에 개인 OS 계정**이 있어야 한다. `ec2-user` 같은 공용 계정은 쓰지 않는다. 그래야 감사 로그에 실제 사람 이름이 남는다.
  - sudo로 root가 되어 실행하면 `SUDO_USER`가 아니라 root로 인식된다. root는 역할 매핑이 없으면 거부한다.
- 역할은 `viewer`, `operator`, `admin`. 역할은 **환경별로** 줄 수 있다(예: dev는 operator, prod는 viewer). `user_roles`의 `user`는 OS 사용자 이름이다(`dbactl role set <os-user> <env> <role>`).
- 웹 UI(M7)는 별도 HTTPS 리스너(`web.listen`)와 **controller 자체 계정**(D19)으로 연다. unix socket 경로는 그대로 둔다. 상세는 [webui.md](webui.md)(인증 4장, 권한 5장, 화면 6장, 시험 11장).
  - 계정 ID는 운영자의 OS 사용자 이름과 같다. 그래서 `user_roles`를 dbactl과 함께 쓰고 감사 로그에 같은 사람으로 남는다. 계정은 admin이 `dbactl web user add|reset|disable|enable`로 관리한다.
  - 비밀번호(argon2id) + **TOTP 필수**(비밀은 vault master key로 암호화). 세션 최대 12시간.
  - 권한과 위험 작업 확인(`confirm=<hostname>`)은 dbactl과 같다(3.6). `secret get`은 웹에서 제공하지 않는다.
  - 화면 스크린샷 시험: `go test ./test/e2e/ -run Screenshots`가 headless Chrome(chromedp)으로 화면마다 역할·테마별로 찍어 `test/e2e/out/screenshots/`(갤러리 `index.html`)에 둔다. 픽셀 비교는 하지 않는다.
- 위험 작업은 `confirm=<hostname>`이 필요하고 감사 로그에 남긴다. 위험 작업의 범위는 3.6을 따른다.
- `dbactl secret get`은 `admin`만 쓸 수 있고 매번 감사 로그와 Slack 알림을 남긴다.

### 3.4 IAM (agent Instance Role)
- 저장소 버킷: VPC endpoint 조건이 걸린 버킷 정책으로 읽기 허용 (rpmbuilder 방식 a).
- DB백업 버킷: `s3:PutObject`, `s3:GetObject`, `s3:ListBucket`, `s3:AbortMultipartUpload`. **Delete는 없음.**
  - 경로는 `backups/${aws:PrincipalTag/env}/*`로 제한한다. **EC2 태그 `env`**(3.6)를 Instance Role 세션 태그로 쓴다.
  - DB복구는 다른 환경의 DB백업을 읽어야 할 수 있다(예: prod DB백업 → stg DB복구). 이때는 controller가 **해당 Job 동안만 쓸 수 있는 presigned URL**을 발급한다. agent 역할 자체에는 다른 환경 경로 권한을 주지 않는다.
  - 구현 (v0.5.15): controller가 agent API `GET /v1/agents/{id}/jobs/{job_id}/source/objects?prefix=&after=`(목록, 1000개씩)와 `.../source/url?key=`(GET presigned URL, 1시간)를 준다. **그 agent의 restore·restore_test Job이 ACCEPTED~POSTCHECK일 때만**, 원본 경로 `backups/<원본 env>/<원본 호스트>/<엔진>/` 아래만 허용한다. Job마다 처음 한 번 `source.grant`를 감사 로그에 남긴다.
  - agent는 127.0.0.1의 임의 포트에 읽기 전용 S3 프록시(GET·HEAD·ListObjects v1/v2)를 띄운다. Job마다 임의 access key를 발급해 그 Job의 요청만 받고, 객체를 열 때마다 새 URL을 받는다. 그래서 하루 걸리는 DB복구도 만료된 URL을 쥐지 않는다. mysqlsh는 `s3EndpointOverride`와 환경변수 키로, agent의 S3 클라이언트는 같은 키로 프록시를 쓴다.
- controller EC2 역할: DB백업 버킷 `s3:DeleteObject` + `s3:ListBucket`(보존 주기), `s3:GetObject`(manifest 확인, presigned URL 발급).
- **AWS 자격증명은 Instance Role만 쓴다.** 정적 access key는 어디에도 두지 않는다(7.9 참고).
- mysqlsh는 **Instance Role 자격증명(IMDSv2)**으로 S3에 직접 쓴다(7.4, 로컬 staging 없음).
- 이름 붙인 S3 저장소(`storages`, [backup-redesign.md](backup-redesign.md) 8.2)도 같은 Instance Role로 접근한다. 서버마다 쓰기·읽기 확인은 `storage_check` Job(`dbactl storage check`)으로 한다.

### 3.5 비밀 관리 (Secrets Manager 대체)

#### 3.5.1 원칙
1. **agent는 DB 계정과 비밀번호로 접속한다.** MySQL, MongoDB, (2차) MSSQL, PostgreSQL이 모두 같은 모델을 쓴다. auth_socket이나 OS 인증은 쓰지 않는다. 예외: PostgreSQL의 역할 만들기, physical 복구 뒤와 비밀번호 교체 때의 `ALTER ROLE`은 peer 인증(`runuser -u postgres`)으로 한다([postgresql.md](postgresql.md) PG2).
2. **비밀번호는 agent가 서버에서 만든다.** 32자 이상의 무작위 값이며, 엔진이 허용하는 문자만 쓴다.
3. **escrow를 먼저 하고, 그다음 DB에 반영한다.** 순서는 생성 → escrow 업로드(성공 확인) → DB에 반영(`CREATE/ALTER USER`) → 로컬 파일 기록이다. escrow에 실패하면 DB에 반영하지 않는다. escrow는 버전을 관리하므로 중간에 실패해도 이전 값으로 돌아갈 수 있다.
4. **비밀은 로그, Job 결과, 프로세스 인자(`ps`에 보임)에 절대 남기지 않는다.** 엔진 도구에는 설정 파일(`--defaults-extra-file`, `--config`)이나 환경 파일로 넘긴다.

#### 3.5.2 계정과 보관 위치

| 엔진 | 계정 | 쓰는 곳 | 로컬 보관 | escrow |
|---|---|---|---|---|
| MySQL | `dba_agent@localhost` | agent, mysqlsh, mysqlbinlog | `/etc/dba-agent/secrets/mysql.cnf` (root 0600) | ✅ |
| MySQL | `exporter@localhost` | mysqld_exporter | `/etc/mysqld-exporter/my.cnf` (root:mysqld_exporter 0640, rpmbuilder 패키지 파일을 agent가 덮어씀) | ✅ |
| MySQL | `datadog@localhost` | Datadog agent | `/etc/datadog-agent/conf.d/mysql.d/conf.yaml` (dd-agent 0640) | 미구현: install이 만들지 않는다. datadog-agent의 `conf.d`는 관리하지 않는다([package-view.md](package-view.md) 2.2) |
| MySQL | `root@localhost` | **agent는 쓰지 않음**. 사람이 비상시에만 사용 | **저장하지 않음** | ✅ (`dbactl secret get`으로만 조회) |
| MongoDB | `dba_admin` (`root` 역할) | agent | `/etc/dba-agent/secrets/mongodb.conf` (root 0600) | ✅ |
| MongoDB | `dba_backup` (`backup`, `restore`, `dba_oplog_replay`) | mongodump, mongorestore | 같은 파일의 `[backup]` 섹션 | ✅ |
| MongoDB | `dba_exporter` (`clusterMonitor`, `read@local`) | mongodb_exporter | `/etc/mongodb-exporter/mongodb-exporter.env`의 `MONGODB_URI` (root:mongodb_exporter 0640, rpmbuilder 패키지 파일을 agent가 고침) | ✅ |
| MongoDB | `datadog` | Datadog agent | `/etc/datadog-agent/conf.d/mongo.d/conf.yaml` (dd-agent 0640) | 미구현: MySQL `datadog`과 같다 |
| MongoDB | keyFile (`rs0` 내부 인증) | mongod | `/etc/mongodb/keyfile` (mongodb:mongodb 0400. 패키지 `%post`가 만든 값을 agent가 그대로 escrow) | ✅ `mongodb.keyfile` (멤버를 추가할 때 같은 파일 필요) |
| MSSQL (2차) | `dba_agent` SQL 로그인 (**혼합 인증 모드** 필요) | agent, sqlcmd | `C:\ProgramData\dba-agent\secrets\mssql.cnf` (ACL: SYSTEM, Administrators) | ✅ |
| MSSQL (2차) | `dba_exporter` SQL 로그인 (`VIEW SERVER STATE`, `VIEW ANY DEFINITION`, `CONNECT ANY DATABASE`) | sql_exporter | `C:\ProgramData\DBA\sql_exporter\sql_exporter.yml`의 `data_source_name` (ACL: SYSTEM, Administrators) | ✅ `mssql.dba_exporter` |
| controller 메타DB | `dba_controller` | dba-controller | `/etc/dba-controller/secrets/mysql.cnf` (dba-controller 0600) | ✗ (자기 자신이라 escrow 불가). master key와 함께 별도 보관(3.5.5) |

**`/etc/dba-agent/secrets/mysql.cnf` 형식** (MySQL 클라이언트 옵션 파일 그대로)

```ini
[client]
user=dba_agent
password=<무작위 32자 이상>
socket=/tmp/mysql.sock
```

- mysql 클라이언트(PITR 적용 등)에는 `--defaults-extra-file=/etc/dba-agent/secrets/mysql.cnf`로 넘긴다. 이 옵션은 **반드시 첫 번째 인자**여야 한다. 다른 계정(설치 직후 root 임시 비밀번호 등)은 0600 임시 옵션 파일로 넘기고 바로 지운다.
- mysqlsh에는 agent가 이 파일의 비밀번호를 **stdin으로** 넘긴다(`--passwords-from-stdin`). 명령줄에는 비밀번호가 나타나지 않는다.
- agent(Go)는 같은 파일을 읽어서 go-sql-driver DSN을 만든다.

**`/etc/dba-agent/secrets/mongodb.conf`**: `[admin]`, `[backup]` 섹션에 user와 password를 둔다. mongodump와 mongorestore를 실행할 때 agent가 이 값으로 0600 임시 YAML(`password: ...`)을 만들어 `--config`로 넘기고, 끝나면 지운다.

- 같은 서버에 키를 두고 로컬 파일을 암호화해도 보호 효과가 없다. 그래서 **파일 권한으로 보호**하고, 디스크 수준은 EBS 암호화에 맡긴다.

#### 3.5.3 비밀번호를 잃었을 때
1. **1순위, escrow에서 복원**: admin이 `dbactl secret get <host> <name>`으로 값을 읽어 로컬 파일(3.5.2)을 수동으로 다시 쓴다. DB는 재시작하지 않는다. agent가 escrow 값으로 파일을 다시 만드는 `secret_restore` Job(`dbactl secret restore`, v0.5.73)도 있다.
2. **escrow도 없을 때 (최후 수단, 서비스 중단)**: `credential_reset` Job(v0.5.73, [credential-reset.md](credential-reset.md) 3). 모든 env의 admin과 `confirm`.
   - MySQL: 임시 유닛에서 `--skip-grant-tables --skip-networking`으로 띄움 → 비밀번호 재설정 → 서버 유닛 다시 시작.
   - MongoDB: 임시 유닛에서 standalone(인증·복제 없음, 127.0.0.1, 임시 포트)으로 띄움 → 재설정 → 서버 유닛 다시 시작.
   - PostgreSQL: 재시작 없이 peer 인증으로. MSSQL은 runbook(단일 사용자 모드).

#### 3.5.4 DB복구와 계정
- **MySQL**: DB복구할 때 `util.loadDump`의 `loadUsers: true`와 `excludeUsers`로 **agent가 관리하는 계정**(`root`, `dba_agent`, `exporter`, `datadog`)은 덤프에서 가져오지 않는다. 대상 서버의 계정과 비밀번호를 그대로 유지하므로 **원본 서버의 비밀을 받을 필요가 없다.** 애플리케이션 계정은 덤프에서 그대로 온다.
- **MongoDB**: 덤프의 `admin.system.users`에 agent 계정이 들어 있다. mongorestore로 이 계정만 빼는 방법이 MySQL처럼 간단하지 않다.
  - (M4 구현) 원본 비밀을 받지 않는다. DB복구 Job이 덤프에 없는 **임시 사용자**(`dba_restore_<6자>`, `root`+`dba_oplog_replay`)를 만들어 mongorestore를 실행한다. `--drop` 없이 적재하므로 덤프의 사용자는 같은 이름만 덮어쓰고 임시 사용자는 남는다. 적재와 oplog 적용이 끝나면 임시 사용자로 agent 계정(`dba_admin`, `dba_backup`, `dba_exporter`)의 비밀번호와 역할을 **대상 서버의 escrow 값**으로 되돌리고, 임시 사용자를 지운다.
  - 그래서 다른 서버의 DB백업으로 만든 서버도 원본의 agent 비밀번호를 갖지 않는다. 애플리케이션 계정은 덤프에서 그대로 온다.

#### 3.5.5 controller 보관소 (escrow)
- **저장**: 메타DB `secrets` 테이블에 둔다. 값은 **AES-256-GCM**으로 암호화하고, 비밀마다 data key를 따로 쓴다(envelope 방식). data key는 master key로 감싼다.
- **master key**:
  - controller EC2의 `/etc/dba-controller/keys/master.key` (dba-controller:dba-controller 0400, 256bit 무작위. `keys/`는 0700이며 systemd `ProtectSystem=strict`에서 유일하게 쓰기 가능한 /etc 경로). EBS 암호화 볼륨에 둔다. KMS는 쓰지 않는다(D17).
  - controller는 기동할 때 파일에서 master key를 읽는다(자동 unseal). 사람이 개입하지 않아도 재시작할 수 있게 하기 위해서다.
  - `sealed` 모드(v0.5.73, [credential-reset.md](credential-reset.md) 4): 파일 대신 운영자가 passphrase를 넣어야 열리게 하는 선택 기능(`dbactl vault seal`·`unseal`).
  - controller가 멈춰도 **agent의 반복 DB백업은 영향이 없다.** 비밀번호가 이미 로컬 파일에 있기 때문이다.
  - master key 교체: `dbactl vault rekey`. 모든 data key를 새 master key로 다시 감싼다.
- **보관 이중화**: 메타DB백업만으로는 복호화할 수 없다(의도된 동작). master key, CA 개인키, 메타DB 접속 파일은 **별도 보관**한다.
  - `dbactl vault export`로 세 파일을 묶고, 오프라인 보관용 passphrase로 암호화한다(age/scrypt).
  - 암호화한 파일은 접근이 제한된 별도 S3 prefix(`s3://<backup-bucket>/controller-keys/`, Object Lock)에 올린다.
  - passphrase는 사람 2명이 나눠 보관한다.
  - master key를 잃으면 **모든 escrow를 복호화할 수 없다.** M5에서 DB복구 연습을 필수로 한다.
- **접근 제어**:

  | 누가 | 무엇을 |
  |---|---|
  | agent | 자기 비밀만 읽고 쓸 수 있다. 다른 서버의 비밀은 받지 않는다(DB복구는 3.5.4처럼 원본 비밀 없이 한다) |
  | agent (datadog-agent 설치·업그레이드 Job) | 전역 비밀 Datadog API 키(`global_secrets`)를 그 Job 동안만 받는다 |
  | 운영자 | `dbactl secret get`(admin)으로만 읽을 수 있다. 감사 로그와 Slack 알림 |

- **교체**: `credential_rotate` Job(v0.5.71, [credential-rotate.md](credential-rotate.md)). 새 비밀번호 생성 → escrow → DB 반영 → 로컬 파일 갱신 → exporter 재시작 → 확인 순서다. Datadog 계정은 사람이 관리하므로 대상이 아니다.

#### 3.5.6 vault 구현 (M1)
- **봉인**: 비밀 버전마다 무작위 data key로 값을 AES-256-GCM 암호화하고, data key는 master key로 AES-256-GCM 감싼다. 두 암호문 모두 AAD로 `agent_id, name, version`을 묶어서, 행을 다른 비밀 자리에 옮겨 넣어도 복호화되지 않는다.
- **key_id**: 비밀마다 어떤 master key로 감쌌는지(`sha256` 앞 8바이트) 기록한다. controller는 기동할 때 저장된 key_id와 master key가 다르면 **시작하지 않는다.** master key 파일이 없고 비밀도 없으면 새로 만들고, 비밀이 있는데 파일이 없으면 시작하지 않는다(키 DB백업에서 복원해야 함).
- **버전**: 같은 이름으로 다시 쓰면 버전이 1, 2, …로 늘어나고 이전 버전도 남는다. 기본 조회는 최신 버전이다.
- **이름 규칙**: `<엔진>.<계정>` 형식(예: `mysql.dba_agent`, `mysql.root`, `mongodb.keyfile`). 값은 최대 64KiB.
- **API**: agent는 `PUT/GET /v1/agents/{id}/secrets/{name}`로 자기 비밀만 쓰고 읽는다. 운영자는 `dbactl secret list`(값 없이 이름과 버전), `dbactl secret get <host> <name>`(해당 env admin, 감사 로그)을 쓴다.
- **rekey** (`dbactl vault rekey`, 모든 env admin): 새 key를 `master.key.new`로 쓰고 → 모든 data key를 한 트랜잭션으로 다시 감싸고 → 파일을 교체한다. 중간에 죽으면 다음 기동 때 저장된 key_id를 보고 `.new`를 채택하거나 버린다. rekey 후에는 키 DB백업을 새로 해야 한다.
- **키 DB백업** (`dbactl vault export --out <file>`, 모든 env admin): master key, CA 인증서와 개인키, 메타DB 접속 파일을 age(scrypt) passphrase로 암호화한 ASCII 파일을 만든다. passphrase는 16자 이상이다. 복원은 새 controller에서 `dba-controller -restore-keys <file> [-restore-root /] [-force]`.
- **복원과 기동 순서** (M5): 복원한 파일은 들어간 디렉터리의 소유자를 따른다(rpm이 만든 `keys/`, `secrets/`, state 디렉터리는 dba-controller). controller는 메타DB와 vault를 먼저 열고 CA를 나중에 읽는다. 그래서 키 DB백업을 복원하기 전에 기동하면 아무것도 만들지 않고 멈춘다. 등록된 agent가 있는데 CA 파일이 없으면 **새 CA를 만들지 않고 거부한다.** 연습 절차는 `docs/operations.md` 3절이다.
- `sealed` 모드는 v0.5.73에 구현했다. 다른 서버의 비밀을 Job에 임시로 허가하는 기능(`secret_grants`)은 DB복구가 원본 비밀 없이 되므로(3.5.4) 만들지 않았다. 이중화의 멤버 추가 때 다시 본다.

### 3.6 환경 이름 규칙 (`prod` / `stg` / `dev`)

| 적용 위치 | 규칙 |
|---|---|
| 값 | `prod`, `stg`, `dev` 세 가지만 허용한다. 소문자 고정 |
| EC2 태그 | `env=<값>`. IAM 조건(`aws:PrincipalTag/env`)의 기준이다 |
| agent 등록 | bootstrap token에 env를 고정한다. 인증서 OU에도 같은 값이 들어간다. agent.yaml에 적힌 값이 다르면 등록을 거부한다 |
| S3 경로 | `backups/<env>/<hostname>/...` |
| Prometheus 라벨 | `env`. 알림 규칙도 env로 나눈다(prod는 즉시, dev는 근무 시간에만) |
| Slack 채널 | 환경별로 나눌 수 있다(예: `#dba-alert-prod`, `#dba-alert-dev`) |

**환경별 안전 규칙** (controller가 강제)

| 작업 | dev | stg | prod |
|---|---|---|---|
| install / minor update, 도구·exporter·agent 변경, 서비스 중지·시작 | operator | operator | operator + `confirm` |
| restore `in-place` | operator + `confirm` | operator + `confirm` | **admin** + `confirm` |
| major_upgrade, mongodb_fcv | operator + `confirm` | operator + `confirm` | **admin** + `confirm` |
| engine_remove | admin + `confirm` | admin + `confirm` | admin + `confirm` |
| 다른 환경으로 DB복구 | prod → stg/dev DB복구는 **admin만**, 마스킹 규칙 묶음(`mask_set`) 또는 `no_mask` 필수(v0.5.77, [masking.md](masking.md)). 감사 로그 + Slack | | |
| 금지 | **dev/stg DB백업을 prod로 DB복구하는 것은 금지** | | |

- 규칙은 `internal/controller/policy`(`ForJob`)에 있고, 웹·dbactl·예약·change가 모두 같은 규칙을 거친다. 유지관리 시간은 강제하지 않고 change에서 고른다([server-edit.md](server-edit.md) 4.2).
- **update 롤아웃 순서**: 롤아웃은 env 순서 dev → stg → prod로 진행한다([package-view.md](package-view.md) 6). 자동 마이너 업그레이드는 dev → stg(3일) → prod(6일)이다([server-maintenance.md](server-maintenance.md) 7).

---

## 4. 데이터 모델 (controller 메타DB)

모든 테이블과 컬럼에 한국어 comment가 있다(`0023_comments.sql`). 새 테이블·컬럼을 더하는 마이그레이션은 comment도 함께 적는다(`internal/controller/store` `TestMySQLComments`가 빈 comment를 잡는다). 메타DB를 직접 볼 때는 `information_schema.columns.column_comment`나 `SHOW FULL COLUMNS FROM <테이블>`을 쓴다.

```
-- 0001~0025 마이그레이션 기준. 컬럼 일부는 줄였다. 정확한 정의는 SHOW CREATE TABLE.
schema_migrations(version, name, applied_at)                                    -- 적용한 마이그레이션

-- agent·인증
agents(id, hostname UNIQUE, env[prod|stg|dev], os, arch, agent_version, cert_serial, cert_not_after,
       pending_serial, pending_not_after, enrolled_at, last_seen, offline_since,
       inventory JSON, inventory_at, address, maint_window, auto_upgrade)    -- 인벤토리(3.2)는 JSON 한 칸. 엔진 인스턴스 표는 따로 없다
enroll_tokens(hash, hostname, env, created_by, created_at, expires_at, used_at)  -- 3.1
secrets(id, agent_id, name, version, key_id, wrapped_dek, ciphertext, created_by, created_at)  -- 3.5.5, UNIQUE(agent_id, name, version)
global_secrets(id, name, version, key_id, wrapped_dek, ciphertext, created_by, created_at)     -- Datadog API 키 등, 서버에 속하지 않는 비밀
user_roles(user /* 관리 서버 OS 사용자 이름 */, env, role[viewer|operator|admin])   -- PK(user, env)
web_users(user, password_hash, must_change_password, totp_key_id, totp_wrapped, totp_cipher, totp_last_step,
          failed_count, locked_until, disabled, created_by, created_at, updated_at, last_login_at)  -- webui.md 4
web_sessions(id_hash, user, stage, csrf, created_at, last_seen, expires_at, ip, user_agent)
audit_log(id, ts, actor, action, target, env, params JSON)
alert_log(id, created_at, env /* 빈 값 = 전역 */, severity, text, status[queued|sent|failed|dropped|no_channel|off],
          channel, attempts, error, done_at)                                     -- controller 알림 이력, 9.6. 90일 보관

-- Job·예약·변경
jobs(id, type, agent_id, hostname, env, params JSON, state, message, result JSON, created_by, created_at,
     not_before, not_after, started_at, finished_at, schedule_id, run_id, change_id, step)
job_events(id, job_id, ts, state, message, progress, result JSON)
schedules(id, name UNIQUE, kind[cron|once], cron_expr, run_at, tz, job_type, params JSON, target JSON{env, hosts[]}, env,
          max_parallel, window_ns, halt_on_failure, misfire[skip|run_once], enabled, created_by, created_at, next_run_at, last_run_at)
schedule_runs(id, schedule_id, run_at, fired_at, status[started|skipped|denied|halted], message,
              max_parallel, halt_on_failure, jobs)                                -- UNIQUE(schedule_id, run_at)
changes(id, agent_id, hostname, env, created_by, created_at, start_mode, not_before, not_after, state, message,
        finished_at, items JSON, steps JSON, rollout_id)                          -- server-edit.md 7
rollouts(id, program, action, version, repo, start_mode, max_parallel, continue_on_failure, no_env_order,
         state, message, created_by, created_at, finished_at, excluded JSON)      -- package-view.md 6

-- 패키지
pkg_compat(server_package, series, tool_repo, tool_package, min_tool_version, note, updated_by, updated_at)  -- D15, 6.3
package_recommend(program, repo, version, set_by, set_at, halted_at, halt_reason)  -- 권장 버전, server-maintenance.md 6
env_auto_upgrade(env, enabled, updated_by, updated_at)                            -- server-maintenance.md 7

-- DB백업
backup_policies(env, hostname, engine, enabled, cron_expr, tz, threads, keep_daily, keep_weekly, keep_monthly,
                binlog_days, method[logical|physical], mode[full|incremental], pitr_enabled, location[s3|local|both],
                storage, local_path, local_keep, local_max_gb, incr_cron, incr_max, updated_by, updated_at)
                -- PK(env, hostname, engine). 서버마다 한 행, 행이 없으면 내장 기본값(꺼짐, 7.4.1)
backups(id, agent_id, hostname, env, engine, kind[auto|manual], status[ok|failed|deleted], message, job_id /* ''=정책 */,
        note, created_by, deleted_by, manifest JSON /* copies: 위치별 사본 */, started_at, verified_at, deleted_at, recorded_at)
-- binlog·oplog 조각 목록은 두지 않는다. 버킷의 binlog/<server_uuid>/, oplog/<replicaSetId>/ 목록이 기준이다(7.4, 7.8)
storages(name, bucket, region, endpoint, prefix, sse, kms_key, note, updated_by, updated_at)  -- 이름 붙인 S3 저장소
storage_usage(day, target, hostname, engine, env, backups, bytes)                 -- 보존 작업이 하루 한 번 기록

-- 파일백업 (8.2)
conf_policies(hostname, env, enabled, interval_min, keep_days, keep_min, notify, off_packages, extra_paths, extra_keys,
              file_rules, location, storage, local_path, local_keep, local_max_mb, updated_by, updated_at)
conf_copies(object_key, env, hostname, engine, package, path, kind, set_id, change_kind, job_id, sha256, detected_at,
            deleted_at, location, storage, local_path, bytes, local_copy)          -- 사본마다 한 행
conf_sets(id, env, hostname, note, job_id, created_by, created_at, deleted_by, deleted_at)  -- 수동 파일백업 묶음

-- 진단 수집 (8.3). v0.5.68(D6): diag_captures·diag_blobs는 ClickHouse로 옮기며 지운다(diag.md 6장)
diag_policies(env, hostname, engine, enabled, interval_sec, run_time_sec, cooldown_sec, max_per_hour, keep_days,
              notify, triggers JSON, options JSON, updated_by, updated_at)            -- PK(env, hostname, engine)
diag_captures(id, agent_id, hostname, env, engine, trigger_name, trigger_values JSON, job_id, status[ok|failed|deleted],
              message, size, sha256, files JSON, dropped JSON, errors JSON, stopped, note,
              started_at, finished_at, recorded_at, deleted_at)
diag_blobs(capture_id, data LONGBLOB)                                               -- 수집 묶음(tar.gz)
```

- 엔진 인스턴스의 복제 상태는 `replication`(역할·source·지연·멤버, v0.5.76, [ha.md](ha.md) 3장)이다. 여러 서버를 묶는 `cluster_id`는 아직 없다(ha.md 2단계).
- 처음 설계의 `instances` 표, `secret_grants` 표, `jobs.idempotency_key`는 만들지 않았다.

---

## 5. Job 모델

### 5.1 Job 타입

| 타입 | 1차 | 설명 |
|---|---|---|
| `install` | ✅ | 엔진 설치 + 초기화 + 계정 + exporter |
| `update` | ✅ | 같은 메이저 안의 버전 변경 (NEVRA 고정) |
| `backup` | ✅ | 수동 DB백업(메모 필수, 보존 없음). 자동 DB백업과 같은 절차이며 자동 DB백업은 Job 없이 agent가 돌린다(D5, [backup-redesign.md](backup-redesign.md) 3) |
| `restore` | ✅ | `new-host` / `in-place` / `partial`(논리만), 선택적으로 PITR. 물리 DB백업은 사슬을 풀어 복구한다 |
| `restore_test` | ✅ | 테스트 서버에 DB복구한 뒤 검증하고 RTO 측정 |
| `exporter_install` / `exporter_update` | ✅ | params `{"exporter":"node_exporter", "version", "repo", "allow_downgrade"}`. 저장소(`node-exporter1` 등)에서 NEVRA 고정 설치 → `systemctl enable --now` → `127.0.0.1:<포트>/metrics`가 30초 안에 응답해야 성공. mysqld_exporter, mongodb_exporter는 그 엔진이 설치된 서버에서만 설치하고, exporter 계정 비밀번호를 escrow에서 받아 설정 파일을 쓴 뒤 DB 응답(`mysql_up`·`mongodb_up` 1)까지 확인한다 |
| `agent_update` | ✅ | 자체 업데이트 |
| `tool_update` | ✅ | params `{"tool", "version", "allow_downgrade"}`. 엔진과 함께 설치한 도구(`mysql-shell`, `mongodb-tools`, `mongosh`)를 저장소의 다른 빌드로 바꾼다. `tool`을 비우면 설치된 도구를 모두 저장소 최신으로 올린다(내리지는 않음). DB백업 도구의 저장소와 최소 버전은 호환표(D15) 규칙을 따르고, 서버에 필요한 버전 아래로는 내리지 않는다. DB백업 도구는 인스턴스 잠금을 잡고 바꾼다(실행 중인 DB백업·DB복구가 끝날 때까지 기다림). DB는 다시 시작하지 않는다. 바꾼 뒤 설치된 빌드와 `--version` 출력을 확인한다. 권한·확인 규칙은 `agent_update`와 같다(prod는 `confirm`) |
| `tool_install` | ✅ | params `{"tool", "version"}`. 설치되지 않은 도구를 그 엔진이 있는 서버에 설치한다. 규칙은 `tool_update`와 같다 |
| `tool_remove` / `exporter_remove` | ✅ | params `{"program"}`. `dnf remove`(exporter는 먼저 `disable --now`). DB백업 도구는 엔진이 있는 동안 지우지 않는다 |
| `service` | ✅ | params `{"program", "action":"stop"\|"start"}`. exporter·엔진을 `systemctl disable --now` / `enable --now`. 중지는 agent 상태 디렉터리 `stopped.json`에 먼저 기록하고 인벤토리 `stopped`로 보낸다(백업정책 실행·문제 칩·알림·http_sd에서 빠짐). 시작은 응답 확인 뒤 기록을 지운다. 엔진은 인스턴스 잠금을 잡는다. 권한은 패키지 변경과 같다 |
| `engine_remove` | ✅ | params `{"program"}`. `service stop`으로 멈춘 엔진의 서버 패키지와 DB백업 도구를 지운다. 데이터 디렉터리·keyfile·비밀 파일은 남기고, 설정 파일은 `<파일>.removed`로 복사해 둔다(rpm은 바뀌지 않은 `%config` 파일을 지우므로). 결과에 남긴 경로. 모든 env에서 admin과 `confirm`, 24시간 안의 성공한 전체 DB백업이 있어야 한다. 예약(5.3)으로는 만들 수 없다 |
| `pkg_versions` | ✅ | 저장소의 빌드 목록 조회(6.1). 서버를 바꾸지 않는다. viewer |
| `upgrade_check` / `major_upgrade` / `mongodb_fcv` | ✅ | 메이저 업그레이드 점검 / 기존 서버에서 바로 올리기 / MongoDB FCV 올리기([major-upgrade.md](major-upgrade.md) 3). 엔진 경로 8.4→9.7→26.10, 8.3→9.0 |
| `backup_delete` / `backup_copy` / `storage_check` | ✅ | 로컬 DB백업 사본 지우기 / 로컬 DB백업을 S3로 복사 / 저장소 쓰기·읽기 확인([backup-redesign.md](backup-redesign.md) 8). `backup_delete`는 controller가 삭제 요청(`DELETE /v1/backups/{id}`)으로 만든다 |
| `restore_cleanup` | ✅ | DB복구가 옆으로 옮겨 둔 과거 데이터 디렉터리 지우기([backup-redesign.md](backup-redesign.md) 10) |
| `conf_backup` / `conf_delete` / `conf_restore` | ✅ | 수동 파일백업 / 로컬 파일백업 사본 지우기(controller가 만듦) / 사본으로 파일 복원([conf-backup-redesign.md](conf-backup-redesign.md) 4.2, 9, 13) |
| `diag_capture` | ✅ | params `{"engine", "run_time_sec", "note"}`. 진단 수집을 지금 한 번 한다(8.3). 정책이 꺼져 있어도 되고 횟수 제한을 받지 않는다. 인스턴스 잠금 없음. 모든 env operator, `confirm` 없음 |
| `noop` | ✅ | 연결 확인용(아무것도 하지 않음) |
| `config_apply` | ✅ | params `{"engine", "set", "restart"}`. my.cnf 옵션을 쓰고 반영([config-apply.md](config-apply.md)). 지금은 MySQL만. 인스턴스 잠금. operator, prod admin+`confirm`, `restart`는 `confirm` |
| `credential_rotate` | ✅ | params `{"engine", "accounts"}`(비우면 그 엔진의 관리 계정 전부). 비밀번호 교체([credential-rotate.md](credential-rotate.md)). 인스턴스 잠금. operator, prod는 admin과 `confirm` |
| `credential_reset` | ✅ | params `{"engine", "accounts"}`. escrow 분실 시 재설정([credential-reset.md](credential-reset.md) 3). MySQL·MongoDB는 인증 없는 임시 기동, PostgreSQL은 peer. MSSQL 거부. 인스턴스 잠금. 모든 env admin과 `confirm` |
| `secret_restore` | ✅ | params `{"engine", "accounts"}`. escrow 값으로 로컬 비밀 파일을 다시 씀([credential-reset.md](credential-reset.md) 2). 인스턴스 잠금. operator, prod는 admin과 `confirm` |

- Job 타입 목록과 권한은 `internal/controller/policy`(`knownTypes`, `ForJob`), agent 쪽 처리기는 `internal/agent/agent.go`의 `runner.Register`가 기준이다.
- 예약(5.3)으로 만들 수 없는 타입: `restore`, `major_upgrade`, `mongodb_fcv`, `engine_remove`, `backup_delete`, `restore_cleanup`, `conf_delete`, `conf_restore`(`policy.Schedulable`).

### 5.2 상태 머신

```
PENDING ─(not_before 도달, agent가 수령)→ ACCEPTED → PRECHECK → RUNNING → POSTCHECK → SUCCEEDED
   │                                        │           │           │
   └─(not_after 초과)→ EXPIRED              └───────────┴───────────┴─→ FAILED ─(가능하면)→ ROLLED_BACK
PENDING/ACCEPTED ─(dbactl cancel)→ CANCELED
```

- **멱등성**: agent는 로컬 상태(bbolt)에 job_id를 기록한다. 재시작 후에는 이어받을 수 있게 만든 Job(현재 `agent_update`, 6.6)만 이어서 실행하고, 나머지는 FAILED로 보고한다.
- **인스턴스 lock**: 엔진마다 배타 lock을 하나 둔다. `install`, `update`, `backup`, `restore`, `restore_test`, `major_upgrade`와 엔진에 닿는 `tool_update`·`tool_install`, `service`, `engine_remove`, `conf_restore`가 잡는다. binlog·oplog 수집은 lock 없이 계속 돈다. 단 update·restore·메이저 업그레이드 중에는 잠시 멈춘다. lock을 얻을 때까지 1초 간격으로 기다린다. `not_after`는 시작 마감이라 이미 시작한 Job의 기다림은 끊지 않는다.
- **예약**:
  - 1회성 예약은 `jobs.not_before/not_after`로 처리한다.
  - 반복 예약(update 롤아웃 등)은 `schedules`에서 Job을 만든다. `max_parallel`로 동시 실행 대수를 제한한다.
  - 반복 DB백업만 agent 로컬 스케줄러가 실행한다(D5).

### 5.3 controller 예약 (schedules)
- schedule 하나는 **env 하나**를 대상으로 한다. 호스트를 지정하지 않으면 실행 시점에 그 env에 등록된 모든 agent가 대상이다. 지정한 호스트에 agent가 없으면 run 메시지에 남긴다.
- 실행 시각이 되면 controller가 run을 하나 만들고 대상 호스트마다 Job을 만든다. Job은 `not_before = 실행 시각`, `not_after = 실행 시각 + window`(기본 4h)를 갖는다.
- **max_parallel**(기본 1): agent가 Job을 가져갈 때(claim) 같은 run에서 진행 중(ACCEPTED~POSTCHECK)인 Job 수를 센다. MySQL은 run 행을 잠가 동시 claim을 직렬화한다.
- **halt_on_failure**(기본 on): run의 Job 하나가 FAILED가 되면 run을 `halted`로 바꾸고 남은 PENDING Job을 취소한다. update 롤아웃이 다음 호스트로 번지지 않게 한다.
- **misfire**: controller가 멈춰 실행 시각을 window보다 오래 놓치면 `skip`(기본, run을 skipped로 기록) 또는 `run_once`(지금 한 번 실행). 놓친 cron 시각이 여러 개여도 한 번으로 합친다.
- **권한**: 만들 때 해당 env에서 Job 타입의 권한이 있어야 하고, prod처럼 confirm이 필요한 타입은 `--confirm <schedule 이름>`이 필요하다. **실행할 때마다 만든 사람의 권한을 다시 확인**하고, 권한이 없으면 run을 `denied`로 남기고 schedule을 끈다. 다시 켜려면(enable) 만들 때와 같은 권한이 필요하다.
- `restore`, `major_upgrade` 등 데이터·엔진을 되돌릴 수 없게 바꾸는 타입은 예약할 수 없다(5.1). 호스트별 Job과 `not_before`를 쓴다.
- cron은 tz(기본 Asia/Seoul) 기준이며 초 필드(6필드)와 `@daily` 같은 표기도 받는다.
- 여러 controller가 떠 있어도 `next_run_at` 조건부 갱신으로 한 슬롯은 한 번만 실행된다.
- dbactl: `schedule create|list|get|enable|disable`, `job list --run <run-id>`.

---

## 6. 패키지 관리

### 6.1 Linux (DnfProvider)
- 저장소 주소는 agent.yaml `repo_base_url`(rpmbuilder `auto.conf`의 `BASE_URL`, 예: `https://dba-repo.s3.ap-northeast-2.amazonaws.com`)이다. https만 받는다(테스트용 loopback http 제외).
- **저장소 파일**: `<repo_base_url>/repos/<저장소ID>.repo`를 받아 검증한 뒤 `/etc/yum.repos.d/`에 둔다. 네트워크에서 받는 파일이므로 다음이 아니면 거부한다.
  - 섹션이 `[<저장소ID>]` 하나뿐이다.
  - `baseurl`과 `gpgkey`가 `repo_base_url` 아래에 있다.
  - `gpgcheck=1`이다.
  - 그 밖의 키는 `name`, `enabled`, `metadata_expire`, `repo_gpgcheck=1`만 허용한다(`sslverify=0` 같은 키는 거부).
- **같은 계열의 저장소는 하나만 둔다.** 계열은 저장소 ID에서 끝의 숫자를 뺀 이름이다(`mysql84`·`mysql97`·`mysql2610` → `mysql`, `node-exporter1` → `node-exporter`). 패키지 이름이 같아서 `dnf update` 한 번에 메이저를 넘을 수 있기 때문이다. 다른 메이저가 이미 있으면 저장소 추가를 거부한다. 메이저 변경은 `major_upgrade`가 저장소를 바꿔 끼운다([major-upgrade.md](major-upgrade.md) 2.3).
- **설치·업데이트 명령**:

  ```
  dnf -y --setopt=install_weak_deps=False --setopt=<ID>.gpgcheck=1       --disablerepo=<서버에 있는 다른 DBA 저장소...> --enablerepo=<ID> install <name>-<epoch>:<ver>-<rel>.<arch>
  ```

  - 버전은 항상 NEVRA로 고정한다.
  - OS 저장소는 켜 둔다. rpmbuilder 패키지가 OS 패키지(libaio, python3 등)에 의존하므로 `--disablerepo='*'`로는 설치할 수 없다.
  - 끝나면 `rpm -q`로 설치된 빌드가 요청한 NEVRA인지 확인한다.
  - AL2023의 dnf 4는 `install`에 이전 NEVRA를 주면 다운그레이드한다. 다운그레이드를 허용할지는 각 Job이 사전 확인 단계에서 정한다.
- 서명은 rpmbuilder의 `RPM-GPG-KEY-DBA`로 확인한다. 서명이 없거나 다른 키로 서명된 패키지는 설치하지 않는다.
- **버전 조회**: `dbactl pkg versions --host <호스트> --repo <ID>`가 그 서버에서 `pkg_versions` Job을 실행한다(viewer 가능).
  - 받은 `.repo` 하나만 든 임시 디렉터리를 `reposdir`로 써서 `dnf repoquery`를 실행한다.
  - 그래서 서버 설정을 바꾸지 않고, mysql84 서버에서 mysql97 목록도 볼 수 있다.
  - MySQL·MongoDB는 버전마다 DB백업 도구 호환(6.3) 결과를 함께 보여 준다.
- 검증: `sh test/linux/run.sh pkgmgr`가 AL2023 컨테이너에 서명된 테스트 저장소를 만들고 실제 dnf로 설치·업그레이드·다운그레이드·계열 충돌·서명 없는 패키지 거부를 확인한다.

### 6.2 Windows (WindowsProvider, 2차)
- `windows/<저장소ID>/`의 `LATEST`(버전만)와 `SHA256SUMS`를 읽어 SHA256을 확인한다(rpmbuilder `msi-lib.ps1` 규칙을 옮김, `internal/agent/winpkg`). windows_exporter MSI에는 서명이 없어 Authenticode는 보지 않는다.
- 대상(v0.5.70): windows_exporter(MSI), sql_exporter(zip), mssqltop(MSI). MSSQL 엔진 설치·CU와 datadog-agent는 사람이 한다([windows-mssql.md](windows-mssql.md) 4·15장).

### 6.3 DB백업 도구 호환 (D15)
- **MySQL**: rpmbuilder는 MySQL Shell을 메이저별로 나누지 않고 저장소 `mysqlsh`(패키지 `mysql-shell`) 하나에 **항상 최신 Shell**을 둔다. 최신 Shell은 8.0 이상 서버를 모두 지원한다. 규칙은 **Shell 버전 ≥ 서버 버전(x.y.z)**이다. 긴급 수정 릴리스(8.4.13.1)는 앞의 세 자리로 비교한다. 새 서버 버전이 Shell보다 먼저 저장소에 올라오면 그 버전의 install과 update를 막는다.
- **MongoDB**: `mongodb-tools100`이 서버 메이저(8.3, 9.0)를 지원하는지 호환표로 관리한다.
- **호환표 `pkg_compat`** (controller 메타DB): 행 하나가 (서버 패키지, series) → (도구 저장소, 도구 패키지, 최소 도구 버전)이다.
  - series는 버전 접두어(`8.4`, `9.0`) 또는 `*`(모든 버전)이다. 가장 긴 접두어가 이긴다. `8.4`는 8.4.13에 맞고 8.40.1에는 맞지 않는다.
  - 최소 도구 버전을 비우면 서버의 x.y.z를 쓴다.
  - 기본 행은 `mysql * → mysqlsh / mysql-shell, 최소 = 서버 버전` 하나다(마이그레이션이 넣음).
  - **MongoDB 행은 없다.** 호환을 확인한 뒤 admin이 넣는다. DB백업 도구가 설치된 서버에서는 맞는 행이 없는 MySQL·MongoDB 빌드로 install·update할 수 없다. 도구가 없는 서버의 엔진 install·update는 호환을 보지 않는다(v0.5.27, D15).
- 관리: `dbactl compat list|set|delete`. 변경은 **세 env 모두에서 admin**만 할 수 있고 감사 로그에 남는다. 예: `dbactl compat set mongodb 9.0 --tool-repo mongodb-tools100 --tool mongodb-tools --min-tool 100.14.0 --note "..."`.
- **판정 위치**:
  - agent가 controller에서 규칙을 받아(`GET /v1/compat`) 도구 저장소의 빌드 목록(과 설치된 도구)과 비교한다.
  - install, update, major_upgrade의 사전 확인 단계와 `tool_install`·`tool_update`에서 판정한다.
  - `dbactl pkg versions`는 버전마다 결과(`BACKUP` 열)를 보여 준다.
- rpmbuilder에서 새 도구 버전을 배포할 때 MongoDB 호환표도 함께 갱신한다.

### 6.4 rpmbuilder 패키지 (이 프로젝트가 쓰는 것)

| 저장소 ID | 패키지 | 상태 (rpmbuilder catalog, 2026-12-08) |
|---|---|---|
| `dba-agent1`, `dba-controller1` | dba-agent, dba-controller | spec은 이 저장소 `packaging/rpm/`(6.5). rpmbuilder `packages/dba/`에 추가 필요 |
| `mysql84`, `mysql97`, `mysql2610` | mysql | done |
| `mysqlsh` | mysql-shell | done (항상 최신 하나) |
| `xtrabackup84`, `xtrabackup97` | percona-xtrabackup | MySQL 물리 DB백업(D6, D15). 저장소는 서버 MySQL 메이저로 고르고 화면에는 저장소 이름으로 보인다 |
| `mongodb83`, `mongodb90`, `mongodb-tools100`, `mongosh2` | mongodb, mongodb-tools, mongosh | done |
| `mysqltop0`, `mongodbtop0` | mysqltop, mongodbtop | 운영자용 도구(서비스 없음, [package-view.md](package-view.md) 2.1) |
| `node-exporter1`, `mysqld-exporter0`, `mongodb-exporter0` | node-exporter, mysqld-exporter, mongodb-exporter | done. 서비스 `node_exporter`(9100), `mysqld_exporter`(9104), `mongodb_exporter`(9216) |
| `datadog-agent7` | datadog-agent | 모니터링 agent([package-view.md](package-view.md) 2.2) |
| `aws-cli2`, `cloudwatch-agent1` | aws-cli-v2, amazon-cloudwatch-agent | AWS CLI와 모니터링 agent([package-view.md](package-view.md) 2.3). AL2023만 |
| `prometheus313`, `alertmanager0`, `grafana13` | prometheus, alertmanager, grafana | done (모니터링 EC2, `docs/deploy-monitoring.md`) |
| `windows/windows-exporter0`, `windows/sql-exporter0` | | done (2차) |

- 저장소 ID와 패키지 이름의 대응은 코드의 `internal/catalog`에 둔다(`catalog.go`의 `Exporters`·`Tools`·`TrackedPackages`, 메이저 경로는 `major.go`).

### 6.5 dba-agent, dba-controller rpm

rpmbuilder의 go-bin 규칙을 따른다. spec은 이 저장소의 `packaging/rpm/`에 두고 rpmbuilder의 `packages/dba/`로 복사해서 빌드한다.

| 항목 | 내용 |
|---|---|
| Source0 | `VERSION=x.y.z sh packaging/dist.sh`가 만드는 `dist/<이름>-<버전>.linux-<arch>.tar.gz` (GitHub release 자산). 바이너리는 `CGO_ENABLED=0`, `-trimpath`, 버전은 ldflags로 주입 |
| 버전 | Epoch 2, Release `N.DBA`. `%global major 1`: 저장소 ID 끝 숫자와 같고, `app_ver`가 `1.x`가 아니면 spec을 읽을 때 멈춘다(새 메이저는 새 저장소·spec) |
| 소스 검증 | `%global source_checksum sha256`: rpmbuilder `build-rpm.sh`가 Source0 옆의 `<tarball>.sha256`을 받아 비교한다. `dist.sh`가 tarball마다 `.sha256`과 `SHA256SUMS`를 만들고 둘 다 릴리즈에 올린다 |
| 경로 | 바이너리 `/opt/<이름>/`, 명령 `/usr/local/bin/` 심볼릭 링크, unit `/usr/lib/systemd/system/` |
| 설정 | `%config(noreplace)`. agent.yaml은 root 0600(토큰 포함), controller.yaml은 root:dba-controller 0640 |
| 비밀 디렉터리 | agent `/etc/dba-agent/secrets` root 0700. controller `secrets/`, `keys/` dba-controller 0700. **`keys/`는 rpm -e로 지워지지 않게 한다**(master key) |
| 계정 | controller rpm `%pre`가 `dba-controller` 서비스 계정과 `dba-controller`·`dba-operators` 그룹을 만든다. agent는 root로 돈다 |
| 서비스 | 설치 시 enable하지 않는다(설정이 먼저). 업데이트 시 `try-restart`, 제거 시 `disable --now` |
| 설정 오류 | 재시도해도 소용없는 오류는 exit 78로 끝나고 unit의 `RestartPreventExitStatus=78`로 재시작 반복을 막는다 |

### 6.6 agent 자체 업데이트 (`agent_update`)
- params: `{"version": "0.2.0"}`(`0.2.0-1.DBA`, `2:0.2.0-1.DBA`도 가능; 생략하면 `dba-agent1`의 최신). 현재보다 낮은 버전은 `"allow_downgrade": true`가 있어야 한다. 권한은 operator, prod는 confirm(3.6). 여러 대는 schedule(5.3, `max_parallel`, 실패 시 중단)로 롤아웃한다.
- 문제: rpm의 `%postun`이 dnf 실행 중에 `systemctl try-restart dba-agent`를 부른다.
  - dnf가 agent의 자식이면 agent가 죽을 때 출력 파이프가 끊긴다. 그러면 dnf가 트랜잭션 도중에 실패할 수 있다.
  - agent unit은 `KillMode=process`라 dnf 프로세스 자체는 남지만, 파이프 문제는 그대로다.
- 절차
  1. 사전 확인: systemd 서비스로 실행 중인지(`INVOCATION_ID`), 대상 빌드가 저장소에 있는지, 다운그레이드인지.
  2. 저장소 파일을 맞추고 dnf 명령(6.1)을 만든 뒤, **Job을 bbolt에 checkpoint**한다(from, to, unit 이름).
  3. `systemd-run --unit=dba-agent-update-<job id>`로 dnf를 **agent cgroup 밖의 transient unit**에서 실행한다.
  4. 패키지가 바뀌면 rpm이 agent를 재시작한다. 이전 agent는 Job을 보고하지 않고 넘긴다(handoff). controller에서는 RUNNING으로 남는다.
  5. 새 agent는 heartbeat를 시작한 뒤 checkpoint를 읽는다. transient unit이 끝날 때까지 기다린 다음 두 가지를 확인하고 POSTCHECK → SUCCEEDED로 보고한다.
     - `rpm -q dba-agent`가 목표 빌드인지
     - 자기 버전이 목표 버전인지
  6. dnf가 끝났는데 재시작되지 않았다면(같은 빌드가 이미 설치된 경우 등) agent가 `systemctl --no-block restart`로 스스로 재시작한다. 재시작 요청은 최대 2번까지 한다.
- transient unit이 실패하면 unit의 journal 마지막 20줄을 Job 메시지에 넣고 `reset-failed`한다. 성공한 transient unit은 systemd가 자동으로 정리한다.
- **이 기능이 없는 agent(M1 이전 빌드)는 처음 한 번만** 서버에서 `dnf install dba-agent-<버전>`으로 올린다.
- 검증: `sh test/linux/run.sh agentupdate`가 AL2023 systemd 컨테이너에서 다음을 확인한다.
  - rpm으로 설치한 controller와 agent에서 `dbactl job create --type agent_update`가 0.1.0 → 0.1.1 → 0.1.0(allow_downgrade)으로 동작한다.
  - 다운그레이드 거부도 확인한다.
  - 0.1.0 → 0.1.1은 5초 안에 끝났다.

---

## 7. 엔진별 절차

### 7.1 계정

| 계정 | MySQL | MongoDB |
|---|---|---|
| 관리 (agent) | `dba_agent@localhost` — 비밀번호(`mysql.cnf` + escrow). 관리 전체 권한(`ALL ... WITH GRANT OPTION`). mysqlsh dump와 load에 필요한 `BACKUP_ADMIN`, `RELOAD`, `REPLICATION CLIENT`, `REPLICATION SLAVE`(binlog 수집) 포함 | `dba_admin` — `root` 역할 |
| DB백업 | `dba_agent`가 겸함 | `dba_backup` — `backup`, `restore`, `dba_oplog_replay`(anyAction on anyResource: `mongorestore --oplogReplay`에 필요) |
| 비상 | `root@localhost` — 무작위 비밀번호, **escrow에만 보관** | `dba_admin`이 겸함 |
| exporter | `exporter@localhost` — `PROCESS, REPLICATION CLIENT, SELECT`, `max_user_connections 3` | `dba_exporter` — `clusterMonitor`, `read@local` |
| Datadog | (설계만) `datadog@localhost` — exporter와 같은 권한. install이 만들지 않는다(3.5.2) | (설계만) `datadog` — `clusterMonitor`, `read@local` |
| 사람 (DBA) | **범위 밖**(Q7: 이 시스템에서 관리하지 않음) | 같음 |

### 7.2 MySQL install
1. 사전 확인: 다른 mysql이 없는지, `/data/mysql` 여유 공간, 포트 3306이 비어 있는지, mysql-shell이 이미 설치되어 있으면 **호환되는 Shell이 저장소에 있는지(D15)**.
2. `.repo`를 배치하고 `dnf install mysql-<NEVRA>`를 실행한다(`jemalloc`은 의존성으로 함께 설치됨).
3. (선택) Job 파라미터로 받은 my.cnf 값을 반영한다. **초기화 전에만 가능한 항목**(예: `lower_case_table_names`, `innodb_page_size`)을 검증한다.
   - PITR을 위해 `gtid_mode=ON`, `enforce_gtid_consistency=ON`, `binlog_format=ROW`, `binlog_expire_logs_seconds`(최소 2일)를 확인한다. rpmbuilder `my.cnf` 기본값과 맞춘다.
4. `systemctl enable --now mysqld`를 실행하고, `error.log`에서 임시 비밀번호를 읽는다.
5. agent가 `root`, `dba_agent`, `exporter` 비밀번호를 만들고 **escrow에 먼저 올린다**(3.5.1). escrow에 실패하면 여기서 중단한다.
6. 임시 비밀번호로 socket 접속한 뒤 다음을 실행한다.
   - `ALTER USER root@localhost IDENTIFIED BY '<root>'` (임시 비밀번호 만료 해제)
   - `dba_agent`, `exporter` 계정 생성과 권한 부여(`datadog` 계정은 만들지 않는다, 3.5.2)
   - 이후 agent는 root로 접속하지 않는다.
7. 로컬 파일을 쓴다(3.5.2). root 비밀번호는 로컬에 쓰지 않는다.
8. `mysqld-exporter`를 설치하고(DB백업 도구 `mysql-shell`은 설치하지 않는다: `tool_install`로 따로) 패키지의 `/etc/mysqld-exporter/my.cnf`(소유자·권한 유지)에 exporter 계정을 쓴 뒤 재시작한다.
9. binlog 수집은 agent가 상주 루프로 하므로 따로 시작하지 않는다(7.4). 수집은 그 서버의 PITR 설정을 켜야 돈다(기본 꺼짐). `no_binlog`면 binlog를 켜지 않고 PITR도 없다.

구현 메모 (M3)
- 임시 비밀번호는 error.log의 메시지 코드 `[MY-010454]`로 찾는다(`lc_messages`와 무관).
- rpmbuilder `my.cnf`의 `disable_log_bin`은 주석 처리하고 `log_bin=/data/mysql/binlog/mysql-bin`을 넣는다. 다른 my.cnf 값은 Job의 `settings`로 바꾼다.
- 이미 관리 중(`/etc/dba-agent/secrets/mysql.cnf` 존재)이거나 datadir이 비어 있지 않으면 거부한다. 패키지만 깔린 채 실패한 설치는 같은 빌드로 다시 실행하면 이어서 진행한다.
10. 사후 확인: `mysql.cnf`로 접속해 `SELECT VERSION()`, exporter `/metrics` 응답, 인벤토리 보고.

### 7.3 MySQL update (같은 메이저)
1. 사전 확인: 목표 NEVRA가 저장소에 있는지, mysql-shell이 설치되어 있으면 **목표 버전을 지원하는 Shell이 있는지(D15)**, 실행 중인 DB백업이 없는지(lock), 디스크 여유 공간, 환경별 규칙(3.6).
2. (기본 on) 업데이트 직전 DB백업. 정책상 최신 DB백업이 N시간 이내이고 binlog 수집이 정상이면 생략할 수 있다.
3. binlog 수집을 잠시 멈추고 `systemctl stop mysqld`.
4. `dnf update mysql-<NEVRA>` → `systemctl start mysqld`. 8.0.16 이후는 서버가 자동으로 업그레이드한다.
5. 설치된 `mysql-shell`이 새 서버 버전보다 낮으면 저장소의 최신 Shell로 함께 올린다(6.3).
6. 사후 확인: 버전, error.log에서 `[ERROR]` 검사, 접속 확인. binlog 수집을 재개한다.
7. 실패 시 `dnf downgrade mysql-<이전 NEVRA>`를 시도한다. 데이터 딕셔너리가 이미 업그레이드되었으면 자동 롤백은 하지 않고 **DB백업 DB복구가 필요**하다고 보고한다.
- 구현 메모 (M3): 2단계(업데이트 직전 자동 DB백업)는 넣지 않았다. 필요하면 `dbactl backup run --host <h> --wait`를 먼저 실행한다. 다운그레이드는 `allow_downgrade`가 있어야 한다.

### 7.4 MySQL DB백업 (MySQL Shell)
- **일별 전체 DB백업**
  ```js
  util.dumpInstance("backups/<env>/<hostname>/mysql/full/<backup_id>/data", {
    s3BucketName: "<backup-bucket>", s3Region: "<region>",   // Instance Role 자격증명
    threads: N, compression: "zstd", bytesPerChunk: "256M",
    consistent: true, checksum: true,
    excludeUsers: [],            // 사용자 정보는 모두 덤프. DB복구 때 걸러냄(3.5.4)
  })
  ```
  - **출력 방식 (결정: S3 직접 출력)**: mysqlsh가 Instance Role(IMDSv2) 자격증명으로 S3에 바로 쓴다(이름 붙인 저장소는 `s3EndpointOverride`도 줌). 로컬 staging은 없다. 저장 위치가 로컬이면 로컬 경로에 바로 덤프하고, "로컬 + S3"는 로컬에 쓴 뒤 agent가 올린다([backup-redesign.md](backup-redesign.md) 8).
  - 물리 DB백업(XtraBackup, 전체 + 증분)의 절차는 [backup-redesign.md](backup-redesign.md) 4.3, 5에 있다.
  - **일관성**: `consistent: true`는 시작할 때 잠깐 `FLUSH TABLES WITH READ LOCK` / `LOCK INSTANCE FOR BACKUP`을 걸고, 이후에는 일관된 스냅샷 트랜잭션으로 덤프한다. 덤프 시작 시점의 GTID와 binlog 위치는 덤프 메타데이터(`@.json`)에 기록되고, agent가 manifest로 옮긴다.
  - ⚠️ **긴 스냅샷 트랜잭션**: 3TB 덤프는 수 시간이 걸린다. 그동안 undo(history list)가 쌓여 운영 성능에 영향을 줄 수 있다. `dba_backup_duration_seconds`와 history list length를 함께 감시하고, DB백업은 사용량이 적은 시간대(기본 03:00 KST)에 예약한다.
  - **`consistent: false`는 운영(prod) DB백업에 쓰지 않는다.**
    - 테이블마다 덤프된 시점이 달라져 테이블 간 정합성(외래키, 연관 테이블)이 깨진다.
    - 덤프 전체를 대표하는 GTID 위치가 없어서 **binlog로 PITR을 할 수 없다.**
    - dev 환경이나, 덤프하는 동안 쓰기가 없는 인스턴스에서만 정책으로 허용한다.
  - **undo 영향 완화 순서**
    1. 실제 쓰기 부하로 history list 증가량을 측정해 알림 임계값을 정한다(아직 history list 알림 규칙은 없다, 9.3).
    2. 덤프 시간을 줄인다: `threads` 상향, zstd 빠른 압축 수준, gp3 처리량 상향.
    3. 쓰기가 많은 대형 인스턴스는 `innodb_undo_log_truncate=ON`(기본값)을 확인하고, undo 테이블스페이스 크기를 알림 대상에 넣는다.
    4. **이중화 이후(근본 해결, 구현 v0.5.81, [ha.md](ha.md) 7.4)**: replica에서 `STOP REPLICA SQL_THREAD` → `consistent: false`로 덤프 → `START REPLICA SQL_THREAD`. replica는 그동안 데이터가 바뀌지 않으므로 **잠금과 긴 트랜잭션 없이 일관된 덤프**가 된다. 기준 GTID는 replica의 `gtid_executed`이고, primary에는 영향이 없다.
  - 무결성: `checksum: true`로 덤프 시 체크섬을 만들고, DB복구할 때 확인한다.
- **binlog 수집 (PITR, 서버별 설정, 기본 꺼짐)**: 위치는 PITR 설정을 따른다(S3 또는 로컬, [backup-redesign.md](backup-redesign.md) 6, 8.5).
  - (v0.5.12 변경) `mysqlbinlog --read-from-remote-server --stop-never`를 상주 실행하지 않고, agent가 **서버가 쓴 binlog 파일을 디스크에서 직접** 읽어 올린다. 별도 접속·프로세스를 감시할 필요가 없고, mysqld가 죽어도 디스크에 남은 파일은 올라간다.
  - 30초마다 `<log_bin>.index`를 읽는다. 닫힌(회전된) 파일은 바로, 진행 중인 파일은 5분마다 올린다(RPO 5분, 8.1). 진행 중인 파일은 **마지막으로 완전히 기록된 이벤트 경계까지만** 올린다(이벤트 헤더의 event_size로 계산). 같은 키에 덮어쓴다.
  - 경로: `backups/<env>/<host>/mysql/binlog/<server_uuid>/<파일>`. server_uuid는 datadir의 `auto.cnf`에서 읽는다. 재초기화(restore)로 uuid가 바뀌면 새 경로로 처음부터 올린다.
  - 올린 위치는 `/var/lib/dba-agent/binlog-shipped.json`에 남겨 재시작 후 다시 올리지 않는다. update와 restore 중에는 멈춘다. restore는 기존 서버의 남은 binlog를 먼저 모두 올린다.
  - `binlog_encryption=ON`은 지원하지 않는다(파일 형식 확인에서 실패로 보고).
  - `dba_pitr_lag_seconds{engine="mysql"}`: 버킷이 디스크의 모든 이벤트를 마지막으로 갖고 있던 때부터 지난 시간. binlog 수집이 없는 호스트에서는 내보내지 않는다.

#### 7.4.1 백업정책과 agent 스케줄러 (D5)
- controller의 `backup_policies`(4)가 **서버·엔진마다** 설정을 보관한다(env 기본 행은 없다, v0.5.27). 행이 없으면 **내장 기본값**(`api.DefaultBackupPolicy`): 자동 DB백업과 PITR 모두 **꺼짐**. 켤 때 화면이 채우는 값은 논리·전체, 매일 03:00 Asia/Seoul, threads 4, 일 7·주 4·월 12, binlog 7일, 위치 S3, 로컬 경로 `/backup`·최근 2개, 증분 6시간마다·최대 13개.
- 항목(방식 논리·물리, 전체·증분, PITR, 위치, 로컬 보존·용량 상한)의 뜻은 [backup-redesign.md](backup-redesign.md) 5~8장.
- agent는 1분마다 자기 설정(`GET /v1/agents/{id}/backup-policy?engine=`)을 받아 `/var/lib/dba-agent/backup-policy-<engine>.json`에 저장하고, **자기 cron으로** 실행한다. controller가 멈춰도 마지막 설정(없으면 내장 기본값)으로 계속 돈다. 결과는 outbox를 거쳐 controller에 기록된다(`job_id`가 비어 있으면 자동 DB백업).
- agent가 꺼져 있어 놓친 시각은 따로 보충하지 않는다. DB백업 없음 알림(9.3)이 잡는다.
- 자동 DB백업이 실패하면 controller가 Slack으로 알린다(Job DB백업 실패는 Job 실패 알림으로 간다).
- dbactl: `backup policy list|show|set|unset`, `backup run --host <h> --note <이유>`(수동 DB백업, Job).

### 7.5 MySQL restore (MySQL Shell)
1. 사전 확인(controller `POST /v1/restores/plan`과 agent PRECHECK): 대상 서버에 manifest의 **같은 메이저** MySQL과 DB백업 도구(논리는 mysqlsh, 물리는 XtraBackup)가 있는지, 디스크 여유 공간(**데이터 크기 × 약 1.2**: 데이터 + 인덱스 + binlog/redo), 환경 규칙(3.6).
2. DB복구 모드별 준비:
   - `new-host`: 7.2 절차로 빈 인스턴스를 설치한다. 계정과 비밀번호는 대상 서버의 것을 쓴다.
   - `in-place`: 두 방식 중 하나를 고른다.
     - **(기본) 재초기화**: mysqld 중지 → 기존 datadir을 `/data/mysql/data.before-restore-<ts>`로 이름만 바꿈 → 새로 초기화 → agent 계정을 같은 비밀번호로 다시 만듦. **기존 데이터만큼의 여유 공간**이 추가로 필요하다.
     - (미구현) **(공간이 부족할 때) `--drop-existing`**: 애플리케이션 스키마를 지우고 그 자리에 load한다. 되돌릴 수 없으므로 **추가 confirm**이 필요하다.
   - `partial`: `includeSchemas` / `includeTables`로 일부만 load한다. 기존 인스턴스에 그대로 적재한다.
3. load:
   ```js
   util.loadDump("<S3 경로 또는 staging 경로>", {
     threads: N, deferTableIndexes: "all", checksum: true,
     loadUsers: true, excludeUsers: ["root@localhost","dba_agent@localhost","exporter@localhost","datadog@localhost"],
     skipBinlog: true, updateGtidSet: "replace", progressFile: "<로컬 진행 파일>",
   })
   ```
   - load하는 동안만 `local_infile=ON`으로 두고, 끝나면 되돌린다.
   - `progressFile`은 Job 작업 디렉터리에 둔다. agent가 재시작하면 Job은 FAILED가 되고 이어서 load하지 않는다(5.2).
   - (미구현, new-host만) load하는 동안 `ALTER INSTANCE DISABLE INNODB REDO_LOG`로 속도를 높이고, 끝나면 다시 켠다. 이 기능은 장애가 나면 인스턴스를 버려야 하므로 new-host에서만 쓴다.
4. PITR이면 manifest의 GTID 이후 binlog 조각을 내려받아 목표 시각까지 적용한다(`mysqlbinlog --stop-datetime ... | mysql`).
5. 사후 확인: 테이블 수와 행 수 샘플 비교, 애플리케이션 계정 존재 확인, `CHECK TABLE` 샘플.

구현 메모 (M3)
- `dbactl restore run --host <대상> --backup <id> --mode new-host|in-place|partial [--until <RFC 3339>] [--include a,b.t] [--confirm <대상>]`. dbactl이 DB백업 기록에서 원본 호스트·env를 채운다. agent는 원본 경로의 `manifest.json`을 읽어 확인한다.
- `new-host`와 `in-place`는 모두 **재초기화** 방식이다. `new-host`는 대상에 애플리케이션 스키마가 있으면 거부한다. `--drop-existing`과 redo log 끄기는 아직 없다.
- 재초기화: mysqld 중지 → datadir과 binlog 디렉터리를 `*.before-restore-<ts>`로 이름 변경 → 빈 디렉터리(mysql 소유)로 기동(unit이 초기화) → escrow의 비밀번호로 agent 계정 재생성(로컬 파일은 그대로 유효) → `RESET BINARY LOGS AND GTIDS` → `loadDump`. 과거 디렉터리는 지우지 않고 결과에 경로를 알려 준다. 인벤토리 `old_dirs`로 보이고 `restore_cleanup` Job으로 지운다.
- PITR: 원본의 `binlog/<server_uuid>/`에서 manifest의 binlog 파일부터 연속된 파일을 받고, 마지막 파일의 업로드 시각이 목표 시각 이후인지 **아무것도 바꾸기 전에** 확인한다. `mysqlbinlog --start-position=<pos> --stop-datetime=<UTC>`(TZ=UTC) 출력을 `dba_agent`로 `mysql`에 넣는다. 덤프에 이미 있는 GTID는 서버가 건너뛴다.
- 사후 확인: `GTID_SUBSET(manifest gtid, @@gtid_executed)`, mysqld_exporter `mysql_up 1`.
- 물리 DB백업의 복구(사슬 풀기 → prepare → move-back)는 [backup-redesign.md](backup-redesign.md) 4.3, 16장. partial은 논리 DB백업만 된다.
- 다른 env의 DB백업(prod → stg)은 controller를 거쳐 읽는다(3.4, v0.5.15). 권한: prod DB백업을 비prod에 넣으려면 admin, 비prod DB백업은 prod에 넣을 수 없다(3.6 환경별 안전 규칙). 같은 env의 다른 호스트 DB백업은 agent 자신의 역할로 읽는다.

### 7.6 MongoDB install (단일 멤버 replica set)
1. 사전 확인: 데이터 디렉터리·포트. 도구는 확인하지 않는다(D15).
2. `.repo`를 배치하고 `dnf install mongodb-<NEVRA>`를 실행한다. mongosh·mongodb-tools는 `tool_install`로 따로 설치한다.
3. agent가 keyFile(756바이트 base64)과 계정 비밀번호를 만들어 **escrow에 먼저 올리고** 로컬(3.5.2)에 저장한다. escrow에 실패하면 설치를 중단한다.
4. mongod.conf 확인: rpmbuilder의 `common/mongod.conf`에 `replication.replSetName: rs0`과 `security.keyFile: /etc/mongodb/keyfile`이 **기본으로 들어간다**. agent는 이 값이 있는지 확인하고 keyFile을 둔다(`mongod:mongod 0400`).
   - keyFile이 없으면 mongod가 기동하지 않으므로 **rpm 설치 직후 mongod를 자동으로 기동하면 안 된다.**
   - rpmbuilder 쪽 변경 사항: ① `mongod.conf`에 위 두 항목 추가. ② keyFile 경로는 `/etc/mongodb/keyfile`. ③ `%post`에서 mongod를 기동하지 않음. ④ `test-inner.sh`에서 테스트용 keyFile 생성.
   - `oplogSizeMB`는 **최소 24시간 분량, 그리고 전체 덤프에 걸리는 시간보다 충분히 크게** 잡는다(7.8).
5. 기동 → localhost exception으로 `rs.initiate({_id:"rs0", members:[{_id:0, host:"<hostname>:27017"}]})` → `dba_admin` 생성 → `dba_backup`, `dba_exporter` 생성(`datadog`은 만들지 않는다, 3.5.2).
6. `mongodb-exporter`를 설치하고 패키지의 env 파일에 `MONGODB_URI`를 쓴 뒤 기동한다(아래 구현 메모).
7. oplog 수집은 agent 상주 루프가 PITR 설정을 따라 한다(7.8).

구현 메모 (M4)
- `dbactl job create --type install --params '{"engine":"mongodb","repo":"mongodb83","version":"8.3.16","settings":{"replication.oplogSizeMB":"51200"}}'`. `settings`는 mongod.conf의 점 표기 키이고, agent가 YAML 주석을 유지하며 고친다.
- rpmbuilder 패키지(v0.4의 Q4 반영)가 replSetName `rs0`, keyFile, authorization을 기본으로 넣고, `%post`에서 keyFile을 만들며 mongod를 기동하지 않는다. agent는 값이 없을 때만 채운다. keyFile은 새로 만들지 않고 **패키지가 만든 값을 escrow**한다(`mongodb.keyfile`).
- 멤버 이름은 OS 호스트명(`<hostname>:<port>`)이다. replica set은 자기 자신이 아닌 멤버를 거부하므로, `net.bindIp`를 주지 않으면 호스트명의 주소를 패키지 기본값 `127.0.0.1`에 덧붙인다. 지정한 `net.bindIp`에 그 주소가 없으면 거부한다.
- agent는 Go 드라이버(`go.mongodb.org/mongo-driver/v2`)로 `127.0.0.1`에 직접 접속한다. localhost exception으로 `replSetInitiate` → `dba_admin` 생성, 그다음 `dba_admin`으로 `dba_oplog_replay` 역할과 나머지 계정을 만든다.
- mongosh는 agent가 쓰지 않는 운영자용 도구로, 필요하면 서버 수정에서 설치한다. exporter env 파일은 패키지 파일(0640 root:mongodb_exporter)의 `MONGODB_URI` 줄만 바꾼다.
- mongodb-tools가 이미 설치되어 있으면 DB백업 도구 호환 규칙(6.3)을 확인한다. 관리 중이거나 dbPath가 비어 있지 않으면 거부한다.

### 7.7 MongoDB update (같은 메이저)
- oplog 수집을 잠시 멈춤 → stop → `dnf update` → start → 사후 확인(`rs.status()`, 버전) → oplog 수집 재개.
- FCV는 같은 메이저 안에서는 바뀌지 않는다. 메이저 업그레이드(8.3→9.0)는 바이너리만 바꾸고 FCV는 그대로 둔다. 지켜본 뒤 `mongodb_fcv`로 따로 올린다([major-upgrade.md](major-upgrade.md) 5.2).
- 구현 메모 (M4): MySQL(7.3)과 같다. 업데이트 직전 자동 DB백업은 없고, 새 빌드가 primary로 돌아오지 않으면 이전 빌드로 되돌린다. 다운그레이드는 `allow_downgrade`가 필요하다. 사후 확인은 `buildInfo` 버전과 `replSetGetStatus`의 PRIMARY다.

### 7.8 MongoDB DB백업과 DB복구
- **일별 전체 DB백업**: `mongodump --config=<임시 0600 YAML> --archive --gzip --oplog --numParallelCollections=N`의 출력을 agent chunk uploader로 올린다(stdout 스트리밍, 로컬 staging 없음).
  - ⚠️ `--oplog`는 덤프하는 동안의 변경을 oplog에서 함께 담는다. **덤프에 걸리는 시간보다 oplog 보관 기간이 짧으면 실패한다.** 3TB는 덤프가 수 시간 걸리므로 oplog 크기를 넉넉히 잡고, agent가 덤프 전에 `rs.printReplicationInfo()`의 oplog 기간을 확인한다.
- **oplog 수집 (PITR, 서버별 설정, 기본 꺼짐)**: agent가 5분마다 `local.oplog.rs`에서 직전에 올린 ts 이후 구간을 S3에 올린다. 비어 있는 구간이 생기면 알린다. (v0.5.13: `mongodump -d local -c oplog.rs` 대신 드라이버로 직접 읽는다. 아래 구현 메모)
- **DB복구**:
  - `mongorestore --config=<임시 YAML> --archive --gzip --oplogReplay`. `partial`이면 `--nsInclude`와 `--drop`을 쓴다(`in-place`는 재초기화하므로 `--drop`이 필요 없다. 아래 구현 메모).
  - PITR이면 이어서 oplog 조각을 `--oplogReplay --oplogLimit=<목표 ts>`로 적용한다.
  - 계정 처리는 3.5.4를 따른다.
  - `--numInsertionWorkersPerCollection`으로 병렬도를 높인다. 인덱스는 데이터 적재 후 만들어지므로 큰 컬렉션은 인덱스 재생성 시간이 RTO의 대부분을 차지한다.

구현 메모 (M4)
- **DB백업**: mongodump의 stdout을 10GiB 단위 객체(`data/part-000000.archive.gz` …)로 나눠 올리고 각 조각의 크기와 sha256을 manifest `parts`에 남긴다. manifest의 `position`은 덤프 직전 마지막 oplog 항목(`oplog_ts`, `t.i`)과 `replica_set_id`(replica set을 만들 때 생기는 `settings.replicaSetId`)다. `data_bytes`는 `listDatabases`의 `totalSize`다. oplog 기간은 진행 메시지로만 보여 주고, 덤프보다 짧으면 mongodump가 실패한다. `inconsistent`는 MongoDB에 없다.
- **oplog 수집 (v0.5.13 변경)**: `mongodump -d local -c oplog.rs`를 반복 실행하지 않고, agent가 **드라이버로 `local.oplog.rs`를 직접 읽어** gzip BSON 조각으로 올린다. 임시 설정 파일이 필요 없고 조각마다 범위가 정확하다.
  - 30초마다 확인하고 `oplog_every`(agent.yaml, 기본 5분)가 지났으면 마지막으로 올린 항목 이후부터 지금까지를 올린다(조각당 BSON 256MiB 이하).
  - 경로: `backups/<env>/<host>/mongodb/oplog/<replicaSetId>/<after>-<last>.bson.gz`. 조각은 `after < ts <= last`를 담고, 다음 조각의 `after`는 앞 조각의 `last`다. 타임스탬프는 `%010d.%010d`(초.순번)라서 이름 순서가 시간 순서다.
  - 올린 위치는 `/var/lib/dba-agent/oplog-shipped.json`에 남긴다. 마지막으로 올린 항목보다 oplog의 가장 오래된 항목이 새로우면 **구간이 빠진 것**으로 보고 오류 로그를 남긴 뒤 가장 오래된 항목부터 새로 잇는다. 그 구간을 지나는 PITR은 거부된다.
  - replicaSetId가 바뀌면(restore, 재설치) 새 경로로 처음부터 올린다. update와 restore 중에는 멈추고, restore는 먼저 남은 oplog를 올린다.
- **DB복구**: `dbactl restore run`(7.5와 같은 플래그).
  - `new-host`·`in-place`는 MySQL처럼 **재초기화**한다: mongod 중지 → dbPath를 `*.before-restore-<ts>`로 이름 변경 → 빈 디렉터리로 기동 → 같은 멤버 이름으로 `replSetInitiate` → escrow 비밀번호로 agent 계정 생성. 그다음 임시 사용자(3.5.4)로 `mongorestore --archive --gzip --oplogReplay`에 조각을 순서대로 흘려 넣고, 조각마다 sha256을 확인한다.
  - `partial`은 실행 중인 서버에 `--nsInclude <db>.*` 또는 `<db>.<collection>`과 **`--drop`**으로 적재한다(같은 이름의 컬렉션을 교체). oplog는 적용하지 않는다.
  - PITR: DB백업의 `oplog_ts`를 포함하는 조각부터 목표 시각에 닿는 조각까지 **끊김 없이** 이어지는지 아무것도 바꾸기 전에 확인한다. 조각을 풀어 하나의 `oplog.bson`으로 만들고 `mongorestore --oplogReplay --oplogLimit=<목표 초>:0`으로 적용한다. 덤프에 담긴 oplog는 끝까지 적용되므로 **목표 시각은 DB백업이 끝난 뒤**여야 한다. 덤프와 겹치는 항목은 oplog의 멱등성으로 다시 적용해도 된다.
  - 사후 확인: primary, `dba_admin` 접속, mongodb_exporter `mongodb_up 1`.

### 7.9 MSSQL (2차)
- 설계와 구현은 [windows-mssql.md](windows-mssql.md)에 있다(v0.5.70 구현). 아래는 처음 정한 원칙이다.
- SQL Server 2022의 `BACKUP TO URL`(S3)은 **정적 access key를 `CREDENTIAL`에 저장해야** 한다. 3.4 원칙에 어긋나므로 쓰지 않는다.
- 대신 `BACKUP DATABASE ... TO DISK`(로컬 또는 staging 볼륨)로 받고, agent가 Instance Role로 S3에 올린다.
- MSSQL의 `BACKUP DATABASE`는 엔진 고유 형식의 전체 DB백업이다. MSSQL에는 실용적인 논리 DB백업 도구가 사실상 없으므로 **MSSQL만 예외로 `BACKUP DATABASE`를 허용한다**(D21). "논리 DB백업만" 원칙(D6)의 다른 엔진 적용은 그대로다. 대신 restore_test로 실제 DB복구를 검증하는 것을 조건으로 둔다.

---

## 8. DB백업 저장 레이아웃, 보존 주기, 목표

```
s3://<bucket>[/<prefix>]/backups/<env>/<hostname>/<engine>/
    full/<backup_id>/manifest.json
    full/<backup_id>/data/...                    MySQL 논리: mysqlsh 덤프 디렉터리 구조 그대로
                                                 MySQL 물리: part-000000.xbstream ... (10GiB 단위, 증분도 같은 자리)
                                                 MongoDB: part-000000.archive.gz ... (10GiB 단위)
    binlog/<server_uuid>/<binlog 파일>             MySQL PITR
    oplog/<replicaSetId>/<after>-<last>.bson.gz    MongoDB PITR, 5분 단위 (7.8)
    config/<파일 이름>/{current.json, history/<ts>-<sha8>.json}   엔진 설정 파일의 파일백업 사본 (8.2)
s3://<bucket>/backups/<env>/<hostname>/conf/<package>/<file-id>/...     그 밖의 파일백업 사본 (8.2)
backup_id = 20261208T030000Z-<short_uuid>
```

- `<bucket>`은 기본 버킷(controller 설정 `backup.bucket`) 또는 이름 붙인 S3 저장소다. 로컬 위치는 서버의 `local_path`(기본 `/backup`) 아래에 둔다. 위치별 규칙은 [backup-redesign.md](backup-redesign.md) 8장, 파일백업은 [conf-backup-redesign.md](conf-backup-redesign.md) 6장.

`manifest.json` 항목(`api.Manifest`):
- `backup_id`, `env`, `hostname`, `engine`, `engine_version`·`server_version`, `tool`/`tool_version`
- `kind`(auto·manual), `method`(logical·physical), `level`(full·incremental), 증분이면 `parent_id`·`from_lsn`·`to_lsn`, `note`
- `started_at`/`finished_at`, `position`(GTID·binlog 또는 oplog ts), `consistent`
- `parts[]`(조각 키·크기·sha256) 또는 mysqlsh 덤프와 checksum 사용 여부, `data_bytes`, `stored_bytes`, `compression`
- `config_sha256`·`config_key`·`conf_set`(그때의 파일백업 사본, 8.2), `copies`(위치별 사본과 삭제 기록)

**manifest는 모든 조각이 올라간 뒤 마지막에 올린다.** manifest가 없는 DB백업은 불완전한 것으로 본다. DB백업 데이터에는 비밀이 들어가지 않는다. 단, 애플리케이션 계정의 해시는 덤프에 포함된다.

**보존 주기**
- 자동 DB백업만 지운다. 수동 DB백업은 보존 대상이 아니고 사람이 지운다(`DELETE /v1/backups/{id}`, prod는 admin).
- S3: controller가 서버·엔진별 설정(7.4.1)의 GFS(기본: 일 7, 주 4, 월 12)로 삭제 대상을 계산해 지운다(D9). 물리 증분은 **사슬 단위**로 남긴다([backup-redesign.md](backup-redesign.md) 5.2).
- 로컬: 최근 `local_keep`개 사슬, 용량 상한 `local_max_gb`(0=없음). agent가 DB백업 뒤 스스로 지우고 기록을 다시 보고한다. 사람이 지우는 로컬 사본은 controller가 `backup_delete` Job으로 보낸다([backup-redesign.md](backup-redesign.md) 8.3, 16장).
- binlog와 oplog는 `binlog_days`(기본 **7일**) 보관한다. 남은 가장 오래된 DB백업보다 먼저 지우지 않는다.
- 구현 (M3)
  - controller 설정 `backup`(버킷)이 있으면 `retention_interval`(기본 24h)마다 돈다. `dbactl backup retention`으로 바로 실행할 수 있다(모든 env admin).
  - 정책 tz 기준 달력으로 각 일·ISO 주·월의 가장 최근 DB백업을 남기고, **가장 최근 DB백업은 항상** 남긴다. 실패한 DB백업의 조각은 24시간 뒤 지운다.
  - 삭제 순서: `manifest.json`을 먼저 지워 반쯤 지워진 DB백업이 DB복구 대상이 되지 않게 하고, 나머지 조각을 지운 뒤 기록을 `deleted`로 바꾼다. 감사 로그를 남긴다.
  - binlog: 업로드 시각이 `binlog_days`보다 오래되었고 **남은 가장 오래된 DB백업의 시작보다 앞선** 파일만 지운다. 그 DB백업의 server_uuid 경로에서 그 DB백업의 binlog 파일 이후는 지우지 않는다.
  - oplog(M4): 같은 규칙이다. 그 DB백업의 replicaSetId 경로에서 `oplog_ts` 이후 항목을 담은 조각은 지우지 않는다.
  - 같은 주기에서 파일백업 사본(8.2), 진단 수집 묶음(8.3)의 보존과 `storage_usage` 기록도 돈다.
  - 지표: `dba_controller_retention_last_run_timestamp_seconds`, `dba_controller_retention_last_run_success`, `dba_controller_retention_deleted_total{kind}`.
- 안전장치로 S3 Lifecycle을 둔다: 최대 400일, 미완료 multipart는 7일 뒤 정리. 필요하면 Object Lock(Governance)을 쓴다.

**검증**
- MySQL은 mysqlsh `checksum`, MongoDB는 업로드할 때 sha256을 계산한다.
- `restore_test` Job을 주 1회 예약한다. 성공하면 `backups.verified_at`을 갱신하고, 걸린 시간을 `dba_restore_duration_seconds`로 내보낸다. **실제 RTO가 목표를 넘으면 알림**을 보낸다.
- 구현 (M5, 절차는 `docs/operations.md`)
  - params `{"engine", "source_host", "source_env", "backup_id", "until", "threads"}`. `backup_id`가 비어 있으면 **controller가 Job을 만들 때**(운영자·일정 모두) 원본의 가장 최근 성공한 일관 DB백업으로 채운다. 일정 실행 때 DB백업이 없으면 그 회차는 `skipped`로 남긴다.
  - 대상(시험 서버)은 원본과 달라야 한다. **처음에는 new-host**(애플리케이션 데이터가 있으면 거부)로 DB복구하고, 성공하면 agent가 `restore-test-<engine>.json`을 남긴다. 그다음부터는 in-place로 restore_test가 넣은 데이터만 교체하고, 옆으로 옮긴 이전 디렉터리는 바로 지운다. 확인 없이 데이터를 바꾸는 Job이므로 시험 서버 외에는 쓰지 않는다.
  - 검증은 DB복구 자체의 확인(MySQL `checksum`·GTID 포함, MongoDB 조각 sha256)과 DB복구 뒤 확인(접속, exporter)이다. 측정 시간은 데이터 받기부터 DB복구 뒤 확인까지이며, 결과에 `seconds`, `gb_per_hour`, `rto_target_seconds`(8.1 표, 원본 데이터 크기 기준), `rto_exceeded`를 담는다.
  - 성공하면 controller가 그 DB백업의 `verified_at`을 기록하고(감사 로그 `backup.verified`), 목표를 넘었으면 Slack 경고를 보낸다.

### 8.1 RPO/RTO 기본 목표 (논리 DB백업 기준)

| 항목 | MySQL (mysqlsh) | MongoDB (mongodump) |
|---|---|---|
| 전체 DB백업 | 매일 1회 (03:00 KST 기본) | 매일 1회 |
| **RPO** | **5분 이하** (binlog 수집) | **5분 이하** (oplog 수집) |
| PITR 가능 기간 | 최근 7일 | 최근 7일 |
| **RTO, 500GB 이하** | **4시간 이하** | **4시간 이하** |
| **RTO, 500GB~1TB** | **8시간 이하** | **12시간 이하** |
| **RTO, 1~3TB** | **24시간 이하 (best effort)** | **24시간 이상 걸릴 수 있음 (best effort)** |
| 장기 보관 | 주 4개, 월 12개 | 주 4개, 월 12개 |
| DB복구 검증 | 주 1회 restore_test | 주 1회 restore_test |

- **논리 DB복구는 데이터를 다시 적재하고 인덱스를 다시 만들기 때문에 물리 DB복구보다 수 배 느리다.** 위 수치는 출발점이다. M3와 M4의 restore_test에서 실제 처리량(GB/시간)을 측정해 확정한다.
- **1TB를 넘는 DB의 RTO를 줄이는 현실적인 방법은 이중화 계획**이다. replica를 승격하면 RTO가 분 단위가 된다. 이중화 전까지 큰 DB는 best effort라는 점을 서비스 담당자와 합의해야 한다.
- **결정(Q10)**: restore_test로 실제 처리량(GB/시간)을 측정한 뒤, 1TB를 넘는 DB는 그 실측 RTO와 "best effort"를 서비스 담당자와 문서로 합의한다. 그런 DB가 있는 서비스는 이중화(11.2) 일정을 서비스별로 따로 잡는다.
- 전제 조건: 데이터 볼륨 gp3 처리량은 load 속도에 직접 영향을 준다(권장 500MB/s 이상). install의 사전 확인에서 경고한다.

### 8.2 엔진 설정 파일 이력 (M6)

> M6의 엔진 설정 파일 이력은 **파일백업**으로 넓어졌다(v0.5.29~v0.5.35, 메뉴 "파일백업"). 상세 설계와 단계별 구현 메모는 [conf-backup-redesign.md](conf-backup-redesign.md). 여기에는 다른 장과 이어지는 부분만 적는다.

목적: 서버의 설정 파일을 보관하고 언제 무엇이 바뀌었는지 추적한다. DB복구할 때 "그 DB백업을 뜰 때의 설정"을 찾을 수 있게 한다.

- **대상**: 설치된 패키지의 conf 파일(`catalog.ConfFiles`: 엔진, exporter, datadog-agent, dba-agent, 모니터링 서버의 prometheus·alertmanager·grafana)과 정책의 추가 경로(`/etc/` 아래). 비밀 파일(`/etc/dba-agent/secrets/*`, keyFile, TLS 키)은 넣을 수 없다([conf-backup-redesign.md](conf-backup-redesign.md) 3장).
- **정책**: 서버마다 하나(`conf_policies`, 기본 **꺼짐**). 확인 주기 1~60분(기본 5분), 보존(기본 400일·파일마다 최소 10개), 알림, 패키지 빼기·추가 경로·추가로 가릴 키, 파일별 규칙, 저장 위치(S3·로컬·둘 다, 로컬 보존 개수·용량 상한). agent는 1분마다 정책(`GET /v1/agents/{id}/conf-policy`)을 받는다. agent.yaml `config_every`는 0이 아니면 주기를 덮어쓰는 시험용 값이다.
- **비교와 사본**: agent(`internal/agent/configwatch`)가 주기마다 파일을 읽어 비밀을 가린 내용의 sha256을 직전과 비교하고, 바뀌면 `history/<ts>-<sha8>.json` 사본을 남긴 뒤 outbox로 controller에 보고한다(`POST /v1/agents/{id}/config-changes`, controller가 `conf_copies`에 기록). 하루 1회 `current.json`을 다시 써서 S3 Lifecycle이 마지막 사본을 지우지 않게 한다. 상태는 `/var/lib/dba-agent/config-watch.json`.
- **비밀 가리기**: 형식(ini·yaml·env·text)별로 비밀 조각(기본 `password`·`secret`·`token`·`api_key`)이 든 키의 값을 `***`로 바꾼다. 비밀 값만 바뀐 것은 변경으로 잡지 않는다(D8). 파서·diff는 agent와 controller가 같은 `internal/configfile`을 쓴다.
- **S3 경로**: 엔진 설정 파일(my.cnf, mongod.conf)은 M6 때 경로 `backups/<env>/<host>/<engine>/config/<파일 이름>/`를 그대로 쓰고, 그 밖의 파일은 `backups/<env>/<host>/conf/<package>/<file-id>/`에 둔다(8장 레이아웃). 로컬 위치는 정책의 로컬 경로 아래.
- **Job 귀속**: Job이 도는 동안 그 Job이 건드리는 패키지를 묶어 두고, **Job이 끝날 때 한 번 더 비교**한다. 그래서 Job이 바꾼 파일은 주기를 기다리지 않고 그 Job id로 남는다.
- **변경 알림**: controller가 앞뒤 사본으로 옵션 단위 diff를 만들어 감사 로그 `config.changed`를 남긴다. Slack은 **직접 수정**(Job 없이 바뀐 것)만, 서버마다 1분 묶음으로 보낸다(9.6). 처음 사본(`initial`)은 감사 로그만.
- **DB백업과 연결**: DB백업 manifest에 그때의 엔진 설정 사본(`config_sha256`·`config_key`)과 파일 묶음(`conf_set`)을 남긴다. 정책이 꺼진 서버는 DB백업 때 그 엔진의 파일만 사본을 남긴다. 보존 중인 DB백업이 가리키는 사본은 지우지 않는다.
- **수동 파일백업·복원**: `conf_backup` Job(메모 필수, 보존 없음), `conf_restore` Job(가린 값은 지금 파일 값으로 채움, 검사·재시작·실패 시 롤백). 서버 수정 확인 화면의 "변경 전 파일백업"은 change 첫 단계 `conf_backup`이다([conf-backup-redesign.md](conf-backup-redesign.md) 13, 14.6).
- **보존**: S3 사본은 controller 일일 보존 주기(8)가 지운다(감사 로그 `retention.config`, 지표 `dba_controller_retention_deleted_total{kind="config"}`). 로컬 사본은 controller가 정해 `conf_delete` Job으로 지운다(로컬 개수·`local_max_mb`). 파일마다 가장 최근 사본, 수동 사본은 남긴다.
- **API·dbactl**: 운영자 API `GET /v1/config/history|show|diff`, `GET /v1/conf/files`, `GET|POST /v1/conf/backups`, `DELETE /v1/conf/backups/{id}`, `POST /v1/conf/restores`, `GET|PUT /v1/conf-policies`. dbactl `conf`(별칭 `config`): `history|show|diff`(`--engine` 또는 `--path`), `files`, `policy show|set|apply|file`, `backup run|list|show|delete`, `restore`.
- 범위 밖: 파일 값과 실행 중인 값(`SHOW GLOBAL VARIABLES`, `getParameter`)의 차이 비교. 설정 값을 바꿔 적용하는 것은 `config_apply`(v0.5.74, [config-apply.md](config-apply.md))다.

### 8.3 진단 수집 (M8)

상세 설계는 [diag.md](diag.md). RainGauge를 흡수한 기능이다(D23).

- **트리거**: agent가 서버·엔진별 정책(`diag_policies`, 기본 꺼짐)을 1분마다 받아, `interval_sec`(기본 1초)마다 트리거 값을 읽는다. 값: MySQL `performance_schema.global_status`의 변수(초당 차이 가능), `SHOW REPLICA STATUS`의 지연, MongoDB `serverStatus` 점 경로, `/proc/stat` CPU. `cycles`번 연속 넘으면 수집하고 `cooldown_sec`(기본 300초) 쉰다. 시간당 최대 `max_per_hour`(기본 4).
- **수집**: `run_time_sec`(기본 30초) 동안 1초마다 processlist·global status·lock 대기·InnoDB 트랜잭션(MySQL), serverStatus·currentOp·top(MongoDB), `/proc` 지표를 쓴다. 시작·끝에 variables, InnoDB status·mutex, replica status, buildInfo·hostInfo·replSetGetStatus 등. mysql·mongosh 클라이언트와 pt-stalk는 쓰지 않는다. 파일 이름과 `TS` 구분 형식은 pt-stalk와 같다.
- **안전장치**: 동시 1개, 상태 디렉터리 여유 1GiB·10% 이상, 압축 전 200MiB 상한, 인스턴스 잠금 없음.
- **저장**(v0.5.68, D6에서 바꿈): tar.gz(sha256)를 보고에 실어 outbox로 보내고, controller가 풀어 ClickHouse `dba_logs_<env>`의 `diag_bundles`(원본)와 `diag_sessions`·`diag_status`·`diag_os`(구조화 행)·`diag_captures`에 넣는다. 메타DB에는 정책만. ClickHouse가 없으면 서버진단은 꺼진다. 그전(v1.1)에는 메타DB `diag_blobs`였다. 묶음 하나는 압축 16MiB(넘으면 agent가 큰 반복 파일부터 뺌), 전체는 `diag.max_total_gib`(기본 100GiB, v1.1은 20GiB, 넘으면 오래된 것부터 지움). controller가 멈춰 있으면 agent outbox에 최대 10개·500MiB까지 묶음을 둔다.
- **보존**: 받을 때 `keep_days`(기본 30일, v1.1은 14일)로 `expire_at`을 정하고 ClickHouse TTL이 지운다. 전체 상한은 받을 때 확인한다.
- **보기**: controller가 ClickHouse에서 묶음을 읽어 검증한 뒤 캐시에 안전하게 풀고(링크·경로·크기 거부) 파일 원문·검색·내려받기를 준다. 표·그래프 같은 해석은 v0.5.68에서 지웠다(분석 시스템의 몫). 웹 메뉴 "서버진단", dbactl `diag`.
- **권한**: 목록은 viewer. prod 상세(쿼리 원문)·검색·다운로드는 operator 이상, 처음 열 때 감사 `diag.view`. dev·stg 상세는 viewer. 수동 수집·정책은 operator, prod 수집 삭제는 admin.

---

## 9. 메트릭 (Prometheus 직접 운영)

### 9.1 모니터링 서버
- **별도 EC2**(AL2023)에 Prometheus, Alertmanager, Grafana를 둔다. controller와 분리해서 서로의 장애가 서로에게 번지지 않게 한다. 1대가 prod/stg/dev를 모두 수집하고 `env` 라벨로 구분한다.
- 패키지는 rpmbuilder로 만들고, **이 서버에도 dba-agent를 설치**한다.
- 설정 파일은 `deploy/monitoring/`에 있고, 설치 절차는 `docs/deploy-monitoring.md`에 있다. 규칙은 `promtool test rules`로 단위 테스트하고, `test/linux/run.sh monitoring`이 실제 Prometheus·Alertmanager·Grafana 컨테이너로 수집까지 확인한다.
- 패키지는 rpmbuilder의 `prometheus313`, `alertmanager0`, `grafana13`, `node-exporter1`이다.
- 보존 기간: 로컬 TSDB 30일(기본). 장기 보관은 Thanos(선택, v0.5.78, [metrics-longterm.md](metrics-longterm.md)): 켜면 로컬 15일, 버킷에 원본 90일·5분 1년·1시간 3년.
- 크기 추정: 서버 1대당 시계열 약 3~5천 개. 100대 기준 메모리 8GB, 디스크 100GB 수준에서 시작한다.

### 9.2 수집 대상
- **exporter**: node_exporter(9100), mysqld_exporter(9104), mongodb_exporter(9216), postgres_exporter(9187, job `postgres`), windows_exporter(9182), sql_exporter(9399).
- **agent `/metrics`** (`metrics_listen`, 기본 `:9900`):
  - M2에 구현: `dba_agent_info{version}`(env·hostname은 http_sd 대상 라벨로 붙음), `dba_agent_controller_connected`, `dba_agent_controller_last_contact_timestamp_seconds`, `dba_job_total{type,state}`, `dba_agent_cert_expiry_timestamp_seconds`, Go·process 기본 지표.
  - M3에 구현: `dba_backup_last_success_timestamp_seconds{engine}`, `dba_backup_duration_seconds{engine}`, `dba_backup_bytes{engine}`(마지막 성공 DB백업 기준, agent 재시작 후에도 유지), `dba_pitr_lag_seconds{engine}`(7.4, 7.8. M4에서 `engine` 라벨 추가).
  - M5에 구현: `dba_restore_duration_seconds{engine,source}`, `dba_restore_rto_target_seconds{engine,source}`, `dba_restore_last_success_timestamp_seconds{engine,source}`(시험 서버 agent, `source`는 DB복구한 DB백업의 원본 호스트, agent 재시작 후에도 유지).
  - M6: `dba_config_last_check_timestamp_seconds{engine}`(엔진 설정 파일 비교가 마지막으로 성공한 시각), `dba_config_last_change_timestamp_seconds{engine}`(8.2).
  - M8: `dba_diag_captures_total{engine,trigger,result}`, `dba_diag_last_capture_timestamp_seconds{engine}`, `dba_diag_trigger_up{engine}`(8.3).
  - 설계에 있었으나 만들지 않은 것: `dba_s3_upload_bytes_total`.
  - 포트를 열지 못해도 agent는 멈추지 않는다(로그만 남김). Prometheus에서 대상이 down으로 보인다.
- **controller Prometheus 리스너** (`prometheus.listen`, 예 `:9443`; 비어 있으면 꺼짐):
  - controller 서버 인증서로 TLS를 쓰고(Prometheus는 `ca.crt`로 검증), 클라이언트 인증서 대신 **bearer 토큰**(`prometheus.token_file`, 0600, 32자 이상)을 확인한다. agent 리스너(mTLS)와 포트를 나눠서 agent 인증서 체계를 건드리지 않는다.
  - `GET /metrics`: `dba_controller_info{version}`, `dba_controller_agents{env,status}`(online/offline), `dba_controller_jobs{state}`(끝나지 않은 Job), `dba_controller_store_up`(메타데이터 DB 응답), Go·process 기본 지표. 보존 주기 지표는 8의 구현 메모 참고.
- **대상 탐지**: Prometheus `http_sd_configs`가 같은 리스너의 `GET /sd/v1/targets?type=agent|node_exporter|mysqld_exporter|mongodb_exporter`를 읽는다.
  - 대상 목록은 agent 인벤토리(3.2)에서 만든다. `agent`는 인벤토리의 metrics 포트, exporter는 설치된 것만 넣는다(멈춰 있어도 넣어서 down으로 보이게 한다).
  - 주소는 **controller가 본 heartbeat의 출발지 IP**(`agents.address`)다. hostname이 DNS에 없어도 되고, NAT·프록시 없이 같은 VPC에 있다는 가정이다. 주소가 아직 없으면 hostname을 쓴다. `dbactl agent get`에 보인다.
  - 라벨: `instance`(=hostname, IP가 바뀌어도 대시보드·알림이 이어지게), `hostname`, `env`, `agent_id`. 처음 설계한 engine·major·role·cluster_id 대상 라벨은 넣지 않았다(엔진은 exporter 종류와 agent 지표의 `engine` 라벨로 구분한다).
  - agent 지표에는 env·hostname 라벨을 넣지 않는다. 대상 라벨과 겹치면 Prometheus가 `exported_env`처럼 이름을 바꾸기 때문이다.

### 9.3 기본 알림 (Alertmanager → Slack)

규칙은 `deploy/monitoring/rules/dba.yml`에 있고 `promtool test rules`(`deploy/monitoring/tests`)로 시험한다. 등급은 대부분 `env="prod"`이면 critical, 그 외 warning이다. Alertmanager는 prod critical과 controller 알림을 prod 채널로, 나머지를 기본 채널로 보내고, agent down일 때 같은 호스트의 exporter down은 억제한다. PITR 규칙은 `engine` 라벨로 나뉜다(`unless on(instance, engine)`).

| 알림 | 조건 | 등급 |
|---|---|---|
| `DBAControllerDown` / `DBAControllerStoreDown` | controller 리스너 down / 메타DB 응답 없음, 3분 | critical |
| `DBAServiceDiscoveryFailing` | http_sd 실패, 10분 | warning |
| `DBAAgentDown` / `DBAAgentControllerDisconnected` | agent `/metrics` down 5분 / controller 연결 끊김 10분 | prod critical, 그 외 warning |
| `DBAAgentCertExpiring` | agent 인증서 14일 안에 만료 | prod critical, 그 외 warning |
| `DBAExporterDown` | node·mysqld·mongodb·postgres·windows·mssql exporter down 5분 | prod critical, 그 외 warning |
| `DBADiskUsageHigh` | 디스크 사용률 85% 이상 10분 | prod critical, 그 외 warning |
| `DBABackupMissing` / `DBABackupNever` | 26시간 동안 DB백업 성공 없음 / PITR 수집은 도는데 성공 기록이 26시간 없음 | prod critical, 그 외 warning |
| `DBAPITRLagHigh` | `dba_pitr_lag_seconds > 900` (RPO 5분의 3배), 5분 | prod critical, 그 외 warning |
| `DBARestoreRTOExceeded` / `DBARestoreTestStale` | restore_test 시간이 8.1 목표 초과 / 8일 넘게 restore_test 성공 없음 | warning |
| `DBAConfigCheckStale` | `dba_config_last_check_timestamp_seconds`가 30분 넘게 갱신 안 됨 | warning |

- Job 실패, agent 오프라인 같은 controller만 아는 사건은 9.6이 보낸다.
- **Slack 메시지는 색 막대 + 제목 + 본문이다.** 이모지·아이콘·이미지를 넣지 않는다. 막대는 critical 빨강·warning 주황·해결 초록, 제목은 `[FIRING][PROD] DBAAgentDown (1)`, 해결되면 `[RESOLVED]…`, 본문은 알림마다 규칙의 summary 한 줄이고 서버 이름·값은 칩(인라인 코드)으로 보인다(`deploy/monitoring/alertmanager.yml`, `rules/dba.yml`).
- 처음 설계한 "덤프 중 영향"(MySQL history list length 급증, MongoDB oplog 기간 < 덤프 시간) 규칙은 없다. MongoDB는 oplog 기간이 모자라면 mongodump가 실패해 DB백업 실패로 알린다(7.8).

### 9.4 네트워크
- Security Group:
  - DB 서버: 모니터링 EC2에서 9900(agent), 9100·9104·9216(exporter)으로 들어오는 연결만 허용한다.
  - controller: 모니터링 EC2에서 9443(Prometheus 리스너)만 허용한다. 8443(agent)은 DB 서버와 모니터링 EC2에서 허용한다. 웹 UI 포트(예 8444)는 운영자 대역에서만 허용한다(2.1).
  - 모니터링 EC2: 3000(Grafana)은 DBA 접속 대역에서만 허용한다. 9090·9093은 열지 않는다(SSH 터널 사용).

### 9.5 Datadog (중복 수집)
- Datadog agent(`datadog-agent7`)는 **Prometheus와 별도로 같은 지표를 수집**한다.
- **dba-agent의 범위**([package-view.md](package-view.md) 2.2)
  - datadog-agent 패키지의 설치·업그레이드를 서버 수정·롤아웃으로 한다.
  - API 키는 controller vault에 하나(`global_secrets`, `dbactl datadog key set`), site는 controller 설정 `datadog.site` 하나다. agent는 설치·업그레이드 Job 동안만 키를 받아 `datadog.yaml`을 쓴다.
  - Datadog용 DB 계정과 `conf.d` 설정은 만들지 않는다(3.5.2). DB 지표 수집을 켜려면 사람이 계정과 `conf.d`를 둔다.
- **DB 부하 관리** (DB 수집을 켤 때)
  - exporter와 Datadog이 각각 접속하므로 수집 쿼리가 두 배가 된다.
  - 수집 주기는 Prometheus 30초, Datadog 15초(기본)로 둔다. 무거운 수집기는 한쪽에서만 켠다.
  - 계정마다 `max_user_connections 3`.

### 9.6 controller 알림 (Slack 직접 전송)
Prometheus 지표로 알 수 없고 controller만 아는 사건은 controller가 Slack incoming webhook으로 바로 보낸다.

| 사건 | 등급 (prod는 warning → critical) |
|---|---|
| Job FAILED | warning |
| Job EXPIRED (not_after까지 시작 못 함, agent 오프라인 등) | warning |
| 예약 run halted / skipped / denied | warning |
| 변경(change)·롤아웃이 실패·취소·거부됨, 자동 마이너 업그레이드가 멈춤 | warning |
| 자동 DB백업 실패, 보존 주기 실패, 로컬 DB백업·파일백업 사본이 용량 상한을 넘은 채 남음 | warning |
| agent 오프라인 (`offline_after`, 기본 5분 heartbeat 없음) / 다시 연결 | warning / info |
| agent 인증서가 14일 안에 만료되는데 갱신 안 됨 (하루 1회) | warning |
| 운영자의 `secret get` | warning |
| prod 데이터를 stg/dev로 DB복구하는 Job 생성 | warning |
| vault rekey / 키 DB백업 | warning / info |
| 파일백업: 직접 수정한 파일(8.2). 정책의 알림 수준, 서버마다 1분 묶음 | info / warning |
| 진단 수집(트리거). 정책 `notify: info`일 때, 서버마다 10분 묶음 (M8, 8.3) | info |
| 수동 패키지 변경: 인벤토리의 추적 패키지(`catalog.TrackedPackages`)가 설치·업그레이드·삭제됐는데 그 사이 그 서버에서 패키지 Job(install·update·engine_remove·major_upgrade·restore·exporter·tool·agent_update·mssql_install·mssql_patch)이 돌지 않음. 감사 로그 `package.changed`는 Job이 한 변경까지 모두 남긴다(`by: manual`·`job`, `job_ids`, `changes`). 아무 패키지도 없는 보고는 읽기 실패로 보고 비교하지 않는다 | prod warning (critical로 올리지 않음), 그 밖 info |

- 메시지는 색 막대 + 제목 + 본문이다(이모지·아이콘·이미지 없음, 9.3과 같음). 막대는 등급 색(critical `#B42318`, warning `#E0A100`, info `#1F5FBF`), 제목은 `[등급][env] <무슨 일>`(예 `[CRITICAL][prod] agent 연결 끊김`, env가 없으면 `global`), 본문은 줄을 나눈 한글이다. 첫 줄은 무슨 일인지 한 문장, 다음 줄부터 `항목: 값`을 한 줄에 하나씩(서버, 실행, 원인, 시각 등), 할 일이 있으면 마지막 줄 `조치:`(controller가 스스로 하는 일은 `처리:`). 값은 칩으로 보인다. 예:

  ```
  agent 연결이 끊겼습니다.
  서버: `db-prod-01`
  끊긴 시간: `5m0s`
  마지막 연결: `2026-12-30 14:02 KST`
  ```

  조사는 값 뒤가 아니라 고정된 낱말에 붙인다(값 뒤에는 받침과 상관없는 `의`·`에서`·`에`만). Slack attachment 하나(`color`·`title`·`text`, `mrkdwn_in: text`)로 보내고, 알림 미리보기(`fallback`)와 요약 입력은 칩 없는 한 줄 `[등급][env] 제목: 첫 줄 / 서버: … / …`이다. 알림 이력은 칩 없는 여러 줄로 남고(웹은 줄을 그대로, `dbactl alert list`는 한 줄로 보임). 스레드의 요약 답글은 글자만 쓴다.
- 케이스별 모양은 `go run ./test/slack -dry`로 보고, `-channel <채널 또는 사용자 ID>`(환경 변수 `DBA_SLACK_BOT_TOKEN`의 bot token)나 `-webhook`(환경 변수 `DBA_SLACK_WEBHOOK`)으로 실제로 보내 본다. 토큰과 URL은 출력하지 않는다.
- 채널: `slack.webhooks_file`(0600 YAML)에 `default`, `prod`, `stg`, `dev`별 webhook URL을 둔다. env 키가 없으면 default로 보낸다. URL은 비밀이므로 로그에 남기지 않는다.
- 전송은 큐(1000건)에 넣고 별도 goroutine이 초당 1건씩 보낸다. 실패하면 3회 재시도하고, 큐가 차면 버리고 개수를 로그로 남긴다. Slack 장애가 controller를 느리게 만들지 않는다.
- 오프라인 상태는 `agents.offline_since`에 기록한다. 조건부 UPDATE로 표시하므로 controller를 재시작하거나 여러 대 띄워도 알림은 상태가 바뀔 때 한 번만 간다. heartbeat가 오면 지우고 다시 연결 알림을 보낸다. `dbactl agent list`의 STATUS에 보인다.
- 감시 주기는 `monitor_interval`(기본 30초). 같은 주기로 not_after가 지난 PENDING Job을 EXPIRED로 바꾼다.
- **알림 이력**: controller가 보내는 알림마다 메타DB `alert_log`에 1행을 남긴다. 큐에 넣기 전에 `queued`로 쓰고, 전송이 끝나면 결과로 바꾼다.
  - 결과: `sent`(보냄), `failed`(재시도까지 실패), `dropped`(큐가 차서 버림), `no_channel`(그 env의 webhook도 default도 없음), `off`(Slack 설정이 없어 기록만 함), `muted`·`grouped`(알림 조절로 보내지 않음, 9.7). `queued`로 남은 행은 controller가 보내기 전에 멈춘 것이다.
  - 채널은 쓴 webhook 키(`prod`, `default` 등)만 적는다. URL은 적지 않고, 오류 문구에서도 지운다. 4xx 응답(429 제외)은 재시도하지 않는다.
  - controller 로그에도 보낸 알림마다 한 줄(`slack notification sent`), 실패마다 오류 한 줄(`slack notification failed`)을 남긴다. 큐가 차서 버린 것은 개수로 남긴다(`slack queue full`).
  - 보존 주기가 90일 지난 행을 지운다(`api.AlertKeepDays`).
  - 보는 곳: 웹 '알림 이력'(`/alerts`, [webui.md](webui.md) 6.13), `dbactl alert list`, `GET /v1/alerts?env=&severity=&status=&q=&since=&until=&before=&limit=`. env가 있는 행은 그 env의 viewer 이상만, 전역 행(env 없음)은 역할이 하나라도 있으면 본다.
  - 기록을 못 쓰면(메타DB 장애) 경고 로그를 남기고 알림은 그대로 보낸다. Prometheus(Alertmanager) 알림(9.3)은 여기에 없다.
  - 서버가 있는 알림은 `host`를 함께 남긴다. bot token 방식(`slack.bot_channels`)이면 보낸 메시지의 채널 ID·`ts`도 남기고, 그 스레드에 알림 요약을 붙인다([log-collection.md](log-collection.md) 10.1).
- Prometheus의 "agent 끊김"(9.3, `DBAAgentDown`·`DBAAgentControllerDisconnected`)은 이 알림과 일부 겹치는 중복 경로다. controller 자체가 죽은 경우는 Prometheus가 알린다(`DBAControllerDown`).

### 9.7 알림 조절 (종류별 켜기·끄기, 최소 등급, 반복 묶기)
알림 종류가 많아 Slack이 시끄러워지지 않도록, controller 알림(9.6)을 보내기 전에 env마다 정한 규칙으로 거른다. Alertmanager 알림(9.3)은 대상이 아니다(Alertmanager의 silence·route로 조절).

- **종류 키**: controller 알림마다 고정 키가 있다(예 `agent.offline`, `replica.lag`, `backup.auto_failed`, `config.hand_edit`). 키와 제목·기본 등급은 코드의 표(`server/alert_kinds.go`)에 있고 `dbactl alert kinds`, `GET /v1/alerts/kinds`로 본다. 알림 이력에도 `kind`를 남긴다.
- **규칙**: 메타DB `alert_rule`(env, kind, enabled, repeat_sec, min_severity, updated_by, updated_at). env는 `prod`·`stg`·`dev`, env 없는 알림은 `global`. kind `*` 행은 그 env의 기본값(최소 등급, 기본 반복 묶기)이다. 규칙이 없으면 켜짐·최소 등급 info·반복 묶기 30분이다.
- **거르는 순서** (prod warning → critical로 올린 뒤의 등급으로):
  1. 등급이 그 env의 최소 등급보다 낮으면 보내지 않는다 → 이력 `muted`.
  2. 그 env에서 종류가 꺼져 있으면 보내지 않는다 → `muted`. **prod critical도 끌 수 있다**(끈 기록은 감사로그에 남음).
  3. 반복 묶기: 같은 env·종류·대상의 알림을 묶기 시간 안에 이미 보냈으면 보내지 않는다 → `grouped`. 대상은 종류마다 다르다: 서버(agent 연결), 서버+엔진(복제, DB백업), 서버+실행 종류(실행 실패·만료), 서버+파일(직접 수정), 서버+바뀐 내용(수동 패키지 변경), 로그 출처, 예약, 롤아웃. 전환·패치·설치처럼 한 번뿐인 일은 실행 ID가 대상이라 묶이지 않는다. 앞서 보낸 것보다 등급이 높은 알림은 묶지 않고 보낸다.
  4. **묶인 마지막 알림은 묶기 시간이 끝나면 보낸다**(감시 주기마다 확인). 본문 끝에 `발생: <시각>`과, 더 있었으면 `같은 알림: 지난 <시간> 동안 <N>건 더`를 붙인다. 문제와 회복(agent 끊김·연결, 복제 이상·회복, 복제 지연·회복, 로그 출처 이상·회복)은 짝이라, 나중 것이 오면 기다리던 앞의 것은 버린다. 그래서 Slack의 마지막 알림이 실제 마지막 상태가 된다(묶기 시간만큼 늦을 수 있음).
- 반복 묶기 시간은 0(묶지 않음) 또는 1분~30일. 화면과 Slack은 30분·6시간·1일·1주일을 고르게 하고, `dbactl`은 `90m`·`2d`처럼 아무 값이나 받는다. 종류별 값이 없으면 env 기본값(`*`), 그것도 없으면 30분이다.
- 묶기 상태(마지막으로 보낸 시각·등급, 그 뒤 건수, 기다리는 마지막 알림)는 controller 메모리에 둔다. controller를 다시 시작하면 처음부터 센다: 알림이 한 번 더 갈 수 있고, 기다리던 알림은 Slack으로 가지 않고 알림 이력에만 남는다.
- `muted`·`grouped` 알림은 Slack으로 가지 않고 요약(L5)도 하지 않지만 알림 이력에는 남는다. 웹 알림 이력과 `dbactl alert list --status muted|grouped`로 본다.
- **바꾸는 곳**: 웹 관리 › 얼럿설정(`/alerts/rules`), `dbactl alert rule list|set|reset`, `GET·PUT /v1/alerts/rules`. 그 env의 operator 이상(global은 아무 env의 operator 이상)이 바꾸고, 바꿀 때마다 감사로그 `alert_rule.put`(이전 값·새 값)이 남는다.

  ```
  dbactl alert rule set --env dev --kind '*' --min-severity warning   # dev는 warning 이상만
  dbactl alert rule set --env prod --kind replica.lag --repeat 6h      # 복제 지연은 6시간에 한 번
  dbactl alert rule set --env stg --kind config.hand_edit --off        # stg 직접 수정 알림 끄기
  dbactl alert rule reset --env stg --kind config.hand_edit            # 기본값으로
  ```

- **Slack 메시지에서 바꾸기**: `slack.socket_mode: true`이고 vault에 app-level token(`slack.app_token`, `xapp-…`, scope `connections:write`)이 있으면, 메시지마다 "반복 묶기" 목록(30분 · 6시간 · 1일 · 1주일 · 이 종류 끄기)이 붙는다. 고르면 그 알림의 env·종류 규칙이 바뀐다.
  - Socket Mode: controller가 `apps.connections.open`으로 받은 wss 주소에 **나가는 연결**을 연다(인바운드 포트 없음, `HTTPS_PROXY`를 따름). Slack이 보내는 봉투마다 3초 안에 `envelope_id`로 응답하고, 끊기면 다시 연결한다. WebSocket은 표준 라이브러리로 구현한다.
  - 채널의 누구나 바꿀 수 있다(사용자 연결 없음). 감사로그 `alert_rule.put`의 행위자는 `slack:<사용자 ID>`, params에 `via: slack`, Slack 사용자 이름, 알림 ID를 남긴다.
  - 바꾼 뒤 그 메시지의 스레드에(bot token) 또는 `response_url`로(webhook) 무엇을 누가 바꿨는지(종류, env, 반복 묶기, 바꾼 사람)를 줄을 나눠 남긴다. 꺼진 종류의 묶기 시간만 바꾸면 꺼진 채로 두고, 꺼져 있다고 적는다.
  - 목록이 붙은 메시지는 attachment 안의 blocks(제목·본문 section + 목록)로 보낸다. 색 막대와 미리보기(`fallback`)는 같다. Socket Mode가 꺼져 있으면 목록 없이 9.6 모양 그대로다.
  - app-level token은 웹·로그에 나오지 않고 `dbactl log secret set slack.app_token`으로만 넣는다.

---

## 10. 코드 구조 (Go 모노레포)

```
dbaagent/
├─ go.mod                       module: github.com/bylee5/dbaagent
├─ cmd/
│  ├─ dba-agent/                main
│  ├─ dba-controller/           main, -restore-keys
│  └─ dbactl/                   cobra, unix socket 클라이언트 (Linux 전용)
├─ internal/
│  ├─ api/                      공용 DTO (v1)
│  ├─ buildinfo/                버전 (ldflags로 주입)
│  ├─ catalog/                  rpmbuilder 저장소 ID·패키지·exporter·도구·conf 파일·메이저 경로 (공용)
│  ├─ configfile/               설정 파일 파서·비밀 가리기·옵션 diff (agent, controller 공용, 8.2)
│  ├─ diag/parse/               진단 수집 파일 파서 (controller가 씀, 8.3)
│  ├─ mycnf/                    MySQL 클라이언트 옵션 파일 읽기
│  ├─ oplog/                    oplog 조각 이름 규칙 (7.8)
│  ├─ s3store/                  S3·로컬 디렉터리 저장소 (s3test: 시험용 메모리 S3)
│  ├─ opclient/                 dbactl의 운영자 API 클라이언트 (3.3)
│  ├─ termpass/                 passphrase 입력
│  ├─ agent/
│  │  ├─ agent.go               조립, Job 처리기 등록(5.1), DB백업 스케줄러(backupsched.go), outbox, 파일 복원
│  │  ├─ client/                controller 통신 (mTLS, long-poll, 재시도, 인증서 갱신)
│  │  ├─ config/                agent.yaml
│  │  ├─ jobrunner/             상태 머신, bbolt 상태, 이어받기(agent_update)
│  │  ├─ inventory/             인벤토리, 저장소 최신 빌드
│  │  ├─ pkgmgr/                Provider 인터페이스, Dnf, NEVRA·rpmvercmp, 호환 판정(6.3)
│  │  ├─ pkgjobs/               pkg_versions, agent_update, exporter·도구·서비스·엔진 삭제, datadog-agent
│  │  ├─ engine/                엔진별 Job 분배, mysql/(mysqlsh, XtraBackup, binlog 수집), mongodb/(mongodump, oplog 수집)
│  │  ├─ major/                 메이저 업그레이드
│  │  ├─ bstore/                DB백업 저장 위치·조각 업로드·로컬 보존, backup_delete·backup_copy·storage_check·restore_cleanup
│  │  ├─ sourceproxy/           다른 env DB백업 읽기용 로컬 S3 프록시 (3.4)
│  │  ├─ configwatch/           파일백업 (8.2)
│  │  ├─ diag/                  진단 수집 트리거·수집기·묶기 (8.3)
│  │  └─ metrics/               agent /metrics
│  └─ controller/
│     ├─ server/                agent API·운영자 API·웹 핸들러, 예약 실행, 감시, 보존 실행, http_sd·/metrics
│     ├─ store/                 메타DB (MySQL, 시험용 메모리), migrations/ (바이너리에 내장, 기동 시 적용)
│     ├─ config/                controller.yaml
│     ├─ policy/                Job 타입과 환경별 권한(3.6)
│     ├─ change/                서버 수정 change 계획·유지관리 시간
│     ├─ retention/             보존 계산(GFS, binlog·oplog, 파일백업)
│     ├─ pki/                   내부 CA, 인증서 발급
│     ├─ vault/                 envelope 암호화(AES-256-GCM), file master key, export/rekey
│     ├─ notify/                Slack
│     ├─ web/                   웹 UI 템플릿·정적 파일
│     └─ webauth/               웹 비밀번호(argon2id)·TOTP
├─ deploy/                      systemd unit, agent.yaml·controller.yaml 예시, monitoring/(Prometheus·Alertmanager·Grafana 설정과 규칙 시험)
├─ packaging/                   dist.sh(릴리스 tarball), rpm/(dba-agent1, dba-controller1 spec)
├─ test/
│  ├─ e2e/                      controller(메모리 store, `DBA_TEST_MYSQL_DSN`이면 MySQL)·agent·메모리 S3로 흐름 시험, 화면 스크린샷
│  └─ linux/                    AL2023 컨테이너 시험(run.sh: pkgmgr·agentupdate·exporter·monitoring·mysql·mongodb·ops), 실습 환경(lab.sh)
└─ docs/
```

**주요 라이브러리**: aws-sdk-go-v2(S3만), go.mongodb.org/mongo-driver/v2, go-sql-driver/mysql, robfig/cron/v3, go.etcd.io/bbolt, prometheus/client_golang, spf13/cobra, filippo.io/age(키 백업), golang.org/x/crypto(argon2id), gopkg.in/yaml.v3, chromedp(스크린샷 시험), log/slog

**핵심 인터페이스**

```go
// internal/agent/jobrunner: Job 타입마다 처리기 하나. 상태 머신(5.2)의 PRECHECK·RUNNING·POSTCHECK에 대응한다.
type Handler interface {
    Precheck(ctx context.Context, j api.Job, p Progress) error
    Run(ctx context.Context, j api.Job, p Progress) (json.RawMessage, error)
    Postcheck(ctx context.Context, j api.Job, p Progress) error
}
// Resumer는 agent 재시작을 넘어 이어지는 처리기다(agent_update, 6.6): Checkpoint로 상태를 남기고 Resume으로 잇는다.

// internal/agent/engine: install·update·backup·restore는 params.engine으로 엔진별 처리기에 나눈다.
type ByEngine map[string]jobrunner.Handler

// internal/agent/pkgmgr: 패키지 관리자. Linux는 DnfProvider(6.1), Windows는 2차.
type Provider interface {
    EnsureRepo(ctx context.Context, repoID string) error
    Versions(ctx context.Context, repoID, name string) ([]NEVRA, error)
    Install(ctx context.Context, repoID string, pkgs ...NEVRA) error
    Downgrade(ctx context.Context, repoID string, pkgs ...NEVRA) error
    Installed(ctx context.Context, name string) (*NEVRA, error)
}
```

---

## 11. 로드맵

### 11.1 1차

M1~M8은 끝났다(마지막은 M8 D5 실습 검증, v0.5.40). M0 PoC ①은 S3 직접 출력(7.4), ③은 임시 사용자 방식(3.5.4)으로 정했다. 아래는 처음 정한 완료 기준이다.

| 단계 | 기간 | 완료 기준 |
|---|---|---|
| M0 설계 | 1주 | 이 문서 확정 + **PoC 3건**: ① mysqlsh의 S3 직접 출력과 Instance Role(IMDSv2) 자격증명. ② mysqlsh dump/load 처리량 측정(수백 GB 샘플로 3TB 추정). ③ mongorestore의 `admin.system.users` 처리 방식(3.5.4) |
| M1 골격 | 3주 | mTLS(내부 CA) 등록·heartbeat·Job 수령과 보고, controller API·scheduler·DB·PKI·vault, 환경 규칙(3.6), dbactl, Slack, controller EC2 배포 |
| M2 패키지·메트릭 | 2주 | DnfProvider, 호환표(D15), agent_update, node_exporter, 모니터링 EC2(Prometheus, Alertmanager, Grafana), http_sd, agent `/metrics` |
| M3 MySQL | 4주 | install(계정·escrow), update, mysqlsh dump, binlog 수집, restore(new-host / in-place / partial / PITR), 보존 주기 |
| M4 MongoDB | 4주 | rs0 install(keyFile, escrow), update, mongodump, oplog 5분 수집, restore와 PITR |
| M5 운영 강화 | 2주 | restore_test와 RTO 측정, 장애 상황 테스트(controller 중단 시 DB백업 계속 도는지 등), master key DB복구 연습, 문서화 |
| M6 설정 추적 | 1주 | `my.cnf`·`mongod.conf` 이력(8.2): agent configwatch(5분 비교, 하루 1회 `current.json`, 비밀 가리기), S3 `config/` 레이아웃, controller 변경 보고·옵션 diff·Slack·감사 로그, history 400일 보존, manifest `config_sha256`, dbactl `config history|show|diff`, 지표·알림, e2e |
| M7 웹 UI | 3주 | controller HTTPS 리스너, 자체 계정(ID·비밀번호 + TOTP, D19)과 `dbactl web user`, 역할 매핑(3.3). 화면: agent·인벤토리, Job 목록·진행률·로그, DB백업 목록과 PITR 가능 범위, 설정 이력·diff(8.2), 백업정책·스케줄, 감사 로그. Job 생성(install·update·backup·restore·restore_test)은 dbactl과 같은 권한·`confirm` 규칙. 비밀 조회는 제외. **화면 스크린샷 테스트**(3.3): 모든 화면을 찍어 갤러리 페이지로 모아 본다 |
| M8 진단 수집 | 6주 | [diag.md](diag.md): D1 파서(실측 샘플 골든·fuzz), D2 agent 트리거·수집기·묶기·outbox·`diag_capture`, D3 controller 메타DB·API·캐시·보존·Slack·dbactl, D4 웹 "진단" 화면·스크린샷, D5 실습 E2E와 수집 부하 측정 |

마일스톤 밖에서 1차에 더한 기능(자세한 것은 각 문서와 변경 이력):

| 기능 | 문서 |
|---|---|
| 서버 수정(change): 프로그램별 설치·업그레이드·삭제·중지·시작, 유지관리 시간 | [server-edit.md](server-edit.md) |
| 패키지 화면·롤아웃, mysqltop·mongodbtop·datadog-agent | [package-view.md](package-view.md) |
| 서버 유지관리: 권장 버전, 자동 마이너 업그레이드 | [server-maintenance.md](server-maintenance.md) |
| DB백업 재설계: 자동·수동, 서버별 설정, PITR 스위치, 저장 위치(S3 저장소·로컬), 물리·증분, 복구·스토리지 화면, 로컬 용량 상한 | [backup-redesign.md](backup-redesign.md) |
| 파일백업: 모든 패키지의 conf 파일, 서버별·파일별 정책, 저장 위치, 복원, 변경 전 파일백업 | [conf-backup-redesign.md](conf-backup-redesign.md) |
| 메이저 업그레이드 1차(기존 서버에서 바로 올림) | [major-upgrade.md](major-upgrade.md) |

### 11.2 2차

순서는 운영 효과와 선행 조건을 기준으로 한 제안이다. 기간은 각 단계를 시작할 때 정한다.

| 순서 | 항목 | 내용 | 선행·관련 |
|---|---|---|---|
| 1 | 로그 수집·저장 | 로그를 ClickHouse에 원문·fingerprint·digest와 함께 모은다(D22). 설계는 [log-collection.md](log-collection.md)(v2.0). **구현**: L0~L5, C1~C3, L6(Windows, v0.5.70). 정밀 분석(패턴·이상 탐지·원인 분석·AI 요약)은 따로 만들 로그 분석 시스템의 추후 과제다(16장). 아래는 처음 계획: dba-agent가 로컬 로그(MySQL error·slow·general·audit·binlog 요약, mongod·oplog 요약, OS journal)를 직접 읽고, RDS·Aurora 로그와 서버가 aws cli로 올린 파일은 수집 담당 agent가 CloudWatch·S3에서 읽어 넣는다(D24). Windows 로컬은 Windows dba-agent(8) 뒤. controller는 Job·감사·설정 변경·알림 이벤트를 넣는다. 로그는 마스킹 없이 넘긴다. 모델은 외부 API로 시작해 자체 로컬 LLM으로 바꾼다. **첫 기능: 알림이 오면 알림 전후 30분의 관련 로그(같은 host·engine)와 그 사이의 Job·설정 변경을 모아 AI가 요약하고, 알림과 같은 Slack 스레드에 붙인다.** 읽기·요약만 하고 조치는 하지 않는다 | D22 |
| 2 | 비밀번호·vault | **구현**: `credential_rotate`(v0.5.71, [credential-rotate.md](credential-rotate.md)), `secret_restore`·`credential_reset`·vault `sealed` 모드(v0.5.73, [credential-reset.md](credential-reset.md)) | 3.5 |
| 3 | 설정 적용 | **`config_apply` 구현(v0.5.74, [config-apply.md](config-apply.md))**: MySQL my.cnf 옵션을 쓰고 `SET GLOBAL`·재시작으로 반영, 프리셋 `mysql-audit`. PostgreSQL·MongoDB·MSSQL(v0.5.79), 웹 화면, 여러 서버(change `config`·롤아웃), 웹에서 설정 롤아웃(v0.5.81), MSSQL 재시작 옵션(v0.5.82) | 8.2 |
| 4 | 메이저 업그레이드 2차 | **구현(v0.5.75, [major-upgrade.md](major-upgrade.md) 11장)**: 변경 전 수동 DB백업 단계, dba-agent 메이저 교체(`agent_update` `repo`). 새 서버 전환·복제 순차 업그레이드는 이중화 연동(5번)과 절차로 넘김. **MySQL 원본·replica 순차 업그레이드 구현(v0.5.81, [ha.md](ha.md) 7.5)**, MongoDB replica set 순차 업그레이드(v0.5.82, 7.6) | D20, [major-upgrade.md](major-upgrade.md) 11 |
| 5 | 이중화 연동 | **1단계 구현(v0.5.76, [ha.md](ha.md))**: 복제 상태 보기·알림(MySQL 복제, MongoDB replica set). MySQL replica 만들기·MongoDB 멤버 추가·MySQL 전환(v0.5.80, 서버 사이 비밀 전달·Job 순서 포함), MongoDB 전환·멤버 제거, replica에서 DB백업, MySQL 순차 메이저 업그레이드(v0.5.81), MongoDB 순차 메이저 업그레이드(v0.5.82). 자동 failover는 하지 않음 | Q10, [ha.md](ha.md) |
| 6 | 다른 환경 DB복구 마스킹 | **구현(v0.5.77, [masking.md](masking.md))**: 규칙 묶음, prod → stg/dev 복구 때 필수, 복구 뒤 같은 Job에서 마스킹(MySQL·MongoDB·PostgreSQL). MSSQL·규칙 묶음 화면(v0.5.79) | 3.6 |
| 7 | PostgreSQL | **구현(v0.5.72·v0.5.78, [postgresql.md](postgresql.md))**. 설치·업데이트·physical/logical DB백업·PITR(WAL)·DB복구·비밀번호 교체·로그 수집, postgres_exporter, 서버진단, 복제 상태·알림. 메이저 업그레이드(`pg_upgrade --link`). standby 만들기·전환(v0.5.83, [ha.md](ha.md) 6.4·7.7). 남은 것: 실습 환경 메이저 업그레이드(rpmbuilder 다음 메이저가 생기면) | D6 |
| 8 | Windows(MSSQL) | **구현(v0.5.70, [windows-mssql.md](windows-mssql.md))**. 로그 수집(1) C3 뒤에 시작한다([log-collection.md](log-collection.md) LQ17). dba-agent의 Windows 서비스·배포, WindowsProvider(6.2), `BACKUP DATABASE`로 받아 agent가 S3에 올림(D21, 7.9), windows_exporter·sql_exporter. 1차 agent는 Linux(systemd·dnf) 전용이다 | D21 |
| 9 | 지표 장기 보관 | **구현(v0.5.78, [metrics-longterm.md](metrics-longterm.md))**: Thanos sidecar, 알림 4개, 실습 S3 실제 구동 시험 통과. 남은 것: rpmbuilder `thanos0` 패키지(운영 설치용) | 9.1 |

### 11.3 추후 작업

정해진 일정 없이 필요해질 때 하는 것.

| 항목 | 내용 | 바꿀 것 |
|---|---|---|
| controller 클러스터(active-active) | controller 여러 대를 L4 로드밸런서 뒤에 두고 동시에 운영한다. 지금은 한 대 전제다(2.x 고가용성). 정기 DB백업은 controller와 무관하게 돌므로(D5), 1회성 Job·일정·알림·웹이 몇 분도 멈추면 안 될 때 한다 | ① 백그라운드 작업 7개(scheduler·monitor·retention·log watch·log export·auth fail·log summary)는 리더 한 대만: 메타DB `GET_LOCK`으로 리더 선출(마이그레이션과 같은 방식), 리더가 죽으면 다른 서버가 이어받음. ② agent의 Job 대기 깨우기(지금 서버 메모리 notifier): 다른 서버에서 만든 Job도 바로 받게 메타DB 조회나 서버 사이 전달. ③ Slack 큐는 서버 메모리 그대로, 리더만 알림을 만든다. ④ CA 개인키·vault master key·메타DB 접속 파일을 모든 서버에 같게 두고, `sealed` 모드면 서버마다 unseal. ⑤ agent(8443)는 mTLS라 TLS를 끝내지 않는 L4(AWS NLB, 알리바바 NLB·CLB TCP), 웹·`/sd`도 TCP 통과. ⑥ 웹 세션은 이미 메타DB, 진단 캐시는 서버별이라 그대로. ⑦ 메타DB는 RDS Multi-AZ·ApsaraDB 고가용성판. 클라우드(AWS·알리바바)마다 따로 구성한다 |
| 내부 CA 교체 | 내부 CA는 처음 만들 때 10년짜리이고 교체 절차가 없다. 만료 180일 전부터 시스템 상태 화면(`/system`)이 빨간 줄로 알린다. 그 전에, 또는 CA 개인키가 새어 나갔을 때 한다 | ① 새 CA를 만들고 controller가 과거 CA와 새 CA를 함께 믿는 기간을 둔다(agent 클라이언트 인증서 검증에 두 CA 묶음). ② agent에 새 CA를 내려보내 agent가 과거·새 CA를 함께 믿게 한다(agent 하트비트 응답 또는 Job). ③ agent 인증서 갱신(90일, 1/3 남으면)을 새 CA로 서명하고, 남은 agent는 강제 갱신. ④ 모든 agent가 새 CA 인증서를 쓰면 controller 서버 인증서(8443·8444)를 새 CA로 바꾸고 과거 CA를 뺀다. ⑤ Prometheus의 `ca.crt`, 키 DB백업(`vault export`)도 새로 받는다. ⑥ 개인키 유출이면 기간을 두지 않고 과거 CA를 바로 빼고 agent를 다시 등록한다(토큰) |

---

## 12. 미결정 항목

| # | 항목 | 영향 |
|---|---|---|
| — | 현재 없음 | |

### 해결된 항목

| # | 결정 | 반영 |
|---|---|---|
| Q1 | Datadog은 Prometheus와 같은 지표를 중복 수집 | 9.5 |
| Q2 | RPO 5분, RTO는 8.1 표 (논리 DB백업 기준으로 재조정) | 8.1 |
| Q3, Q9 | 처음에는 물리 DB백업 미사용으로 정했고, v0.5.28에 MySQL 8.4 XtraBackup 물리·증분을 서버별 선택으로 더했다(Clone plugin은 미사용). MySQL 9.7 이상은 `mysqlsh` 저장소의 최신 Shell로 논리 DB백업 | D6, 6.3 |
| Q4 | rpmbuilder `mongod.conf`에 replica set과 keyFile 기본 포함 | 7.6 |
| Q6 | 환경 이름 `prod` / `stg` / `dev` | D18, 3.6 |
| Q8 | KMS 사용 불가 → 파일 기반 master key | D17, 3.5.5 |
| Q5 | 메이저 업그레이드는 엔진 패키지를 지우고 새 메이저를 설치. `%pre` 차단은 해제하지 않음 | D20, 11.2 |
| Q7 | DBA 개인 DB 계정은 이 시스템에서 관리하지 않음 | 7.1 |
| Q10 | restore_test 실측 후 1TB 초과 DB는 best effort로 서비스 담당자와 합의. 이중화는 서비스별 일정 | 8.1 |
| Q11 | MSSQL만 예외로 `BACKUP DATABASE` 허용 | D21, 7.9 |
| Q13 | 웹 UI는 controller 자체 계정(ID·비밀번호 + TOTP) | D19, 3.3 |
| Q12 | 별도 로그 분석 시스템(ClickHouse) + AI. 마스킹 없이 넘김, 모델은 외부 API로 시작해 자체 로컬 LLM으로 전환, 첫 기능은 알림 시 관련 로그 요약 | D22, 11.2 |
| — | EBS snapshot 미사용 | D6 |
| — | mysqlsh 덤프는 Instance Role로 S3에 직접 출력(M0 PoC ①), 로컬 staging 없음 | 7.4 |

# 진단 수집(diag) 통합 계획: RainGauge 흡수

- 상태: 계획 v0.2 (2026-12-22). **D0~D5 완료**: 4장을 결정했고, 상세 설계는 [diag.md](diag.md), DESIGN.md 8.3(v0.5.40)에 있다. 파서는 `internal/diag/parse`, agent 수집은 `internal/agent/diag`, controller는 `internal/controller/server/diag_*.go`, 화면은 `web_diag.go`와 템플릿 `diag*.html`. D5 실습 결과는 diag.md 11.1.
- 원본: https://github.com/bylee5/RainGauge (Box RainGauge 포크. PHP 웹 UI + Bash/pt-stalk 수집기)
- 관련: DESIGN 2(구성 요소), 3.2(agent API), 3.4(IAM), 3.5(비밀), 5(Job), 8(저장·보존), 11.2-1(로그 분석·AI 요약), [conf-backup-redesign.md](conf-backup-redesign.md)(정책·outbox·저장 위치 패턴), [webui.md](webui.md)

## 1. 목표와 방향

RainGauge는 MySQL 서버에서 조건(트리거)이 맞으면 진단 데이터(processlist, InnoDB status, global status, OS 지표 등)를 수집해 중앙 웹 UI에서 보여 주는 도구다. 이를 **별도 Go 프로젝트로 다시 짜지 않고 dbaagent의 "진단 수집(diag)" 기능으로 흡수**한다.

- RainGauge 서버(PHP)의 역할은 **dba-controller**가, RainGauge 에이전트(Bash + pt-stalk)의 역할은 **dba-agent**가 맡는다.
- 인증, 비밀, 배포, 보존, 알림은 dbaagent에 있는 것을 쓴다. 새로 만드는 것은 트리거·수집기·파서·화면뿐이다.

## 2. 원본 RainGauge 구조

| 구성요소 | 파일 | 하는 일 |
|---|---|---|
| 웹 컨트롤러 | `index.php`, `lib/RainGauge.php` | action: index, server, sample, prevtime/nexttime, search_sample, download, upload, api(list_samples, json/html) |
| 모델 | `lib/RainGaugeModel.php` | `collected/<host>:<port>/`의 tar.gz 목록·압축 해제·파싱 |
| 설정 | `conf/config.inc.php` | `non_delta_status_vars`, `status_presets`(Bandwidth, Threads, DML, Select_Types, Os_Waits, LSN, Log, Pages, Rows, Pending, Binlog), 업로드 뒤 트리거 파일 추출 |
| 화면 | `views/*.php` | Bootstrap 2, jQuery 1.7, Flot |
| 데몬 | `scripts/raingauge_service`, `raingauge_rc` | init.d로 `pt-stalk-raingauge --daemonize` 실행. 비밀번호가 rc 파일 평문과 `-p` 인자에 있음 |
| 트리거 | `scripts/raingauge_triggers.sh` | `trg_plugin`이 `triggered\|threshold\|name` 줄을 출력. 예: seconds_behind_master>10(10회), threads_running>150(5회), cpu>50%(5회), threads_created 델타>100(5회). 델타는 파일 `saved_trigger_values`에 보관 |
| 수집 | `scripts/pt-stalk-raingauge` | pt-stalk 수정본(`--exec-after-sleep`, 트리거별 연속 횟수) |
| 전송 | `scripts/raingauge_package_and_send.sh` | tar.gz로 묶어 `curl -F file=@... index.php?action=upload&hostname=&port=` |

### 2.1 모델 함수 → Go 이식 대상

| PHP | 내용 | Go (`internal/diag/parse` 등) |
|---|---|---|
| `list_samples`, `get_collection_graph`, `get_server_list` | 파일 이름 `YYYY_MM_DD_HH_MM_SS`에서 시각, `-trigger-` 파일에서 트리거 이유 | controller store 조회로 대체(메타DB `diag_captures`) |
| `get_sample` | `tar -zxf`로 /tmp에 풀고 파일 목록(`saved_trigger_values` 제외) | `archive/tar` + `compress/gzip`, 경로 검증, 크기 제한, 캐시 |
| `get_file_pages` | `^\s*TS\s*\d+\.\d+` 줄로 페이지 분할 | `SplitPages` |
| `parse_mysqladmin` | `\| name \| value \|` 표 파싱, `non_delta_status_vars` 외에는 델타로 그래프 | `Mysqladmin` |
| `parse_rows_to_result_set` | `\G` 형식(processlist) → 행, Info는 여러 줄, 화면에서 Sleep 제외 | `VerticalRows` |
| `get_mutex_deltas` | mutex-status1/2 차이, 큰 순 정렬 | `MutexDeltas` |
| lsof 요약 | 1열·5열별 개수 | `LsofSummary` |
| `pmp_summary` | awk로 스택 묶어 `uniq -c` | `PMPSummary` |
| `search_sample` | `grep -h -ri -C<n>` | `Grep`(대소문자 무시, 문맥 줄) |
| `sift` | 외부 `pt-sift` 실행 | 1차 제외(파일 형식을 pt-stalk와 같게 두어 나중에 쓸 수 있게) |

`pmp_summary`는 gdb 수집과 함께 2차로 미룬다([diag.md](diag.md) 13장).

### 2.2 원본의 보안 문제(이식하지 않는다)
- `download`·`get_file`·`get_sample`: 파라미터로 경로 조작 가능(코드 주석에도 "horribly insecure").
- `search_sample`(grep), `get_sample`·`extract_trigger`(tar), `pmp_summary`(awk): 사용자 입력이 셸 명령에 그대로 들어감.
- `upload`: 인증 없음, `hostname`으로 저장 경로 조작 가능.
- 비밀번호가 rc 파일 평문과 프로세스 인자에 노출.

## 3. 통합 설계안

### 3.1 대응표

| RainGauge | dbaagent | 통합 방법 |
|---|---|---|
| init.d 데몬 + rc | dba-agent systemd, `agent.yaml` | agent 안의 감시 루프(`backupsched`·`configwatch`와 같은 방식) |
| rc의 평문 비밀번호 | `/etc/dba-agent/secrets/mysql.cnf`(0600, escrow) | 기존 `dba_agent` 계정 사용 |
| `raingauge_triggers.sh` | controller가 내려주는 정책(`GET /v1/agents/{id}/policies`) | 서버별·env별 진단 정책 |
| pt-stalk | `engine/mysql`, `engine/mongodb` | Go 네이티브 수집기 |
| HTTP 업로드 | `outbox`, mTLS | 묶음을 보고에 실어 controller 메타DB에 저장 |
| PHP 화면 | controller 웹(TOTP, 역할, 감사 로그) | "진단" 메뉴 |
| cron 정리 | controller `retention`(D9) | 보존 규칙 추가 |
| 없음 | `notify`(Slack), Prometheus, Job | 수집 알림, 수동 수집 Job, 지표 |

### 3.2 agent: `internal/agent/diag/`
- **트리거 루프**: 기본 1초마다 `SHOW GLOBAL STATUS`, 복제 지연, `/proc/stat` CPU를 읽는다. 트리거마다 연속 N회 넘으면 수집한다. pt-stalk의 cycles·sleep 의미를 따르고, 수집 뒤 쿨다운을 둔다. 델타 값은 메모리에 둔다.
- **수집기**(pt-stalk 의존 없음. percona-toolkit은 rpmbuilder 저장소에 없음):
  - MySQL: processlist, `SHOW ENGINE INNODB STATUS`/`MUTEX`, global status N회(`mysqladmin ext -i` 대체), variables, replica status, `performance_schema` lock wait·트랜잭션.
  - OS: `/proc`의 diskstats, vmstat, meminfo, net, interrupts, top.
  - 선택 항목(기본 끔): `lsof`, `pmap`. gdb/pmp는 2차.
  - **파일 이름·형식은 pt-stalk와 같게**(`2026_12_22_10_00_00-processlist`, `TS <epoch>` 구분자).
- **안전장치**: 디스크 여유 확인(`diskfree_linux.go` 재사용), 수집 시간·크기 상한, 시간당 최대 수집 횟수. 인스턴스 잠금은 잡지 않는다(백업과 같이 돌아도 됨).
- **저장·보고**: tar.gz + sha256을 outbox로 `POST /v1/agents/{id}/diag-captures`(controller가 멈춰도 유실 없음, D5).
- **수동 수집 Job**: `diag_capture`(operator). 웹 "지금 수집"·dbactl에서 만든다.

### 3.3 controller
- 메타DB: 마이그레이션 `0022_diag.sql`에 `diag_policies`, `diag_captures`(host, env, engine, trigger, 값, 크기, 키, 시각). memstore + MySQL store, contract test.
- 파서: `internal/diag/parse/`(2.1). 셸 실행 없음.
- 조회: controller가 메타DB의 묶음을 캐시 디렉터리에 안전하게 푼다.
- 웹 "진단" 메뉴(기존 `layout.html`·`app.css`·`app.js` 스타일. Bootstrap 2·jQuery·Flot은 가져오지 않음):
  - 목록: 서버·트리거·기간 필터, 서버별 타임라인
  - 상세: 파일 탭, 페이지 이동, processlist 표(Sleep 숨김), status 그래프(`status_presets`), mutex 델타, lsof 요약, 검색, 다운로드, 이전·다음 수집
  - 서버 상세의 "진단" 카드, 진단 정책 편집
- 보존(기본 14일), Slack 알림, 감사 로그, 지표 `dba_diag_captures_total{trigger}`.
- dbactl: `diag list|show|capture|policy`.

### 3.4 다른 기능과의 연계(선택)
- 2차 로드맵 1번(알림 시 로그 AI 요약)의 입력에 진단 수집 결과 포함.
- Alertmanager webhook → controller → `diag_capture` Job 자동 생성.

## 4. 결정 (2026-12-22)

| ID | 질문 | 결정 |
|---|---|---|
| Q1 | RainGauge를 dbaagent 기능으로 흡수하는가 | **흡수** |
| Q2 | S3 경로 | 처음에는 `diag/<env>/...` 새 prefix로 정했다가 **S3 대신 controller 메타DB에 저장**하기로 바꿨다(2026-12-22, [diag.md](diag.md) 6장). IAM 변경 없음 |
| Q3 | 1차 범위 | **MySQL + MongoDB** |
| Q4 | prod 수집 상세(쿼리 원문 포함)를 볼 수 있는 역할 | **operator 이상**. 목록·트리거 정보는 viewer, dev·stg 상세는 viewer |
| Q5 | 기존 RainGauge `collected/`를 옮길 import 명령 | **불필요** |

D0에서 더 정한 것(E1~E6: Go 네이티브 수집, pt-stalk 파일 형식, 묶음을 보고에 실어 보냄, 정책 기본 꺼짐, 쿼리 원문은 권한으로 보호, 인스턴스 잠금 없음)과 근거가 된 실습 결과는 [diag.md](diag.md) 1~2장에 있다.

## 5. 단계

| 단계 | 내용 | 기간 |
|---|---|---|
| D0 설계 | 4장 결정, DESIGN.md에 진단 절과 변경 이력 추가, 상세 설계 문서, 실제 수집 샘플을 `testdata`로 확보 | 3일. **완료**(2026-12-22) |
| D1 파서 | `internal/diag/parse`: 2.1 이식, 골든 테스트, fuzz 테스트(경로·tar slip·메타문자) | 1주. **완료**(2026-12-22) |
| D2 agent | 트리거 엔진, MySQL·MongoDB·OS 수집기, tar.gz, outbox, `diag_capture` Job | 2주. **완료**(2026-12-22) |
| D3 controller | 마이그레이션, store(memory·MySQL), agent API, 보존, Slack, 지표, dbactl | 1주. **완료**(2026-12-22) |
| D4 웹 UI | 진단 목록·상세·정책 화면, 스크린샷 테스트 | 1.5주. **완료**(2026-12-22) |
| D5 검증 | `test/linux` 실습에서 부하로 트리거 발동 → 수집 → 화면까지 E2E, 수집 부하 측정과 기록 | 3일. **완료**(2026-12-22) |
| D6 (선택) | 3.4 항목 | 별도 |

## 6. 주의할 점
- **수집 부하**: 바쁜 서버에서 수집이 부담이 된다. gdb는 기본 끔, CPU·IO 부하를 측정해 DESIGN 3.1.2처럼 수치로 남긴다.
- **민감 정보**: processlist·InnoDB status에 쿼리 원문이 들어간다(Q4).
- **삭제**: 진단 묶음 삭제는 controller 보존 작업이 한다(메타DB).
- **저장소 규칙**: DESIGN.md 변경 이력, 한국어 문서, store contract test, e2e·스크린샷 테스트를 기존 기능과 같은 기준으로 지킨다.

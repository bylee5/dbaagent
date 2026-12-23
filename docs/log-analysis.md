# 로그 분석 (2차) 설계

- 상태: 설계 초안 v0.1 (2026-12-23). **구현 전.** 14장의 "정할 것"이 정해지면 v1.0으로 올리고 단계(13장)를 시작한다.
- 관련: DESIGN D22(로그 분석 방향)·11.2-1(로드맵)·3.4(IAM)·3.5(비밀)·9.6(controller 알림), [diag.md](diag.md)(정책·agent 루프·보고 패턴), [conf-backup-redesign.md](conf-backup-redesign.md)(서버별 정책), [webui.md](webui.md)
- 바꾸는 결정: D22의 "수집기 배포를 agent가 관리"를 **dba-agent가 직접 수집**으로 바꾼다(LA1, DESIGN D24). D22의 나머지(ClickHouse, 마스킹 없음, AI 모델, 첫 기능)는 그대로다.

DB 서버의 로그를 ClickHouse 한 곳에 모아 SQL로 찾고 묶어 보며, 알림이 왔을 때 관련 로그를 AI가 요약하게 하는 기능이다. 로그는 세 곳에서 온다.

| 출처 | 예 | 누가 읽나 |
|---|---|---|
| 로컬 파일 | MySQL error·slow log, mongod log, dba-agent journal | 그 서버의 dba-agent |
| S3 | 다른 경로로 S3에 쌓인 로그 묶음(옛 slow log 보관본 등) | controller가 정한 **수집 담당 agent** |
| CloudWatch Logs | CloudWatch agent가 올린 로그, RDS·Aurora·DocumentDB가 내보낸 로그 | 수집 담당 agent |

## 1. 결정

| ID | 결정 | 근거 |
|---|---|---|
| LA1 | 로그를 **dba-agent가 직접 읽어 ClickHouse에 넣는다**. 별도 수집기(Vector·Fluent Bit 등)를 설치하지 않는다 | S3·CloudWatch까지 한 모델로 다룸. 정책·비밀·지표·상태 보고를 이미 있는 agent 구조로 씀. rpmbuilder 패키지·설정 템플릿이 늘지 않음 |
| LA2 | **로컬 로그는 그 서버의 agent**가 읽는다 | 파일은 그 서버에만 있음 |
| LA3 | **S3·CloudWatch 출처는 출처마다 수집 담당 agent 하나**를 controller가 정한다. 담당은 출처와 **같은 env**의 agent여야 한다 | 같은 로그를 여러 서버가 중복으로 읽지 않음. 읽기 IAM 권한을 담당 서버 몇 대에만 줌. env 경계(D18, `aws:PrincipalTag/env`)를 지킴 |
| LA4 | agent는 ClickHouse에 **직접** 넣는다(HTTPS 인터페이스, `INSERT … FORMAT JSONEachRow`, gzip). controller를 거치지 않는다 | slow log는 양이 많다. controller가 데이터 경로에 들어가면 controller 장애가 로그 유실이 되고 메타DB와 자원을 다툼 |
| LA5 | **읽은 위치는 넣기가 성공한 뒤에만 앞으로 옮긴다.** agent에 별도 디스크 버퍼를 두지 않는다. 원본(로컬 파일·S3·CloudWatch)이 곧 버퍼다 | ClickHouse가 멈춰도 agent 디스크가 차지 않음. 다시 보내도 중복은 6.3의 `row_id`로 합침 |
| LA6 | agent가 **줄을 구조로 나눠** 넣는다: 시각(UTC), 등급, 구성요소, 본문, slow query의 수치와 지문(fingerprint) | AI 요약과 집계가 SQL 한 번으로 끝남. 형식 지식이 Go 코드와 시험에 남음 |
| LA7 | 로그는 **가리지 않는다**(D22). 대신 읽기 권한을 env·역할로 나눈다(9장). 쿼리 원문이 있는 prod slow log는 operator 이상 | diag Q4·E5와 같은 판단 |
| LA8 | controller는 **이벤트**(Job, 변경, 감사, 파일백업 변경, 알림 이력, 진단 수집)를 ClickHouse에 넣는다 | "그 사이 누가 무엇을 했나"를 로그와 같은 시간축에서 봄(첫 기능) |
| LA9 | 정책은 **서버별, 기본 꺼짐**. 원격 출처(S3·CloudWatch)는 따로 등록한다 | 진단·파일백업 정책과 같은 방식. 켜기 전에는 ClickHouse에 아무것도 가지 않음 |
| LA10 | ClickHouse 서버의 설치·운영은 **dba-agent 범위 밖**이다. 이 시스템은 스키마 파일(`deploy/clickhouse/`)과 접속·권한 규칙만 정한다 | D22의 "별도 로그 분석 시스템". DB 서버와 다른 수명·운영 |

### 1.1 버린 방식

- **전용 수집기를 agent가 배포(옛 D22)**: 로컬 tail은 잘하지만 S3·CloudWatch 읽기를 서버마다 따로 설계해야 하고, ClickHouse 비밀번호가 수집기 설정 파일에 남는다. 패키지를 하나 더 따라가야 한다.
- **모든 서버가 S3·CloudWatch를 읽음**: 같은 로그를 여러 번 읽어 비용·중복이 늘고, 모든 DB 서버 Instance Role에 읽기 권한이 필요하다.
- **controller가 S3·CloudWatch를 읽음**: controller EC2 역할에 env마다의 읽기 권한이 몰리고, 양이 많은 데이터가 controller를 지난다(LA4와 같은 이유).
- **CloudWatch 구독 필터 → Firehose → ClickHouse(밀어 넣기)**: 지연은 짧지만 AWS 쪽 구성이 env·계정마다 늘고, 실패한 묶음의 재처리를 따로 운영해야 한다. 끌어오기(7.2)의 지연(1분 안팎)으로 첫 기능은 충분하다. 양이 많은 출처가 생기면 다시 본다(14장).

## 2. 흐름

```
DB 서버 agent                        수집 담당 agent(env마다)               controller
 로컬 출처 루프(파일마다)               원격 출처 루프(출처마다)                 ├ GET /v1/agents/{id}/log-plan ◀── agent 1분마다
  error·slow·mongod·journal             S3 목록·읽기 / CloudWatch 조회          │   (정책, 맡은 원격 출처, 접속 정보)
   │ 읽기 → 구조 나누기 → 묶음          │ 읽기 → 구조 나누기 → 묶음           ├ POST /v1/agents/{id}/log-status ◀── 위치·지연·오류
   ▼                                    ▼                                       │   → log_status, 지연·실패 알림
 ClickHouse (HTTPS, env별 넣기 계정) ◀──────────────────────────────────────── ├ 이벤트 내보내기(Job·감사·변경·알림)
   dba_logs.logs · slow_queries · events                                        └ 알림 → 요약 Job(첫 기능, 10장)
```

## 3. 수집 대상과 형식

### 3.1 로컬

| source | 엔진 | 파일 | 위치를 아는 방법 | 형식 |
|---|---|---|---|---|
| `mysql_error` | MySQL | error log | my.cnf `log_error` (rpmbuilder 기본 `/data/mysql/logs/error.log`) | `2026-12-23T07:58:39.123456+09:00 0 [Note] [MY-010116] [Server] …`. `log_timestamps=SYSTEM`(rpmbuilder 기본)이면 서버 현지 시각이므로 오프셋으로 UTC로 바꾼다 |
| `mysql_slow` | MySQL | slow log | `slow_query_log_file` (기본 `/data/mysql/logs/slowquery.log`), `slow_query_log=ON`일 때만 | `# Time:`·`# User@Host:`·`# Query_time:` 머리와 `SET timestamp=…;`·쿼리 본문이 여러 줄로 한 건 |
| `mongod` | MongoDB | mongod log | mongod.conf `systemLog.path` (기본 `/data/mongodb/logs/mongod.log`) | 한 줄 JSON(`t`, `s`, `c`, `id`, `ctx`, `msg`, `attr`). `id` 51803("Slow query")은 `slow_queries`에도 넣는다 |
| `journal:dba-agent` | — | systemd journal | 유닛 이름 | `journalctl -o json --cursor`로 읽고 커서를 위치로 쓴다 |

- 파일 위치는 agent가 이미 읽는 엔진 설정(`mysqleng`·`mongoeng`의 conf 해석)에서 가져온다. 정책에 경로를 직접 쓰는 칸은 두지 않는다(엉뚱한 파일을 읽지 않게). 설정이 바뀌면 다음 계획 주기에 따라간다.
- general log, binlog, audit log 플러그인은 1차 범위가 아니다(14장).
- dba-controller의 journal은 controller가 이벤트와 함께 넣는다(8장).

### 3.2 원격 출처

원격 출처는 이름을 붙여 등록한다(`log_sources`, 5.2). 한 출처는 한 형식이고, 줄마다 **어느 서버 것인지**를 정하는 규칙(`host_from`)을 가진다.

| kind | 위치 | 읽는 단위 | host_from 예 |
|---|---|---|---|
| `s3` | bucket, prefix, region (이름 붙인 `storages`를 쓸 수 있음) | 객체 하나(`.gz`는 풀어서) | 키 정규식 `logs/(?P<host>[^/]+)/slow-.*\.gz` |
| `cloudwatch` | log group(들), stream 접두어, region | 로그 그룹 조회(7.2) | stream 이름 정규식, RDS는 그룹 이름 `/aws/rds/instance/(?P<host>[^/]+)/slowquery` |

- 형식(`format`)은 3.1의 `mysql_error`·`mysql_slow`·`mongod`에 더해 `rds_mysql_error`·`rds_mysql_slow`(RDS·Aurora 머리 형식), `json`(필드 이름을 정해 줌), `text`(줄마다 그대로, 시각은 수집 시각)를 둔다.
- `host_from`으로 찾은 이름이 dba-agent에 등록된 서버가 아니어도 넣는다(RDS 등). 이때 `managed = false`로 표시한다.
- 출처의 env는 등록할 때 정하고 담당 agent의 env와 같아야 한다(LA3).

## 4. agent (`internal/agent/logship/`)

### 4.1 계획 받기

- `GET /v1/agents/{id}/log-plan`을 1분마다 받는다. 응답: 로컬 정책(켜진 source 목록과 한도), 맡은 원격 출처(정의와 시작 위치), ClickHouse 주소, 넣기 계정 이름. 비밀번호는 같은 mTLS 응답에 담아 받고 **메모리에만** 둔다. 상태 디렉터리에는 비밀번호를 뺀 계획만 `log-plan.json`으로 남긴다.
- controller가 멈추면 마지막 계획으로 계속 읽는다. 비밀번호를 잃은 채(agent 재시작) controller가 멈춰 있으면 보내지 않고 기다린다(위치는 그대로라 잃는 것은 없음).

### 4.2 로컬 출처 루프 (파일마다 goroutine 하나)

1. 위치 `(dev, inode, offset)`를 agent 상태 DB(bbolt, 버킷 `logship`)에서 읽는다. 처음 켤 때는 **파일 끝**에서 시작한다. 정책 `backfill_hours`를 주면 그만큼 앞에서 시작한다(파일 안에서 시각으로 찾음).
2. 새 줄을 읽어 한 건으로 묶는다. slow log는 다음 `# Time:`(또는 `# User@Host:`)이 나올 때까지가 한 건이다. 마지막 건은 5초 동안 이어지는 줄이 없으면 끝난 것으로 본다.
3. 묶음이 1,000건 또는 압축 전 4MiB가 되거나 5초가 지나면 보낸다(4.4). 성공하면 위치를 저장한다(LA5).
4. **로그 회전**: inode가 바뀌거나 크기가 위치보다 작아지면, 열어 둔 옛 파일 핸들로 끝까지 읽고 보낸 뒤 새 파일의 처음부터 읽는다. 옛 파일이 이미 지워져 끝까지 못 읽었으면 그 사실을 상태에 남긴다(`gap`).
5. 파일이 없으면(엔진 정지, slow log 꺼짐) 30초마다 다시 본다.

### 4.3 원격 출처 루프

- 맡은 출처마다 goroutine 하나. 위치는 **controller가 가진다**(`log_status.cursor`). 시작할 때 계획에서 받고, 보낼 때마다 상태 보고로 올린다. 그래서 담당을 다른 agent로 바꿔도 이어서 읽는다(7.3).
- S3·CloudWatch 읽기는 7장.

### 4.4 보내기

- `POST https://<clickhouse>:8443/?query=INSERT INTO dba_logs.<table> FORMAT JSONEachRow`, gzip 본문, `async_insert=0`. 표마다 따로 보낸다(`logs`, `slow_queries`).
- 실패하면 1초부터 두 배씩 최대 1분까지 기다렸다가 같은 묶음을 다시 보낸다. 그동안 그 출처는 더 읽지 않는다. 4xx(스키마·권한 오류)는 재시도해도 소용없으므로 그 출처를 멈추고 상태에 오류를 올린다(controller가 알림).
- 한 줄(건)은 64KiB까지, slow query 본문은 1MiB까지 넣고 넘으면 자르고 `truncated = 1`로 표시한다.

### 4.5 안전장치

- **부하**: 출처마다 초당 5,000건·5MiB를 넘지 않는다(정책으로 낮출 수 있음). 넘으면 늦게 읽을 뿐 버리지 않는다. agent 전체 CPU가 한 코어의 20%를 넘으면 쉬어 가며 읽는다.
- **DB**: 로그 수집은 DB에 접속하지 않는다. 파일 위치는 이미 읽은 설정에서 오고, 권한은 agent가 root로 돈다.
- **잠금**: 백업·Job과 함께 돈다. 인스턴스 잠금을 잡지 않는다.
- **메모리**: 출처마다 묶음 하나(4MiB)와 읽는 중인 건 하나만 들고 있는다.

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
  database: dba_logs
  ca_file: /etc/dba-controller/clickhouse-ca.crt              # 사설 CA일 때
  export_every: 30s                                           # 이벤트 내보내기 주기 (8장)
```

- 계정 비밀번호는 vault(`global_secrets`)에 둔다: `clickhouse.ingest.prod`·`.stg`·`.dev`(agent 넣기용), `clickhouse.events`(controller 이벤트 넣기용), `clickhouse.reader`(웹·요약 읽기용). `dbactl log secret set <이름>`으로 넣는다(Datadog API 키와 같은 방식).

### 5.2 메타DB (마이그레이션 `00xx_log.sql`)

```
log_policies(agent_id, enabled, sources JSON /* ["mysql_error","mysql_slow","mongod","journal:dba-agent"] */,
             backfill_hours, max_lines_per_sec, updated_by, updated_at)            -- 서버별, 없으면 꺼짐
log_sources(name UNIQUE, env, kind[s3|cloudwatch], location JSON, format, host_from, collector_agent_id,
            start_at, enabled, note, updated_by, updated_at)                       -- 원격 출처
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

controller는 검색·집계 요청을 정해진 SQL 틀로만 ClickHouse에 보낸다(읽기 계정). 사용자가 SQL을 직접 보내는 경로는 없다. 직접 SQL은 ClickHouse 클라이언트로 한다(9장).

## 6. ClickHouse

### 6.1 배치

- 한 클러스터(처음에는 노드 하나), 데이터베이스 `dba_logs`. env는 컬럼으로 나눈다.
- 접속은 HTTPS(8443)만 연다. 보안 그룹은 DB 서버·controller·운영자 접속 서버에서만.
- 스키마는 `deploy/clickhouse/schema.sql`과 번호 붙인 변경 파일로 둔다. 운영자가 `clickhouse-client`로 적용한다. controller는 시작할 때 `dba_logs.schema_version`을 읽어 기대 버전과 다르면 경고 로그·알림을 남긴다(로그 분석만 멈추고 controller는 뜬다).

### 6.2 표

```sql
CREATE TABLE dba_logs.logs (
  ts          DateTime64(6, 'UTC'),
  env         LowCardinality(String),
  host        LowCardinality(String),
  managed     Bool,                         -- dba-agent에 등록된 서버인가
  engine      LowCardinality(String),       -- mysql | mongodb | ''(journal 등)
  source      LowCardinality(String),       -- mysql_error | mongod | journal:dba-agent | s3:<name> | cw:<name>
  level       LowCardinality(String),       -- error | warning | note | info | debug
  component   LowCardinality(String),       -- MySQL [Server]·[InnoDB], mongod c 필드
  code        LowCardinality(String),       -- MY-010116, mongod id
  message     String CODEC(ZSTD(3)),
  attrs       Map(LowCardinality(String), String) CODEC(ZSTD(3)),
  row_id      UInt64,                       -- 6.3
  ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
) ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMMDD(ts)
ORDER BY (env, host, source, ts, row_id)
TTL toDateTime(ts) + INTERVAL 30 DAY;

CREATE TABLE dba_logs.slow_queries (
  ts            DateTime64(6, 'UTC'),
  env, host, managed, engine, source        -- logs와 같음
  user          LowCardinality(String),
  client        String,
  db            LowCardinality(String),     -- MongoDB는 ns의 db
  ns            String,                     -- MongoDB 컬렉션
  op            LowCardinality(String),     -- MySQL은 첫 키워드, MongoDB는 command 이름
  duration_ms   Float64,
  lock_ms       Float64,
  rows_sent     UInt64,                     -- MongoDB nreturned
  rows_examined UInt64,                     -- MongoDB docsExamined
  keys_examined UInt64,
  plan          String,                     -- MongoDB planSummary
  fingerprint   UInt64,                     -- 6.4
  fp_text       String CODEC(ZSTD(3)),
  query         String CODEC(ZSTD(3)),
  truncated     Bool,
  row_id        UInt64,
  ingested_at   DateTime64(3, 'UTC') DEFAULT now64(3)
) ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMMDD(ts)
ORDER BY (env, host, ts, row_id)
TTL toDateTime(ts) + INTERVAL 90 DAY;

CREATE TABLE dba_logs.events (            -- controller가 넣음 (8장)
  ts, env, host,
  kind        LowCardinality(String),       -- job | audit | conf_change | alert | diag | controller_log
  ref         String,                       -- Job ID, 감사 id, object_key, capture ID …
  actor       String,
  action      LowCardinality(String),
  state       LowCardinality(String),
  text        String CODEC(ZSTD(3)),
  attrs       Map(LowCardinality(String), String),
  row_id      UInt64,
  ingested_at DateTime64(3, 'UTC') DEFAULT now64(3)
) ENGINE = ReplacingMergeTree(ingested_at)
PARTITION BY toYYYYMM(ts)
ORDER BY (env, host, ts, row_id)
TTL toDateTime(ts) + INTERVAL 400 DAY;
```

보존 기본값(logs 30일, slow 90일, events 400일)은 14장에서 정한다.

### 6.3 중복 (`row_id`)

같은 건을 두 번 보내도(재시도, agent 재시작, 담당 교체) 한 행으로 남도록 건마다 정해진 `row_id`를 붙인다.

| 출처 | row_id = xxhash64 of |
|---|---|
| 로컬 파일 | host, source, 파일 inode, 건이 시작하는 byte offset |
| journal | host, `__CURSOR` |
| S3 | 출처 이름, 객체 키, ETag, 건이 시작하는 byte offset |
| CloudWatch | 출처 이름, `eventId` |
| controller 이벤트 | kind, 메타DB 행의 키(id, object_key, capture ID) |

ReplacingMergeTree는 병합 때 중복을 지운다. 병합 전의 짧은 창을 위해 요약·화면의 조회는 좁은 시간 범위에 `FINAL`을 붙인다.

### 6.4 지문 (fingerprint)

- MySQL: 숫자·문자열 리터럴을 `?`로, `IN (?, ?, …)`을 `IN (...)`로, 공백을 하나로 바꾸고 소문자로 만든 문장의 xxhash64. pt-query-digest의 지문과 같은 규칙을 따른다.
- MongoDB: `command`의 모양(키 이름과 연산자, 값은 `?`)을 정렬한 문자열의 xxhash64.
- 지문 코드는 `internal/logparse/`에 두고, 실측 slow log 샘플로 골든 시험을 한다.

### 6.5 계정과 권한

| 계정 | 권한 | 쓰는 곳 |
|---|---|---|
| `ingest_prod`·`ingest_stg`·`ingest_dev` | `INSERT ON dba_logs.logs, dba_logs.slow_queries` | 그 env의 agent |
| `events` | `INSERT ON dba_logs.events` | controller |
| `reader` | `SELECT ON dba_logs.*` | controller(화면·요약) |
| 사람 계정 | `SELECT`, env별 row policy (9장) | ClickHouse 클라이언트로 직접 조회 |

- ClickHouse는 넣는 행의 `env` 값을 막을 수 없다. prod 넣기 계정이 dev 행을 쓸 수는 있다. agent는 자기 env만 쓰고, controller가 env별 계정을 나눠 줘 한 env 비밀이 새도 다른 env 비밀은 안전하게 한다. 이 정도로 충분하다고 본다(14장).

## 7. 원격 출처 읽기

### 7.1 S3

- `ListObjectsV2(prefix)`로 새 객체를 찾는다. 위치는 "처리를 끝낸 가장 큰 키"와 그 뒤로 끝낸 키 집합(최근 1,000개)이다. 키가 시각 순이 아닌 출처도 있으므로 매번 `start_after = 위치 − lookback`(정책, 기본 24시간 분량의 키 접두어)부터 다시 보고 끝낸 집합에 있는 것은 건너뛴다.
- 객체 하나를 끝까지 읽어 보낸 뒤 끝낸 것으로 친다. 큰 객체(압축 전 256MiB 넘음)는 묶음마다 객체 안 offset을 위치로 남겨 중간부터 이어 읽는다.
- `.gz`·`.zst`는 풀어서 읽는다. 다른 압축은 `parse_failed`.
- 주기는 1분. 한 번에 객체 100개까지.

### 7.2 CloudWatch Logs

- `FilterLogEvents(logGroupName, logStreamNamePrefix, startTime, endTime)`로 끌어온다. 위치는 마지막으로 보낸 이벤트의 `timestamp`. CloudWatch는 늦게 도착하는 이벤트가 있으므로 다음 조회는 `위치 − 5분`부터 하고, 겹친 건은 `eventId`로 만든 `row_id`가 합친다(6.3).
- 주기는 30초. 한 번에 1MB(응답 한 쪽) 단위로 `nextToken`을 따라간다.
- API 제한(계정·리전 공통 TPS)에 걸리면(`ThrottlingException`) 기다렸다 다시 한다. 출처가 많아지면 출처마다 주기를 늘린다.
- RDS·Aurora 로그 그룹은 `/aws/rds/instance/<식별자>/<error|slowquery|general|audit>`, `/aws/rds/cluster/<클러스터>/…` 규칙이라 `host_from` 기본 규칙을 둔다.

### 7.3 담당 agent

- 담당은 출처마다 `collector_agent_id` 하나다. env마다 **수집 전용 EC2**(DB 엔진 없이 dba-agent만, 작은 인스턴스)를 두는 것을 권한다. 기존 DB 서버를 담당으로 써도 되지만 그 서버의 부하가 된다.
- 담당이 오프라인이면 알림(5.3)을 보내고, 사람이 `dbactl log source set <이름> --collector <host>`로 바꾼다. 위치는 controller에 있으므로 새 담당이 이어서 읽는다. 자동 교체는 하지 않는다(두 대가 같은 출처를 읽는 시간을 피함).

### 7.4 IAM

- 담당 agent의 Instance Role에 더한다. **정적 access key는 쓰지 않는다**(DESIGN 3.4).
  - S3: 출처 경로에 `s3:GetObject`, `s3:ListBucket`(prefix 조건). 쓰기·삭제는 없다.
  - CloudWatch: 출처 로그 그룹 ARN에 `logs:FilterLogEvents`, `logs:DescribeLogStreams`.
  - 조건 `aws:PrincipalTag/env`로 같은 env의 경로·그룹만 허용한다.
- 다른 AWS 계정의 로그는 1차 범위가 아니다(14장).
- 등록할 때 controller는 `log_source_check` Job을 담당 agent에 보내 목록·첫 객체(또는 첫 이벤트) 읽기를 시험한다. 실패하면 출처를 켜지 않는다(`storage_check`와 같은 방식).

## 8. controller 이벤트 내보내기

- `export_every`마다 메타DB에서 `log_export_cursor`의 위치 다음부터 읽어 `dba_logs.events`에 넣고, 성공하면 위치를 옮긴다(LA5와 같음).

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

- **웹 '로그' 메뉴** (단계 L3):
  - 검색: 서버·출처·등급·기간·포함 검색어. 결과는 시각순, 100건씩.
  - slow query: 지문별 묶음(건수, 합계·p95 시간, 처음·마지막 시각), 지문을 누르면 그 건들.
  - 서버 상세에 "최근 오류 로그" 카드.
- **권한**: viewer는 dev·stg 전부와 prod error·mongod 로그를 본다. **prod slow query 본문(`query`)·mongod slow의 `command`는 operator 이상**이다(LA7, diag Q4와 같음). 이 판단은 controller API가 한다. prod slow 본문을 본 것은 감사 로그 `log.view`(하루 한 번, 서버마다)로 남긴다.
- **ClickHouse 직접 조회**: 사람 계정에 env row policy(`env IN (...)`)를 건다. prod 본문을 볼 사람에게만 prod를 연다. 계정 관리는 ClickHouse 운영 쪽 일이다(LA10).

## 10. 첫 기능: 알림 요약 (단계 L4)

D22·DESIGN 11.2-1의 첫 기능을 이 수집 위에 얹는다.

1. controller가 알림(9.6)을 보낼 때, 서버(host)가 있는 알림이면 요약 작업을 큐에 넣는다. Slack 전송이 thread `ts`를 돌려받도록 bot token 방식(`chat.postMessage`)이 필요하다. incoming webhook은 `ts`를 주지 않는다(14장).
2. ClickHouse에서 알림 시각 전후 30분, 같은 host의 `logs`(warning 이상과 그 앞뒤 줄), `slow_queries` 상위 지문 10개, `events`를 읽는다. 입력은 64KiB 안으로 줄인다(같은 줄 반복은 개수로 접음).
3. 모델에 보내 요약(무슨 일, 근거 줄, 같은 시간대의 작업, 볼 곳)을 받아 같은 스레드에 붙인다. 모델은 외부 API로 시작한다(D22). 프롬프트·응답은 `alert_log`와 연결해 남긴다.
4. **읽고 요약만 한다.** Job을 만들거나 설정을 바꾸지 않는다. 같은 서버의 요약은 10분에 한 번만 한다.

모델 호출의 키·보낼 데이터의 범위(외부 API에 prod 원문을 보내는 것)는 D22에서 "마스킹 없이"로 정했지만, 외부 전송 전에 한 번 더 확인한다(14장).

## 11. dbactl

```bash
dbactl log policy set db-prod-01 --enable --sources mysql_error,mysql_slow
dbactl log policy list
dbactl log source add rds-slow --env prod --kind cloudwatch --group '/aws/rds/instance/' --format rds_mysql_slow \
       --host-from 'group:/aws/rds/instance/(?P<host>[^/]+)/slowquery' --collector logc-prod-01
dbactl log source set rds-slow --collector logc-prod-02
dbactl log status                       # 출처마다 상태·지연·오류
dbactl log search --host db-prod-01 --since -1h --level error
dbactl log slow --host db-prod-01 --since -24h --top 20
dbactl log secret set clickhouse.ingest.prod
```

## 12. 시험

- **파서**(`internal/logparse`): MySQL 8.4·9.7·26.10 error·slow log, mongod 8.3·9.0 JSON log, RDS 형식의 실측 샘플로 골든 시험. 여러 줄 건, 잘린 건, 현지 시각 → UTC, 지문. fuzz.
- **agent**: 회전(이름 바꾸기·copytruncate), 끝부분 건 완성 시간, 재시작 뒤 위치, ClickHouse 실패 중 위치가 그대로인지, 4xx에서 출처 멈춤, 한도.
- **원격**: S3는 MinIO(또는 기존 S3 시험 서버), CloudWatch는 가짜 서버(HTTP)로 목록·토큰·늦은 이벤트·throttling.
- **ClickHouse**: 시험용 컨테이너(`DBA_TEST_CLICKHOUSE_URL`)로 스키마 적용, 넣기, 중복 합치기(`FINAL`), 권한(ingest 계정의 SELECT 거부).
- **e2e**: controller(메모리 store) + agent + ClickHouse 컨테이너로 정책 켜기 → 줄 쓰기 → 화면 검색까지.
- **실습**: MySQL 9.7·26.10, MongoDB 9.0 서버에서 부하를 걸고 slow log 양, agent CPU, 지연을 잰다.

## 13. 단계

| 단계 | 내용 | 끝났다는 기준 |
|---|---|---|
| L0 | 14장 결정, ClickHouse 준비(노드, 계정, 스키마), 실측 로그 샘플 모으기 | 샘플과 스키마 v1이 저장소에 있음 |
| L1 | 파서·지문, agent 로컬 수집, 정책·계획·상태 API, 메타DB | 실습 서버의 error·slow·mongod 로그가 1분 안에 ClickHouse에 보임, 회전·재시작·ClickHouse 정지 시험 통과 |
| L2 | 원격 출처(S3·CloudWatch), 담당 agent, `log_source_check`, IAM 문서 | 실제 S3·CloudWatch 출처 하나씩 수집, 담당 교체 시 이어 읽기 |
| L3 | controller 이벤트 내보내기, 웹 '로그' 화면, dbactl, 권한·감사 | 화면에서 서버 하나의 1시간 로그·slow 지문 묶음을 봄 |
| L4 | 알림 요약(10장) | 실습에서 일부러 낸 장애 알림에 요약이 스레드로 붙음 |

## 14. 정할 것

| # | 항목 | 제안 |
|---|---|---|
| LQ1 | **S3·CloudWatch에 실제로 무엇이 있나**: 로그 종류, 경로·그룹 이름, 형식, 양(하루 GB), 몇 개 계정·리전 | L0에서 목록을 받아 3.2 형식·`host_from` 기본 규칙을 정한다 |
| LQ2 | 수집 담당 agent를 env마다 전용 EC2로 둘지, 기존 서버를 쓸지 | 전용 EC2(작은 인스턴스) |
| LQ3 | ClickHouse를 누가 어디에 운영하나(이미 있는 클러스터인가, 새로 띄우나), 버전 | 운영 주체와 버전이 정해지면 6.1을 맞춘다. 22.8 이상이면 이 문서의 문법이 동작한다 |
| LQ4 | 보존 기간 | logs 30일, slow 90일, events 400일 |
| LQ5 | 다른 AWS 계정의 로그 | 1차는 같은 계정만. 필요하면 출처마다 assume-role ARN을 받는 방식으로 더한다 |
| LQ6 | general log·audit log 플러그인·binlog 내용 | 넣지 않는다. 양이 크고 원문 노출이 큼 |
| LQ7 | 알림 요약용 Slack bot token(스레드 답글) | 첫 기능을 위해 bot token을 받는다. 그전까지 L1~L3은 webhook만으로 됨 |
| LQ8 | 외부 모델 API에 prod 로그 원문을 보내는 것 | D22대로 하되, 보안 담당 확인을 L4 시작 조건으로 둔다 |
| LQ9 | prod 넣기 계정이 다른 env 행을 쓸 수 있는 점(6.5) | 받아들인다. 필요하면 env마다 데이터베이스를 나눠 `INSERT` 권한으로 막는다 |

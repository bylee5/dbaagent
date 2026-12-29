# 다른 환경 DB복구 마스킹

- 상태: v1.1 (2026-12-25, DESIGN v0.5.79). MySQL·MongoDB·PostgreSQL 구현·실습 확인, MSSQL 추가(8장)
- 관련: DESIGN 3.6(다른 환경으로 DB복구: prod → stg/dev는 admin만), 7.5(DB복구), [operator-manual.md](operator-manual.md) 5.1.1

## 1. 목표

prod DB백업을 stg·dev 서버에 DB복구하면 개인정보가 prod 밖으로 나간다. 복구가 끝난 직후 **같은 Job 안에서** 정해 둔 컬럼을 바꿔(마스킹) 개발·시험 서버에는 바뀐 값만 남게 한다.

## 2. 규칙 묶음 (mask set)

| 항목 | 내용 |
|---|---|
| 저장 | 컨트롤 서버 메타DB `mask_sets`(이름, 엔진, 규칙 JSON, 설명, 바꾼 사람·시각) |
| 이름 | 소문자·숫자·`-`·`_`, 64자 이내 |
| 엔진 | mysql, mongodb, postgresql, mssql 중 하나. 묶음 하나는 엔진 하나 |
| 규칙 | `db`·`table`·`column`·`method`(·`value`). 500개까지. 같은 컬럼을 두 번 쓰면 거부 |
| 권한 | 읽기는 누구나, 만들기·바꾸기·지우기는 **prod admin**(prod 데이터가 어떻게 나가는지를 정하므로). 감사 로그 `mask_set.put`·`mask_set.delete` |
| API | `GET /v1/mask-sets`, `GET·PUT·DELETE /v1/mask-sets/{name}` |
| dbactl | `dbactl mask list`, `get <name>`, `set <name> --engine mysql --rule db.table.column=method[:value]... [--file rules.json] [--note]`, `delete <name>` |

이름 규칙:

- MySQL: `db`=스키마, `table`=테이블, `column`=컬럼.
- PostgreSQL: `db`=데이터베이스, `table`=`schema.table`(schema가 없으면 `public`). dbactl에서는 `db.schema.table.column`.
- MSSQL: PostgreSQL과 같고 schema가 없으면 `dbo`.
- MongoDB: `db`=데이터베이스, `table`=컬렉션, `column`=필드. 점으로 중첩 필드(`contact.phone`, 8단계까지). `_id`는 안 된다.
- 이름은 영문자·숫자·`_`·`$`만(SQL에 그대로 넣기 때문). 다른 문자가 든 이름은 규칙으로 만들 수 없다.

## 3. 방법

모든 방법은 NULL을 그대로 둔다. 소금(salt)은 **Job마다 새로 만드는 임의 값**이고 어디에도 저장하지 않는다. 그래서 한 번의 복구 안에서는 같은 값이 같은 마스크가 되어(여러 표의 조인이 유지됨), 다른 복구와는 다르다. 마스크로 원래 값을 되찾을 수 없다.

| 방법 | 결과 | 쓸 수 있는 컬럼 |
|---|---|---|
| `hash` | sha256(소금 + 값)의 16진수 앞 16자리(컬럼이 더 짧으면 그 길이) | 문자 |
| `email` | `u` + 16진수 10자리 + `@example.invalid`(27자, `.invalid`는 실제 주소가 아님) | 문자, 27자 이상 |
| `keep_last4` | 마지막 4글자 말고 `*`(4글자 이하는 그대로) | 문자 |
| `fixed` | 정한 값(100자 이내, 제어 문자 없음) | 문자, 값 길이 이상 |
| `null` | NULL | NULL을 허용하는 컬럼(종류 무관) |

- 문자 컬럼: MySQL `char`·`varchar`·`*text`, PostgreSQL `text`·`character`·`character varying`, MSSQL `char`·`varchar`·`nchar`·`nvarchar`(`text`·`ntext`는 안 됨). 숫자·날짜 컬럼은 `null`만 된다.
- MongoDB는 값이 문자열이어야 한다(`null`·`fixed`는 종류 무관). 배열 안의 필드는 거부한다.
- UNIQUE 컬럼에 `fixed`를 쓰면 중복으로 실패한다. `hash`·`email`을 쓴다.

## 4. DB복구 Job에서

1. `dbactl restore run ... --mask-set <name>`(화면: 복구 2단계 `마스킹 규칙`)을 고른다. 컨트롤 서버가 규칙을 Job params `mask`에 복사한다. 사용자가 `mask`를 직접 넣으면 거부한다.
2. **prod DB백업을 stg·dev 서버에 복구**하면 `mask_set`이나 `no_mask`가 있어야 한다. 둘 다 없으면 계획 점검 `mask`가 오류이고 Job을 만들 수 없다. `no_mask`는 계획에 경고로 보이고 Job params(감사 로그)에 남는다. prod 서버로 복구할 때는 마스킹을 쓸 수 없다. 같은 env 안의 복구에도 묶음을 고를 수 있다.
3. 엔진이 다르면(묶음 mysql, 복구 mongodb) 거부한다.
4. agent는 평소대로 복구한 뒤 같은 Job에서 규칙마다:
   - MySQL: `information_schema.COLUMNS`로 종류·길이·NULL 허용을 보고 `UPDATE ... SET col = <식> WHERE col IS NOT NULL`. 세션 `sql_log_bin = 0`.
   - PostgreSQL: `information_schema.columns`를 보고 `UPDATE`(dba_agent, superuser).
   - MSSQL: `<db>.INFORMATION_SCHEMA.COLUMNS`를 보고 `UPDATE [db].[schema].[table]`(dba_agent, sysadmin). 8장.
   - MongoDB: `null`·`fixed`는 `updateMany`, 나머지는 문서마다 값을 읽어 Go에서 계산하고 1000개씩 bulk write.
5. 복구되지 않은 데이터베이스·표·컬렉션(partial 복구에서 빠진 것)의 규칙은 건너뛰고 결과에 `skipped`로 적는다. 표는 있는데 컬럼이 없거나, 컬럼이 규칙에 맞지 않으면(길이, 종류, NOT NULL) **Job이 실패**하고 메시지에 "the restored data is NOT fully masked"가 들어간다. 이때 복구된 데이터는 남아 있으니 지우거나 수동으로 마스킹한다.
6. 결과 `masked`에 규칙마다 바뀐 행 수가 남는다. dbactl `--wait`가 출력한다.

### 4.1 한계

- 마스킹은 복구가 끝난 **뒤**에 하므로, 그 사이(보통 수 초~수 분) 대상 서버에는 원래 값이 있다. 대상 서버의 접속을 운영자가 막아 둔다.
- 행을 바꾸는 방식이라 physical DB백업(XtraBackup, pg_basebackup)을 복구하면 데이터 파일·redo·WAL에 과거 값의 흔적이 남을 수 있다. 엄격한 경우 logical DB백업을 partial로 복구한다.
- 컬럼마다 UPDATE 한 번이다. 행이 아주 많은 표는 긴 트랜잭션이 된다.
- MSSQL의 네이티브 DB백업 복구도 physical과 같다: 데이터·로그 파일에 과거 값의 흔적이 남을 수 있다.
- 컬럼 이름을 모르고 지나치는 개인정보(자유 서술 메모 등)는 규칙에 넣어야 바뀐다. 무엇이 개인정보인지는 서비스 담당자가 정한다.

## 5. 화면

- DB복구 2단계에 `마스킹 규칙`(묶음 목록, 기본 "마스킹 안 함")과 `마스킹 없이 복구`(체크) 칸. 계획 확인에서 `mask` 점검 줄로 결과가 보인다.
- 규칙 묶음 화면 `/masks`(v1.1, DB복구 화면의 `규칙 묶음 보기·고치기`에서): 목록(이름·엔진·규칙 수·설명·바꾼 사람·시각)과 편집기. 규칙은 한 줄에 `db.table.column=방법[:값]`(dbactl `--rule`과 같은 형식, `#` 줄 무시). 누구나 보고, prod admin만 저장·새 묶음·지우기(그 밖에는 입력이 잠김). 저장은 `PUT /v1/mask-sets/{name}`이라 검사·감사는 API와 같다. 웹 테스트 `TestMasksPage`.

## 6. 시험

| 수준 | 내용 | 결과 |
|---|---|---|
| 단위 | `api` `TestMaskSetValidate`·`TestMaskString`(이름·방법·값 검사, 해시·email·keep_last4 계산) | 통과 |
| 단위 | `masking` `TestHandler`(복구 뒤 마스킹, Job마다 다른 소금, 실패 메시지, 엔진·규칙 사전 점검)·`TestSetExpr`(MySQL·PostgreSQL 식, 길이·종류·NOT NULL 오류) | 통과 |
| 단위 | `store` `TestContractMaskSets`(mem; MySQL은 DSN이 있을 때) | 통과 |
| e2e | `TestMaskedRestore`: 묶음 저장·잘못된 규칙 400·조회·삭제, prod→stg 계획 `mask` 오류/ok/경고, 없는 묶음, dev 원본은 점검 없음, 마스킹 없는 Job 400, 규칙 직접 입력 400, 복구 화면 목록 | 통과 |
| 실습 | 메타DB 마이그레이션 0031 적용, `dbactl mask set`. prod MySQL DB백업 → db-stg-01 계획이 `mask` 오류(prod→stg) | 통과 |
| 실습 MySQL | db-stg-01 자체 DB백업 partial(`masktest`) + 묶음: email 2행(NULL 제외)·keep_last4 3행·fixed `회원` 3행·null(text, int)·없는 표 skipped. 저장 바이트 확인 | 통과 |
| 실습 MongoDB | db-dev-01: hash·중첩 `contact.phone` keep_last4·email, 없는 컬렉션 skipped | 통과 |
| 실습 PostgreSQL | db-dev-01: `sales.members` email·hash(`char(4)`는 4자리)·fixed `O'Neil`(따옴표), 없는 표·없는 DB skipped | 통과 |

- 실습의 stg MySQL(26.10)과 prod MySQL(9.7)의 메이저가 달라 prod → stg 실제 복구는 하지 못했다. 마스킹 경로는 같은 env 복구로, 환경 검사는 계획 점검과 e2e로 확인했다. 시험 데이터·DB백업·묶음은 지웠다.

## 7. 코드 위치

| 부분 | 위치 |
|---|---|
| 형식·검사·계산 | `internal/api/mask.go` |
| 저장 | `internal/controller/store/mask.go`, `memmask.go`, `mysqlmask.go`, 마이그레이션 `0031_mask_sets.sql` |
| API·복구 검사 | `internal/controller/server/mask_handlers.go`(`prepareMask`), `restoretest.go`(`prepareRestore`), `restore_plan.go`(`mask` 점검) |
| agent | `internal/agent/masking/`(복구 Job 감싸기, SQL 식), `engine/mysql/mask.go`, `engine/postgresql/mask.go`, `engine/mongodb/mask.go`, `engine/mssql/mask.go` |
| dbactl | `cmd/dbactl/mask.go`, `restore run --mask-set --no-mask` |
| 화면 | `web/templates/restore.html`, `static/backup.js` |

## 8. MSSQL (v1.1)

- 규칙: `db`=데이터베이스, `table`=`schema.table`(없으면 `dbo`), `column`. dbactl `--engine mssql --rule app.dbo.users.email=email`.
- agent: 복구 뒤 `sys.databases`로 데이터베이스가 복구됐는지, `<db>.INFORMATION_SCHEMA`로 표·컬럼 종류·길이·NULL 허용을 본 뒤 컬럼마다 `UPDATE ... WHERE col IS NOT NULL`. `nvarchar(max)`는 길이 제한 없음으로 본다.
- SQL 식: 값은 `N'...'` 리터럴(따옴표 두 번), `hash`·`email`은 `HASHBYTES('SHA2_256', 소금 + CAST(값 AS nvarchar(max)))`의 16진수, `keep_last4`는 `REPLICATE`·`LEN`·`RIGHT`.
- 다른 엔진과의 차이: 해시는 UTF-16 텍스트로 계산하므로 같은 값이라도 MySQL·PostgreSQL과 마스크가 다르다(한 복구 안의 조인은 유지). `LEN`은 끝 공백을 세지 않아 `keep_last4`는 끝 공백 앞의 4글자를 남긴다.

시험:

| 수준 | 내용 | 결과 |
|---|---|---|
| 단위 | `TestSetExpr` MSSQL 식(hash, keep_last4, fixed 따옴표, 날짜 컬럼 거부), `api` 규칙 검사(`dbo.users`) | 통과 |
| 시험 컨테이너(SQL Server 2022) | `TestLabMask`: email 1행(NULL 제외)·keep_last4 2행(`*********5678`)·fixed `홍길동` 2행·null(date) 1행, 없는 표·없는 DB skipped, NOT NULL에 null은 실패 | 통과 |

# 비밀 복원·비밀번호 재설정·vault 봉인 설계

- 판: v1.0 (2026-12-25, 설계와 구현)
- 관련: [DESIGN.md](DESIGN.md) 3.5.3(비밀번호를 잃었을 때), 3.5.5(escrow), 3.5.6(vault), [credential-rotate.md](credential-rotate.md)
- 2차 로드맵 2번의 남은 세 가지: `secret restore`, `credential_reset`, vault `sealed` 모드.

## 1. 무엇을 언제 쓰나

| 상황 | 쓰는 것 | DB 재시작 |
| --- | --- | --- |
| 서버의 로컬 비밀 파일이 지워졌거나 틀렸다. escrow는 맞다 | `secret_restore` Job (`dbactl secret restore`) | 없음 |
| escrow도 틀렸거나 없다(새 controller에 키 백업 없이 옮김 등) | `credential_reset` Job (`dbactl credential reset`) | MySQL·MongoDB는 짧게 재시작. PostgreSQL은 없음 |
| controller 디스크에 master key 원문을 두고 싶지 않다 | vault `sealed` 모드 (`dbactl vault seal`/`unseal`) | 해당 없음 |

순서는 DESIGN 3.5.3 그대로다. 먼저 `secret_restore`를 해 보고, escrow 값으로도 접속이 안 될 때만 `credential_reset`을 쓴다.

## 2. `secret_restore`

### 2.1 하는 일

escrow 최신 값으로 서버의 로컬 비밀 파일을 다시 쓴다. DB의 비밀번호는 바꾸지 않는다.

- 매개변수: `{"engine": "mysql", "accounts": [...]}`. `accounts`를 비우면 그 엔진의 모든 계정(`credential_rotate`와 같은 목록).
- 권한: operator, prod는 admin과 `confirm`. 비밀 값은 controller에서 agent로만 가고 운영자에게 보이지 않는다.
- 결과: 계정마다 `restored`(다시 씀) · `same`(이미 같음) · `skipped`(파일이 없는 계정이나 설치되지 않은 exporter) · 실패와 escrow 버전. 값은 없다.

### 2.2 계정마다 순서

1. escrow 최신 값을 읽는다. 없으면 실패("escrow 없음: `credential_reset`").
2. 로컬 파일 값이 escrow와 같고 그 값으로 접속되면 `same`.
3. escrow 값으로 접속되는지 본다. 안 되면 실패("escrow 값으로 접속 안 됨: `credential_reset`"). 파일은 건드리지 않는다.
4. 파일을 쓴다(`credential_rotate`의 Store와 같은 코드: 원래 소유자·권한, exporter는 재시작 후 `*_up 1` 확인).
   - agent 자신의 파일(`/etc/dba-agent/secrets/*`)은 없으면 새로 만든다(root 0600).
   - exporter 설정 파일은 패키지 파일이라, 없으면 그 exporter가 설치되지 않은 것으로 보고 `skipped`.
   - MySQL `root`처럼 파일이 없는 계정은 `skipped`.
5. 다시 접속해 확인한다. 실패하면 파일을 원래대로 되돌린다.

- 인스턴스 잠금을 잡는다. agent의 엔진 판단(`Managed`)은 비밀 파일이 있는지로 하므로, 파일이 지워진 서버는 "관리 안 함"으로 보인다. `secret_restore`는 이 판단을 보지 않고 escrow에 그 엔진의 비밀이 있는지로 대신한다.
- MSSQL `dba_agent` 파일(`mssql.cnf`)은 접속 주소도 담고 있어 없으면 만들 수 없다. 있는 파일의 비밀번호만 고친다. 없으면 `mssql_adopt`를 다시 한다.

## 3. `credential_reset`

### 3.1 하는 일

escrow를 믿을 수 없을 때, agent 계정의 비밀번호를 **지금 비밀번호를 몰라도** 새 값으로 바꾼다. 새 값을 escrow에 먼저 넣고, DB에 걸고, 로컬 파일을 쓴다.

- 매개변수: `{"engine": "mysql", "accounts": [...]}`. 비우면 그 엔진의 모든 계정.
- 권한: **그 env의 admin과 `confirm`(모든 env)**. MySQL·MongoDB는 서비스가 몇십 초 멈춘다.
- MSSQL은 하지 않는다(단일 사용자 모드 재시작과 로컬 관리자 로그인이 필요해 runbook으로 남김). 요청하면 controller가 거부한다.

### 3.2 엔진별 방법

| 엔진 | 방법 | 멈춤 |
| --- | --- | --- |
| MySQL | 서버 유닛을 멈추고, 같은 my.cnf로 `mysqld --skip-grant-tables --skip-networking`을 임시 유닛으로 띄움 → 소켓으로 접속해 `FLUSH PRIVILEGES; SET sql_log_bin=0; ALTER USER … IDENTIFIED BY …` → `mysqladmin shutdown` → 서버 유닛 시작 | 있음 |
| MongoDB | 서버 유닛을 멈추고, 같은 dbPath로 `mongod`를 **standalone**(복제 없음, 인증 없음, `127.0.0.1`, 임시 포트)으로 임시 유닛에 띄움 → `updateUser` → `shutdown` → 서버 유닛 시작 | 있음 |
| PostgreSQL | 재시작 없이 OS `postgres` 사용자의 peer 인증으로 `ALTER ROLE … PASSWORD`(credential_rotate와 같은 경로) | 없음 |

- MySQL `--skip-networking`, MongoDB `127.0.0.1`·임시 포트로, 인증 없는 동안 밖에서 접속할 수 없다. 임시 유닛은 서버의 OS 사용자(`mysql`, `mongodb`)로 돌린다.
- 계정이 DB에 없으면(사용자가 지워짐) 그 계정은 실패로 남기고 다른 계정은 계속한다. 계정을 다시 만드는 일은 하지 않는다(설치가 한다).
- MongoDB standalone에서 바꾼 사용자 정보는 oplog에 남지 않는다. `rs0`가 한 서버뿐이라 지금은 문제없다. 이중화 연동(2차 5번)에서 멤버 전체에 다시 본다.

### 3.3 순서

1. 사전 확인: 엔진이 설치돼 있다(서버 유닛이 있다). 대상 계정 목록.
2. 계정마다 새 비밀번호를 만들어 escrow에 넣는다(새 버전). 하나라도 안 되면 아무것도 바꾸지 않고 끝낸다.
3. 체크포인트(`stage: db`).
4. 엔진별 재설정(3.2). 서버를 다시 정상으로 띄우는 데 실패하면 Job은 실패하고, 메시지에 서버 상태를 남긴다.
5. 계정마다 로컬 파일을 쓰고(2.2의 4) 새 값으로 접속해 확인한다.
6. 결과: 계정마다 escrow 버전과 성공·실패.

- **DESIGN 원칙 "escrow 최신 = DB"의 예외**: 4가 실패하면 escrow에 DB와 다른 새 버전이 남는다. 이 Job은 원래 escrow가 틀렸을 때 쓰는 것이라 되돌릴 이전 값이 없다. 결과에 "escrow는 버전 N, DB는 바뀌지 않음"을 남긴다. 다시 실행하면 된다.
- agent가 4 도중에 죽으면, 다시 뜬 agent가 체크포인트를 보고 임시 유닛을 멈추고 서버 유닛을 시작한 뒤 Job을 실패로 끝낸다(다시 실행하면 처음부터).

## 4. vault `sealed` 모드

### 4.1 하는 일

master key를 controller 디스크에 원문으로 두지 않고, 운영자의 passphrase로 암호화한 파일(`master.key.sealed`, age scrypt)로만 둔다. controller는 재시작하면 **봉인 상태**로 뜨고, 운영자가 `dbactl vault unseal`로 passphrase를 넣어야 escrow를 연다.

| 명령 | 하는 일 |
| --- | --- |
| `dbactl vault status` | 봉인 여부, 모드(file·sealed), key ID |
| `dbactl vault seal` | passphrase(16자 이상, 두 번 입력)로 `master.key.sealed`를 쓰고 `master.key`를 지운다. 지금 실행 중인 controller는 열린 채로 둔다 |
| `dbactl vault unseal` | 봉인된 controller에 passphrase를 넣어 연다 |
| `dbactl vault seal --disable` | 원문 `master.key`를 다시 쓰고 `master.key.sealed`를 지운다(자동 unseal로 돌아감). 열린 상태여야 한다 |

- 권한: 모든 env의 admin. 감사로그와 Slack 알림(warning).
- 봉인 상태에서 vault가 필요한 일은 **503 `vault sealed`**로 거부한다: agent의 비밀 PUT·GET(설치·교체·복원 Job은 실패), `dbactl secret get`, 웹 로그인(OTP 비밀이 vault에 있음), Slack·ClickHouse·모델 API 비밀을 쓰는 일.
- 봉인 상태에서도 되는 것: agent 연결·인벤토리·DB백업 예약(agent가 로컬 파일로 계속 백업), 메타DB 기록, dbactl의 대부분 조회.
- controller가 봉인 상태로 뜨면 로그에 경고를 남긴다(Slack 토큰도 vault에 있어 알림은 못 보냄). 상태는 `GET /v1/vault`(`dbactl vault status`).

### 4.2 키와 다른 기능

- `vault rekey`는 봉인 모드에서 거부한다("`seal --disable` → rekey → `seal`"). 새 키를 passphrase 없이 디스크에 쓰지 않기 위해서다.
- `vault export`(키 백업)는 열린 상태에서만 된다. 메모리의 master key를 원문 `master.key`로 백업에 넣는다. 그래서 키 백업으로 복원한 controller는 file 모드로 뜬다. 필요하면 다시 `seal`.
- 기동 규칙(3.5.6)은 그대로다. `master.key`도 `master.key.sealed`도 없고 비밀이 있으면 시작하지 않는다. 둘 다 있으면 `master.key`를 쓰고 경고한다(`seal --disable` 도중 멈춘 경우).
- unseal할 때 passphrase로 연 키의 key ID가 저장된 비밀의 key ID와 다르면 거부한다.
- passphrase는 키 백업 passphrase와 따로 정한다. 잃으면 키 백업(`vault export`)으로 복원한다.

## 5. 시험

- 단위: `secret_restore` 계정 순서(same·restored·skipped·escrow 불일치·파일 되돌리기), `credential_reset` 순서(escrow 실패 시 무변경, 엔진 실패, 이어가기 정리), vault 봉인(seal·unseal·잘못된 passphrase·다른 key ID·rekey 거부·export), policy.
- e2e: 봉인 상태의 503과 unseal 뒤 정상, `secret_restore` Job.
- 실습 환경: db-stg-01(MySQL)에서 비밀 파일을 지운 뒤 `secret_restore`, `credential_reset`(MySQL·MongoDB·PostgreSQL), controller `seal` → 재시작 → `unseal`.

### 5.1 결과 (2026-12-25)

| 시험 | 결과 |
| --- | --- |
| 단위 `credrotate`: restore(파일 분실·same·skipped·escrow 불일치·되돌리기·escrow 없음), reset(전체·없는 계정·실패 시 비밀번호 가림·escrow 장애 시 무변경·이어가기 정리·미지원 엔진) | 통과 |
| 단위 `vault`: seal·재시작 후 봉인·잘못된 passphrase·unseal·disable, 다른 key ID 거부, 봉인 중 rekey 거부 | 통과 |
| 단위 `policy`: secret_restore(dev operator, prod admin+confirm), credential_reset(admin+confirm, mssql 거부) | 통과 |
| e2e `TestVaultSealed`: 봉인 상태 기동, agent 비밀 PUT 503, export 거부, 잘못된 passphrase, unseal, rekey 거부, 메모리 키로 export, disable·seal | 통과 |
| 실습 db-stg-01 MySQL: `mysql.cnf`를 지운 뒤 `secret_restore` → `dba_agent` restored(원본과 같은 파일, 0600), `exporter` same, `root` skipped | 통과 |
| 실습 db-stg-01 MySQL `credential_reset`: 세 계정 버전 2 → 3, 새 root로 접속, `mysql_up 1`, 임시 유닛 정리됨. 멈춘 시간 약 3분 | 통과 |
| 실습 db-dev-01 PostgreSQL `credential_reset`(재시작 없음), MongoDB `credential_reset`(standalone 임시 기동 약 50초): `pg_up 1`, `mongodb_up 1`, dbPath에 root 소유 파일 없음 | 통과 |
| 실습 controller: `vault seal` → 재시작 → `secret get` 503 → `unseal` → `seal --disable`(같은 key ID, master.key 소유자 dba-controller) | 통과 |

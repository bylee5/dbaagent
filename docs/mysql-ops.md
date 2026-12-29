# MySQL 운영 (install · update · DB백업 · DB복구)

dbactl로 MySQL 서버를 설치하고, 업데이트하고, DB백업하고, DB복구하는 절차다. 설계 근거는 [DESIGN.md](DESIGN.md) 7.2~7.5, 8과 [backup-redesign.md](backup-redesign.md)(자동·수동 DB백업, 저장 위치, PITR, DB복구)에 있다.
모든 명령은 운영자 계정으로 관리 서버에서 실행한다. `--wait`를 붙이면 Job이 끝날 때까지 기다리고 결과를 출력한다.

## 0. 준비

- DB 서버에 dba-agent가 등록되어 있어야 한다(`dbactl agent list`).
- agent.yaml에 DB백업 버킷을 넣는다. S3 위치(기본)와 PITR(binlog 올리기)에 필요하다. 로컬 위치만 쓰면 없어도 된다.
  ```yaml
  backup:
    bucket: dba-backups
    region: ap-northeast-2
  ```
  EC2 역할에는 `backups/<env>/*`에 대한 `s3:PutObject`·`s3:GetObject`·`s3:ListBucket`만 준다. 삭제 권한은 주지 않는다(D9).
- 보존 주기 삭제를 쓰려면 controller.yaml에도 같은 `backup` 섹션을 넣는다. controller 역할에는 `s3:DeleteObject`가 필요하다. 다른 버킷은 `dbactl storage add`로 이름 붙인 저장소로 등록한다.

## 1. 설치

```sh
dbactl pkg versions --host db1 --repo mysql84          # 설치할 수 있는 빌드와 DB백업 도구(D15) 확인
dbactl job create --host db1 --type install --wait \
  --params '{"engine":"mysql","repo":"mysql84","version":"8.4.13"}'
```

- `version`을 빼면 저장소의 최신 빌드를 설치한다. prod는 `--confirm db1`이 필요하다.
- my.cnf 값은 `"settings":{"innodb_buffer_pool_size":"8G"}`처럼 넘긴다. 초기화 뒤에 바꿀 수 없는 값(`lower_case_table_names` 등)은 설치할 때만 정할 수 있다.
- binlog는 기본으로 켜진다. 끄려면 `"no_binlog":true`. binlog를 S3에 올리는 것(PITR)은 3장의 설정에서 따로 켠다.
- 계정 `root`, `dba_agent`, `exporter`의 비밀번호는 escrow에 먼저 올라간다. root 비밀번호가 필요하면 `dbactl secret get db1 mysql.root`.
- 결과 확인: `dbactl agent get db1`의 ENGINE 표(버전, 포트, MANAGED, BINLOG).

## 2. 업데이트 (같은 메이저)

```sh
dbactl backup run --host db1 --note "8.4.13.1 업데이트 전" --wait    # 먼저 수동 DB백업(update는 받지 않는다)
dbactl job create --host db1 --type update --wait --params '{"engine":"mysql"}'   # 저장소 최신
dbactl job create --host db1 --type update --wait --params '{"engine":"mysql","version":"8.4.13.1"}'
```

- 필요하면 mysql-shell을 먼저 올린다. 서버를 멈추는 동안 binlog 수집도 멈춘다.
- 새 버전이 기동하지 않으면 이전 빌드로 되돌린다. 되돌리기도 실패하면 Job 메시지가 DB백업 DB복구가 필요하다고 알려 준다.
- 낮은 빌드로 내리려면 `"allow_downgrade":true`가 필요하다.

### mysql-shell만 올리기

서버는 그대로 두고 Shell만 바꿀 때는 `tool_update`를 쓴다. mysqld는 다시 시작하지 않는다.

```sh
dbactl job create --host db1 --type tool_update --wait --params '{"tool":"mysql-shell"}'                    # 저장소 최신
dbactl job create --host db1 --type tool_update --wait --params '{"tool":"mysql-shell","version":"9.1.0"}'
dbactl pkg versions --host db1 --repo mysqlsh                                                              # 고를 수 있는 빌드
```

- 서버 버전보다 낮은 Shell로는 내리지 않는다(D15). 그러면 DB백업이 실패하기 때문이다.
- DB백업이나 DB복구가 돌고 있으면 끝날 때까지 기다렸다가 바꾼다.
- 바꾼 뒤 `mysqlsh --version`이 새 버전을 말해야 성공이다.
- prod는 `--confirm <host>`가 필요하다. 웹 서버 화면에서 여러 대를 골라 "도구 업데이트"를 누르면 env마다 예약으로 만든다.

## 3. DB백업

### 수동 DB백업 (지금 한 번)

```sh
dbactl backup run --host db1 --note "스키마 변경 전" --wait                       # 논리(mysqlsh), S3 기본 버킷
dbactl backup run --host db1 --note "이관 전" --method physical --location both  # XtraBackup, 로컬 /backup + S3
dbactl backup list --host db1                  # 최신순. KIND(auto·manual), METHOD, COPIES
dbactl backup get <backup-id>                  # manifest (GTID, binlog 위치, 크기, 사본)
dbactl backup delete <backup-id>               # 수동: operator(prod admin), 자동: admin
dbactl backup copy <backup-id>                 # 로컬 DB백업을 S3로 (다른 서버로 DB복구하려면)
```

- `--note`는 필수다. 수동 DB백업은 보존 주기가 없어 지울 때까지 남는다.
- `--method physical`은 서버에 MySQL 메이저와 같은 XtraBackup(`percona-xtrabackup`, 화면 이름 `xtrabackup84`·`xtrabackup97`)이 있어야 한다. `--location`은 `s3`(기본, `--storage <이름>`), `local`(`--local-path`, 기본 `/backup`), `both`.
- S3 경로: `s3://<버킷>/backups/<env>/<host>/mysql/full/<id>/`, `manifest.json`이 마지막에 올라간다. 로컬은 `<local-path>/backups/...`에 같은 구조로 남는다.

### 자동 DB백업 설정 (agent가 스스로 실행)

설정은 서버·엔진마다 하나이고, 기본은 자동 DB백업·PITR 모두 꺼짐이다.

```sh
dbactl backup policy list                                       # 설정이 있는 서버
dbactl backup policy show db1                                   # db1이 따르는 설정
dbactl backup policy set --env prod --host db1 --cron '0 3 * * *' \
  --keep-daily 7 --keep-weekly 4 --keep-monthly 12 --pitr        # 켜기 + binlog 올리기
dbactl backup policy set --env prod --host db1 --method physical --mode incremental \
  --incr-cron '0 */6 * * *' --location both --local-max-gb 500 --pitr
dbactl backup policy unset --env prod --host db1                # 설정 지우기 = 꺼짐
```

- `set`은 모든 값을 지정한다. 빠진 플래그는 기본값(논리 전체, 매일 03:00 Asia/Seoul, threads 4, 일 7·주 4·월 12, 위치 S3, 로컬 2개, PITR 꺼짐, binlog 7일)이 된다. `--disabled`는 자동 DB백업만 끈다(보존은 계속 적용).
- prod에서 자동 DB백업이나 PITR을 끄는 것(`unset` 포함)은 admin이다.
- 설정 변경은 1분 안에 agent에 반영된다. controller가 멈춰도 agent는 마지막 설정으로 계속 DB백업한다.
- `--pitr`이면 binlog를 5분마다 기본 버킷에 올린다: `backups/<env>/<host>/mysql/binlog/<server_uuid>/`. 지연은 `dba_pitr_lag_seconds{engine="mysql"}`로 본다.
- 웹에서는 백업정책 메뉴 → `DB백업`에서 바꾼다.

### 보존 주기

controller가 하루 한 번 서버 설정의 GFS에 따라 오래된 자동 DB백업과 binlog를 지운다. 로컬 사본은 agent가 DB백업 뒤 `--local-keep`·`--local-max-gb`로 정리한다. 바로 돌리려면 다음을 실행한다(모든 env admin).

```sh
dbactl backup retention
```

## 4. DB복구

```sh
dbactl backup list --host db1                  # DB백업 고르기 (PITR FROM이 있어야 시점 DB복구 가능)

# 먼저 controller 확인만
dbactl restore run --host db9 --backup <id> --mode new-host --plan

# 다른 서버로: 대상은 install로 막 설치한 빈 서버
dbactl restore run --host db9 --backup <id> --mode new-host --wait

# 같은 서버 덮어쓰기, 14:05 KST 직전까지
dbactl restore run --host db1 --backup <id> --mode in-place \
  --until 2026-12-08T14:05:00+09:00 --confirm db1 --wait

# 일부만: 지워진 테이블을 DB백업 시점으로 되살림 (논리 DB백업만, 대상에 같은 이름이 없어야 함)
dbactl restore run --host db1 --backup <id> --mode partial --include app.orders --wait

# 테이블 시점 DB복구: 지워진 테이블을 14:05 KST 직전 상태로 (다른 테이블은 그대로)
dbactl restore run --host db1 --backup <id> --mode partial --include app.orders \
  --until 2026-12-08T14:05:00+09:00 --wait
```

### 테이블 시점 DB복구 (partial + until)

서버 전체를 되돌리지 않고 몇 개 테이블만 어느 시각의 상태로 되살린다. 예를 들어 `DROP TABLE`이나 잘못된 `DELETE` 직전으로 되돌릴 때 쓴다.

1. 논리 DB백업에서 `--include` 테이블(또는 스키마)만 DB백업 시점 상태로 불러온다. 대상에 같은 이름이 없어야 하므로, 잘못 바뀐 테이블은 먼저 이름을 바꿔 둔다(`RENAME TABLE app.orders TO app.orders_bad`).
2. agent가 S3에 올라간 binlog에서 DB백업 위치부터 `--until` 직전까지의 그 테이블 행 변경만 골라, 평범한 `INSERT`·`UPDATE`·`DELETE` 문으로 다시 적용한다. 원래 트랜잭션 순서를 지킨다. 도구는 pt-binlog-backfill의 `to-sql`과 `apply`다.
3. `verify`로 범위 안에서 바뀐 모든 행이 binlog의 최종 상태와 같은지 확인한다. 다르면 Job이 실패하고, 불러온 테이블은 그대로 남는다.

- 서버에 `pt-binlog-backfill`(저장소 pt-binlog-backfill0)이 있어야 한다. 서버 편집 → 도구 설치에서 설치한다. controller의 확인(`--plan`)에서 도구가 없으면 거절한다.
- 같은 서버에도 DB복구할 수 있다. 다시 적용한 변경은 대상에서 새 GTID를 받고, 대상의 binlog에도 남는다.
- DDL(`ALTER`, `DROP` 등)과 statement 형식 변경은 다시 적용하지 않는다. DB백업 뒤에 열 개수가 바뀌었으면 변경 SQL을 만드는 단계에서 멈춘다.
- 행 이미지에 키 열이 있어야 한다(`binlog_format=ROW`, `binlog_row_image=FULL` 기본값).
- 로그 범위와 확인은 서버 전체 시점 DB복구와 같다. `--until`이 binlog 업로드보다 앞서야 한다.

- `in-place`는 confirm이 필요하고, prod에서는 admin만 할 수 있다. dev·stg DB백업을 prod에 DB복구하는 것은 금지된다.
- 로컬 사본은 그 서버에서만 읽는다(`--location local`). 기본은 S3 사본이 있으면 S3다.
- `new-host`와 `in-place`는 서버를 새로 초기화한다. 이전 데이터는 지우지 않고 `/data/mysql/data.before-restore-<시각>`, `/data/mysql/binlog.before-restore-<시각>`으로 남긴다. **확인이 끝나면 지운다**(DB복구 화면의 과거 데이터 디렉터리 `지우기`, 디스크를 두 배로 쓴다).
- 계정: `root`, `dba_agent`, `exporter`는 대상 서버의 비밀번호를 그대로 쓴다. 애플리케이션 계정은 덤프에서 온다.
- `--until`이 binlog 업로드보다 앞서야 한다. 늦으면 Job이 아무것도 바꾸지 않고 실패한다. 이때는 5분 기다리거나 더 이른 시각을 고른다.
- DB복구된 서버는 새 server_uuid를 가지므로 binlog가 새 경로로 올라간다. DB복구 직후 `dbactl backup run --note ...`으로 새 기준 DB백업을 받는다.
- 다른 env의 DB백업 DB복구(prod → stg)는 `restore run`에서 지원하지 않는다.

## 5. 문제 해결

| 증상 | 확인 |
|---|---|
| install이 `already installed and managed`로 거부 | 이미 관리 중이다. 버전을 바꾸려면 update |
| install이 `data directory ... is not empty` | 다른 방법으로 만든 서버가 있다. agent가 덮어쓰지 않는다 |
| `backup run`이 `params.note is required` | `--note`를 준다 |
| DB백업 실패 | `dbactl backup list --host <h> --status failed`의 메시지. mysqlsh 로그는 `/var/lib/dba-agent/mysqlsh/` |
| `no backup bucket in agent.yaml` | S3 위치나 PITR인데 agent.yaml `backup.bucket`이 없다. 로컬 위치로 바꾸거나 버킷을 넣는다 |
| `DBAPITRLagHigh` | `journalctl -u dba-agent | grep 'binlog shipping'` (S3 권한, 네트워크) |
| restore가 `reach ... only` | 목표 시각까지 binlog가 아직 업로드되지 않았다 |
| restore가 `does not hold the escrowed ... password` | 로컬 계정 파일이 escrow와 다르다. `dbactl secret get <h> mysql.dba_agent`의 값으로 `/etc/dba-agent/secrets/mysql.cnf`를 고친 뒤 다시 실행 |

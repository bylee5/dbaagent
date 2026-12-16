# MySQL 운영 (install · update · DB백업 · DB복구)

dbactl로 MySQL 서버를 설치하고, 업데이트하고, DB백업하고, DB복구하는 절차다. 설계 근거는 [DESIGN.md](DESIGN.md) 7.2~7.5, 8에 있다.
모든 명령은 운영자 계정으로 관리 서버에서 실행한다. `--wait`를 붙이면 Job이 끝날 때까지 기다리고 결과를 출력한다.

## 0. 준비

- DB 서버에 dba-agent가 등록되어 있어야 한다(`dbactl agent list`).
- agent.yaml에 DB백업 버킷을 넣는다. 없으면 DB백업 Job과 정책 DB백업이 실패한다.
  ```yaml
  backup:
    bucket: dba-backups
    region: ap-northeast-2
  ```
  EC2 역할에는 `backups/<env>/*`에 대한 `s3:PutObject`·`s3:GetObject`·`s3:ListBucket`만 준다. 삭제 권한은 주지 않는다(D9).
- 보존 주기 삭제를 쓰려면 controller.yaml에도 같은 `backup` 섹션을 넣는다. controller 역할에는 `s3:DeleteObject`가 필요하다.

## 1. 설치

```sh
dbactl pkg versions --host db1 --repo mysql84          # 설치할 수 있는 빌드와 DB백업 도구(D15) 확인
dbactl job create --host db1 --type install --wait \
  --params '{"engine":"mysql","repo":"mysql84","version":"8.4.13"}'
```

- `version`을 빼면 저장소의 최신 빌드를 설치한다. prod는 `--confirm db1`이 필요하다.
- my.cnf 값은 `"settings":{"innodb_buffer_pool_size":"8G"}`처럼 넘긴다. 초기화 뒤에 바꿀 수 없는 값(`lower_case_table_names` 등)은 설치할 때만 정할 수 있다.
- binlog는 기본으로 켜진다(PITR). 끄려면 `"no_binlog":true`.
- 계정 `root`, `dba_agent`, `exporter`의 비밀번호는 escrow에 먼저 올라간다. root 비밀번호가 필요하면 `dbactl secret get db1 mysql.root`.
- 결과 확인: `dbactl agent get db1`의 ENGINE 표(버전, 포트, MANAGED, BINLOG).

## 2. 업데이트 (같은 메이저)

```sh
dbactl backup run --host db1 --wait                     # 먼저 DB백업(자동으로 받지 않는다)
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

```sh
dbactl backup run --host db1 --wait            # 지금 한 번 (Job)
dbactl backup list --host db1                  # 최신순. STATUS의 (schedule)은 정책 DB백업
dbactl backup get <backup-id>                  # manifest (GTID, binlog 위치, 크기)
```

- DB백업은 `s3://<버킷>/backups/<env>/<host>/mysql/full/<id>/`에 mysqlsh 덤프로 저장되고, `manifest.json`이 마지막에 올라간다.
- binlog는 agent가 계속 올린다: `backups/<env>/<host>/mysql/binlog/<server_uuid>/`. 지연은 `dba_pitr_lag_seconds{engine="mysql"}`로 본다.

### 정책 (agent가 스스로 실행)

```sh
dbactl backup policy show db1                                  # db1이 실제로 따르는 정책
dbactl backup policy set --env prod --cron '0 3 * * *' --keep-daily 7 --keep-weekly 4 --keep-monthly 12
dbactl backup policy set --env prod --host db1 --cron '30 2 * * *' --threads 8   # 호스트 덮어쓰기
dbactl backup policy unset --env prod --host db1                # env 정책으로 되돌림
dbactl backup policy list
```

- `set`은 모든 값을 지정한다. 빠진 플래그는 기본값(매일 03:00 Asia/Seoul, threads 4, 일 7·주 4·월 12, binlog 7일)이 된다.
- 정책 변경은 1분 안에 agent에 반영된다. controller가 멈춰도 agent는 마지막 정책으로 계속 DB백업한다.
- `--disabled`는 정책 DB백업만 끈다. 보존 주기 삭제는 계속 적용된다.

### 보존 주기

controller가 하루 한 번 정책의 GFS에 따라 오래된 DB백업과 binlog를 지운다. 바로 돌리려면 다음을 실행한다(모든 env admin).

```sh
dbactl backup retention
```

## 4. DB복구

```sh
dbactl backup list --host db1                  # DB백업 고르기 (PITR FROM이 있어야 시점 DB복구 가능)

# 다른 서버로: 대상은 install로 막 설치한 빈 서버
dbactl restore run --host db9 --backup <id> --mode new-host --wait

# 같은 서버 덮어쓰기, 14:05 KST 직전까지
dbactl restore run --host db1 --backup <id> --mode in-place \
  --until 2026-12-08T14:05:00+09:00 --confirm db1 --wait

# 일부만: 지워진 테이블을 DB백업 시점으로 되살림 (대상에 같은 이름이 없어야 함)
dbactl restore run --host db1 --backup <id> --mode partial --include app.orders --wait
```

- `in-place`는 confirm이 필요하고, prod에서는 admin만 할 수 있다. dev·stg DB백업을 prod에 DB복구하는 것은 금지된다.
- `new-host`와 `in-place`는 서버를 새로 초기화한다. 이전 데이터는 지우지 않고 `/data/mysql/data.before-restore-<시각>`, `/data/mysql/binlog.before-restore-<시각>`으로 남긴다. **확인이 끝나면 직접 지운다**(디스크를 두 배로 쓴다).
- 계정: `root`, `dba_agent`, `exporter`는 대상 서버의 비밀번호를 그대로 쓴다. 애플리케이션 계정은 덤프에서 온다.
- `--until`이 binlog 업로드보다 앞서야 한다. 늦으면 Job이 아무것도 바꾸지 않고 실패한다. 이때는 5분 기다리거나 더 이른 시각을 고른다.
- DB복구된 서버는 새 server_uuid를 가지므로 binlog가 새 경로로 올라간다. DB복구 직후 `dbactl backup run`으로 새 기준 DB백업을 받는다.
- 다른 env의 DB백업 DB복구(prod → stg)는 아직 지원하지 않는다.

## 5. 문제 해결

| 증상 | 확인 |
|---|---|
| install이 `already installed and managed`로 거부 | 이미 관리 중이다. 버전을 바꾸려면 update |
| install이 `data directory ... is not empty` | 다른 방법으로 만든 서버가 있다. agent가 덮어쓰지 않는다 |
| DB백업 실패 | `dbactl backup list --host <h> --status failed`의 메시지. mysqlsh 로그는 `/var/lib/dba-agent/mysqlsh/` |
| `DBAPITRLagHigh` | `journalctl -u dba-agent | grep 'binlog shipping'` (S3 권한, 네트워크) |
| restore가 `reach ... only` | 목표 시각까지 binlog가 아직 업로드되지 않았다 |
| restore가 `does not hold the escrowed ... password` | 로컬 계정 파일이 escrow와 다르다. `dbactl secret get <h> mysql.dba_agent`의 값으로 `/etc/dba-agent/secrets/mysql.cnf`를 고친 뒤 다시 실행 |

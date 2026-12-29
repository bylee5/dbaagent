# MongoDB 운영 (install · update · DB백업 · DB복구)

dbactl로 MongoDB 서버(단일 멤버 replica set `rs0`)를 설치하고, 업데이트하고, DB백업하고, DB복구하는 절차다. 설계 근거는 [DESIGN.md](DESIGN.md) 7.6~7.8, 8에 있다.
모든 명령은 운영자 계정으로 관리 서버에서 실행한다. 준비(agent 등록, DB백업 버킷)는 [mysql-ops.md](mysql-ops.md) 0장과 같다. 자동·수동 DB백업, 저장 위치, PITR 설정은 [backup-redesign.md](backup-redesign.md).

## 0. DB백업 도구 호환 규칙 (처음 한 번)

MongoDB는 내장 호환 규칙이 없다(D15). mongodb-tools가 서버 메이저를 지원하는지 확인한 뒤 admin이 규칙을 넣는다. 규칙이 없으면 install과 update가 거부된다.

```sh
dbactl compat set mongodb 8.3 --tool-repo mongodb-tools100 --tool mongodb-tools --min-tool 100.20.0 \
  --note "tools 100.20 supports 8.3"
dbactl pkg versions --host db1 --repo mongodb83        # BACKUP 열이 ok 인지 확인
```

## 1. 설치

```sh
dbactl job create --host db1 --type install --wait \
  --params '{"engine":"mongodb","repo":"mongodb83","version":"8.3.16","settings":{"replication.oplogSizeMB":"51200"}}'
```

- mongodb, mongosh(`mongosh2`), mongodb-tools, mongodb-exporter를 설치하고 `rs0`을 만든다.
- `settings`는 mongod.conf의 점 표기 키다(예: `net.bindIp`, `replication.oplogSizeMB`, `storage.wiredTiger.engineConfig.cacheSizeGB`). 주석은 유지된다.
- **oplogSizeMB는 최소 24시간 분량, 그리고 전체 덤프 시간보다 충분히 크게** 잡는다. 덤프보다 oplog가 짧으면 DB백업이 실패한다.
- replica set 멤버 이름은 서버의 호스트명(`<hostname>:27017`)이다. mongod는 그 주소에서 받아야 하므로, `net.bindIp`를 주지 않으면 agent가 호스트명의 주소를 패키지 기본값 `127.0.0.1`에 덧붙인다. 앱이 접속할 주소가 따로 있으면 `net.bindIp`로 지정한다.
- keyFile(`/etc/mongodb/keyfile`, 패키지가 만듦)과 `dba_admin`, `dba_backup`, `dba_exporter`의 비밀번호는 escrow에 먼저 올라간다. 멤버를 추가할 때는 `dbactl secret get db1 mongodb.keyfile`의 값을 쓴다.
- 결과 확인: `dbactl agent get db1`의 ENGINE 표.

## 2. 업데이트 (같은 메이저)

```sh
dbactl backup run --host db1 --engine mongodb --note "업데이트 전" --wait   # 먼저 수동 DB백업(update는 받지 않는다)
dbactl job create --host db1 --type update --wait --params '{"engine":"mongodb"}'
```

- stop → dnf → start → primary 복귀를 확인한다. 그동안 oplog 수집을 멈춘다.
- 새 버전이 primary로 돌아오지 않으면 이전 빌드로 되돌린다. 낮은 빌드로 내리려면 `"allow_downgrade":true`.
- 메이저 변경(8.3 → 9.0)은 featureCompatibilityVersion 절차가 필요하며 2차 범위다.

### mongodb-tools·mongosh만 올리기

```sh
dbactl job create --host db1 --type tool_update --wait                                            # 설치된 도구 모두 저장소 최신으로
dbactl job create --host db1 --type tool_update --wait --params '{"tool":"mongodb-tools","version":"100.14.0"}'
```

- mongod는 다시 시작하지 않는다. mongodb-tools는 DB백업 도구라서 DB백업·DB복구가 끝날 때까지 기다렸다가 바꾸고, 호환표(D15)의 최소 버전 아래로는 내리지 않는다.
- 바꾼 뒤 `mongodump --version`(mongosh는 `mongosh --version`)이 새 버전을 말해야 성공이다. prod는 `--confirm <host>`가 필요하다.

## 3. DB백업

```sh
dbactl backup run --host db1 --engine mongodb --note "이관 전" --wait     # 수동 DB백업
dbactl backup list --host db1
dbactl backup get <backup-id>          # manifest: oplog_ts, replica_set_id, parts(sha256)
dbactl backup policy show db1 --engine mongodb
dbactl backup policy set --env prod --host db1 --engine mongodb --cron '0 3 * * *' \
  --keep-daily 7 --keep-weekly 4 --keep-monthly 12 --pitr          # 자동 DB백업 + oplog 올리기
```

- 도구는 논리(mongodump)뿐이다. `--method physical`은 거부된다.
- `mongodump --archive --gzip --oplog`를 10GiB 조각으로 저장 위치에 쓴다(`--location s3|local|both`, MySQL과 같다): `backups/<env>/<host>/mongodb/full/<id>/data/part-000000.archive.gz`. 각 조각의 sha256이 manifest에 남는다.
- PITR(`--pitr`)이 켜져 있으면 agent가 oplog를 `oplog_every`(agent.yaml, 기본 5분)마다 기본 버킷에 올린다: `backups/<env>/<host>/mongodb/oplog/<replicaSetId>/<after>-<last>.bson.gz`. 조각 이름이 다음 조각의 시작과 이어지므로 빠진 구간이 드러난다. 지연은 `dba_pitr_lag_seconds{engine="mongodb"}`로 본다.
- oplog가 올라가기 전에 덮어써지면 agent 로그에 `oplog rolled over before it was shipped`가 남고, 그 구간을 지나는 PITR은 거부된다. oplog 크기를 늘린다.
- 설정·보존 주기는 MySQL과 같다([mysql-ops.md](mysql-ops.md) 3장, `--engine mongodb`). oplog도 `--binlog-days` 동안 남고, 보존 중인 자동 DB백업이 쓰는 조각은 지우지 않는다.

## 4. DB복구

```sh
# 다른 서버로: 대상은 install로 막 설치한 빈 서버 (같은 env)
dbactl restore run --host db9 --backup <id> --mode new-host --wait

# 같은 서버 덮어쓰기, 14:05 KST 직전까지 (DB백업이 끝난 뒤의 시각이어야 함)
dbactl restore run --host db1 --backup <id> --mode in-place \
  --until 2026-12-08T14:05:00+09:00 --confirm db1 --wait

# 일부만: 컬렉션(또는 데이터베이스)을 DB백업 시점으로 되돌림. 같은 이름의 기존 컬렉션은 교체된다
dbactl restore run --host db1 --backup <id> --mode partial --include app.orders --wait
```

- `new-host`와 `in-place`는 서버를 새로 초기화한다: mongod를 멈추고 `/data/mongodb/data`를 `/data/mongodb/data.before-restore-<시각>`으로 옮긴 뒤 빈 디렉터리로 기동하고 `rs0`을 다시 만든다. **확인이 끝나면 과거 디렉터리를 직접 지운다.**
- 덤프의 사용자(애플리케이션 계정)는 그대로 DB복구된다. agent 계정(`dba_admin`, `dba_backup`, `dba_exporter`)은 대상 서버의 escrow 비밀번호로 다시 맞춘다. DB복구는 덤프에 없는 임시 사용자 `dba_restore_<6자>`로 실행하고 끝나면 지운다.
- PITR은 DB백업 시작 직전의 oplog 위치부터 목표 시각 직전까지 올라간 oplog를 `mongorestore --oplogReplay --oplogLimit`로 적용한다. 목표 시각은 **DB백업이 끝난 시각 이후**여야 한다(덤프에 담긴 oplog가 끝까지 적용되기 때문).
- DB복구된 서버는 새 replicaSetId를 가지므로 oplog가 새 경로로 올라간다. DB복구 직후 새 기준 DB백업을 받는다.
- `partial`은 oplog를 적용하지 않는다(`--until`과 함께 쓸 수 없다).

## 5. 문제 해결

| 증상 | 확인 |
|---|---|
| install이 `no pkg_compat rule for mongodb` | 0장의 `dbactl compat set` |
| install이 `replica set member ... does not resolve` | 호스트명이 DNS 또는 `/etc/hosts`에 있어야 한다 |
| install이 `settings net.bindIp ... does not include` | 지정한 bindIp에 호스트명의 주소를 넣는다 |
| DB백업 실패 `mongodump: ... oplog` | oplog가 덤프 시간보다 짧다. `replication.oplogSizeMB`를 늘린다(`db.adminCommand({replSetResizeOplog: 1, size: <MB>})`) |
| `DBAPITRLagHigh` | `journalctl -u dba-agent | grep 'oplog shipping'` |
| restore가 `has a gap` / `starts at` | 그 구간의 oplog가 없다. 다른 DB백업이나 시각을 고른다 |
| restore가 `does not hold the escrowed passwords` | `dbactl secret get <h> mongodb.dba_admin`, `mongodb.dba_backup`의 값으로 `/etc/dba-agent/secrets/mongodb.conf`를 고친 뒤 다시 실행 |

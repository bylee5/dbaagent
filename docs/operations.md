# 운영 점검 (restore_test · 장애 시 동작 · 키 복구 연습)

M5에서 정한 정기 점검 절차다. 명령은 controller 서버에서 운영자 계정으로 실행한다(`sudo -iu <운영자> dbactl ...`). 설계 근거는 DESIGN 8(검증), 8.1(RTO), 3.1.2(통신 장애), 3.5.5(보관소)에 있다.

## 1. restore_test와 RTO 측정

백업이 실제로 복구되는지, 복구에 얼마나 걸리는지를 **주 1회** 시험 서버에서 확인한다.

### 시험 서버 준비

- 원본과 같은 엔진·메이저 버전으로 `install`한 전용 서버를 둔다. 디스크는 원본 데이터의 1.2배 이상 비어 있어야 한다. gp3 처리량은 원본 복구 때와 같게 맞춘다. 그래야 측정값이 실제 RTO에 가깝다.
- **처음 restore_test는 애플리케이션 데이터가 없는 서버에만 된다**(new-host). 성공하면 agent가 `/var/lib/dba-agent/restore-test-<engine>.json`을 남기고, 다음부터는 restore_test가 넣은 데이터를 확인 없이 교체한다(in-place). 교체되어 옆으로 옮겨진 데이터 디렉터리는 바로 지운다.
- 그래서 **시험 서버를 다른 용도로 쓰지 않는다.** 원본과 같은 서버를 대상으로 하면 거부한다.
- 시험 서버의 자체 백업은 끈다. 복구한 복사본을 다시 백업할 이유가 없다.

  ```bash
  dbactl backup policy set --env stg --host db-stg-restore --disabled
  ```

- 시험 서버는 **원본과 다른 env에 둘 수 있다**(예: prod 백업을 stg의 시험 서버에서 시험). `--source-env prod`를 주면 agent가 그 Job 동안만 controller를 거쳐 원본 백업을 읽는다(DESIGN 3.4). prod 백업을 비prod 서버에 넣는 것은 **admin**만 할 수 있고 감사 로그(`source.grant`)에 남는다. 비prod 백업을 prod 서버에 넣는 것은 금지다.

### 한 번 실행

```bash
dbactl restore test --host db-stg-restore --source db-stg-01 --engine mysql --wait
# restored 20261209T030000Z-1a2b3c of db-stg-01 onto db-stg-restore in 41m12s: 180.3 GiB, 262.4 GB/h, 12 application schema(s)
# RTO target 4h0m0s: within
```

- 원본의 **가장 최근 성공한 일관 백업**을 controller가 고른다. 특정 백업은 `--backup <id>`로 준다.
- `--until <RFC 3339>`를 주면 binlog/oplog 적용까지 시험한다(PITR).
- 걸린 시간은 데이터 받기, 적재, 로그 적용, 복구 뒤 확인(접속·GTID·exporter)까지다. 서비스가 다시 쓸 수 있는 시점까지의 시간이므로 RTO로 본다.

### 주 1회 일정

```bash
dbactl schedule create weekly-restore-test-db-stg-01 --type restore_test --env stg --host db-stg-restore \
  --params '{"engine":"mysql","source_host":"db-stg-01"}' --cron "0 6 * * 0" --window 2h
```

- 실행할 때마다 그 시점의 최신 백업을 고른다. 원본에 성공한 백업이 없으면 그 회차는 `skipped`로 기록되고 Slack에 경고가 간다.
- 원본이 여러 대면 원본마다 일정을 하나씩 만든다. 같은 시험 서버를 쓰면 시간대를 겹치지 않게 한다.
- 다른 env의 원본은 `source_env`를 넣는다. 예: `--params '{"engine":"mysql","source_host":"db-prod-01","source_env":"prod"}'` (일정을 만드는 사람이 admin이어야 한다).

### 결과 확인

| 어디서 | 무엇을 |
|---|---|
| `dbactl backup list --host <원본>` | `VERIFIED` 열: 마지막으로 restore_test에 성공한 시각 |
| `dbactl job get <job>` / `--json` | `seconds`, `gb_per_hour`, `rto_target_seconds`, `rto_exceeded` |
| 시험 서버 agent `/metrics` | `dba_restore_duration_seconds{engine,source}`, `dba_restore_rto_target_seconds`, `dba_restore_last_success_timestamp_seconds` |
| 알림 | `DBARestoreRTOExceeded`(목표 초과, warning), `DBARestoreTestStale`(8일 넘게 성공 없음, warning). 목표 초과는 controller도 Slack으로 보낸다 |

RTO 목표는 DESIGN 8.1 표를 따른다(백업의 원본 데이터 크기 기준). 500GB 이하는 4시간, 1TB 이하는 MySQL 8시간·MongoDB 12시간, 그보다 크면 24시간(best effort)이다.

**측정값 기록:** 운영 서버의 첫 몇 주 결과(GB/h)로 DESIGN 8.1의 수치를 확정한다. 목표를 계속 넘으면 디스크 처리량, `--threads`, 인덱스 비중을 먼저 보고, 그래도 안 되면 이중화를 검토한다(Q10).

## 2. 장애 시 동작

| 상황 | 동작 | 확인 방법 |
|---|---|---|
| **controller 중단** (서버·메타DB·네트워크) | agent는 **마지막으로 받은 정책으로 계속 백업**하고(D5) binlog/oplog도 계속 올린다. 백업 기록은 agent의 outbox에 쌓였다가 controller가 돌아오면 1분 안에 전달된다. 1회성 Job, 일정, 보존 주기 삭제는 돌아올 때까지 미뤄진다 | 알림 `DBAAgentControllerDisconnected`, agent `/metrics`의 `dba_agent_controller_connected 0` |
| **Job 실행 중 agent 재시작** | 그 Job은 `FAILED: agent restarted while the job was in <단계>`로 보고된다(agent_update만 이어서 실행). in-place 복구가 중간에 끊겼다면 기존 데이터는 `*.before-restore-<시각>`에 남아 있다 | `dbactl job get <id>` |
| **S3 장애** | 백업은 실패로 기록되고 Slack 경고가 간다. binlog/oplog 업로드는 재시도하고, 15분 넘게 밀리면 `DBAPITRLagHigh` | `dbactl backup list --status failed` |
| **Slack 장애** | 알림은 큐(1000건)에 쌓여 3회 재시도 뒤 버려진다. controller 동작에는 영향이 없다 | controller 로그 |
| **master key·CA 분실** | controller가 기동을 거부한다. 새 CA를 만들지 않는다. 3절 순서로 키 백업에서 복원한다 | `journalctl -u dba-controller` |

controller 중단 시나리오는 `test/linux/run.sh ops`(`ops.sh failure`)가 실제 rpm 환경에서 확인한다. 정책 백업과 binlog 업로드가 이어지는지, controller가 돌아온 뒤 기록이 전달되는지, 실행 중인 Job이 agent 재시작에서 어떻게 보고되는지를 본다.

## 3. master key 복구 연습 (분기 1회)

키 백업(`dbactl vault export`)이 없거나 오래되었거나 passphrase를 아무도 모르면, controller를 잃었을 때 **모든 escrow 비밀번호를 풀 수 없다.** 그래서 정기적으로 확인한다.

### 운영 영향 없는 점검 (분기 1회)

1. passphrase를 나눠 가진 두 사람이 모인다.
2. S3의 `controller-keys/`에서 최신 키 백업을 controller 서버의 임시 디렉터리로 받는다.
3. 다른 디렉터리에 풀어 현재 파일과 같은지 비교한다. 같으면 그 백업으로 지금 controller를 되살릴 수 있다.

   ```bash
   d=$(mktemp -d)
   dba-controller -restore-keys dba-controller-keys-YYYYMMDD.age -restore-root $d
   for f in etc/dba-controller/keys/master.key var/lib/dba-controller/ca.key var/lib/dba-controller/ca.crt etc/dba-controller/secrets/mysql.cnf; do
     cmp $d/$f /$f && echo "same: /$f"
   done
   rm -rf $d dba-controller-keys-YYYYMMDD.age
   ```

4. 다르면(rekey, 메타DB 비밀번호 변경 뒤 export를 안 한 경우) 바로 `dbactl vault export`를 다시 하고 S3에 올린다.
5. 날짜, 참가자, 결과를 기록한다.

### 전체 재구축 연습

실제로 controller를 새로 만드는 절차는 `docs/deploy-controller.md` 10절이다. `test/linux/run.sh ops`(`ops.sh keys`)가 같은 절차를 자동으로 돌린다.

- 키 백업을 만든다.
- master key, CA, 메타DB 접속 파일을 모두 없앤다.
- 복원 전에 기동하면 아무것도 만들지 않고 멈추는지 본다.
- 틀린 passphrase를 거부하는지 본다.
- `-restore-keys`로 복원한 파일의 소유자와 권한을 확인한다.
- master key만 없을 때도 기동을 거부하고 CA를 보존하는지 본다.
- 재기동 뒤 같은 CA인지, agent가 다시 등록하지 않고 붙는지, escrow 값을 읽을 수 있는지, Job이 도는지 확인한다.

새 버전을 배포하기 전에 이 시험을 돌린다.

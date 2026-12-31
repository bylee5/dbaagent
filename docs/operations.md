# 운영 절차 (restore_test · 장애 시 동작 · 키 복원 연습 · 파일백업 · 웹 UI)

정기 점검과 자주 하는 운영 작업의 절차다. 명령은 controller 서버에서 운영자 계정으로 실행한다(`sudo -iu <운영자> dbactl ...`). 설계 근거는 DESIGN 8(검증), 8.1(RTO), 3.1.2(통신 장애), 3.5.5(보관소)에 있다.

## 1. restore_test와 RTO 측정

DB백업이 실제로 DB복구되는지, DB복구에 얼마나 걸리는지를 **주 1회** 시험 서버에서 확인한다.

### 시험 서버 준비

- 원본과 같은 엔진·메이저 버전으로 `install`한 전용 서버를 둔다. 디스크는 원본 데이터의 1.2배 이상 비어 있어야 한다. gp3 처리량은 원본 DB복구 때와 같게 맞춘다. 그래야 측정값이 실제 RTO에 가깝다.
- **처음 restore_test는 애플리케이션 데이터가 없는 서버에만 된다**(new-host). 성공하면 agent가 `/var/lib/dba-agent/restore-test-<engine>.json`을 남기고, 다음부터는 restore_test가 넣은 데이터를 확인 없이 교체한다(in-place). 교체되어 옆으로 옮겨진 데이터 디렉터리는 바로 지운다.
- 그래서 **시험 서버를 다른 용도로 쓰지 않는다.** 원본과 같은 서버를 대상으로 하면 거부한다.
- 시험 서버의 자체 DB백업은 끈다. DB복구한 복사본을 다시 DB백업할 이유가 없다.

  ```bash
  dbactl backup policy set --env stg --host db-stg-restore --disabled
  ```

- 시험 서버는 **원본과 다른 env에 둘 수 있다**(예: prod DB백업을 stg의 시험 서버에서 시험). `--source-env prod`를 주면 agent가 그 Job 동안만 controller를 거쳐 원본 DB백업을 읽는다(DESIGN 3.4). prod DB백업을 비prod 서버에 넣는 것은 **admin**만 할 수 있고 감사 로그(`source.grant`)에 남는다. 비prod DB백업을 prod 서버에 넣는 것은 금지다.

### 한 번 실행

```bash
dbactl restore test --host db-stg-restore --source db-stg-01 --engine mysql --wait
# restored 20261209T030000Z-1a2b3c of db-stg-01 onto db-stg-restore in 41m12s: 180.3 GiB, 262.4 GB/h, 12 application schema(s)
# RTO target 4h0m0s: within
```

- 원본의 **가장 최근 성공한 일관 DB백업**을 controller가 고른다. 특정 DB백업은 `--backup <id>`로 준다.
- `--until <RFC 3339>`를 주면 binlog/oplog 적용까지 시험한다(PITR).
- 걸린 시간은 데이터 받기, 적재, 로그 적용, DB복구 뒤 확인(접속·GTID·exporter)까지다. 서비스가 다시 쓸 수 있는 시점까지의 시간이므로 RTO로 본다.

### 주 1회 일정

```bash
dbactl schedule create weekly-restore-test-db-stg-01 --type restore_test --env stg --host db-stg-restore \
  --params '{"engine":"mysql","source_host":"db-stg-01"}' --cron "0 6 * * 0" --window 2h
```

- 실행할 때마다 그 시점의 최신 DB백업을 고른다. 원본에 성공한 DB백업이 없으면 그 회차는 `skipped`로 기록되고 Slack에 경고가 간다.
- 원본이 여러 대면 원본마다 일정을 하나씩 만든다. 같은 시험 서버를 쓰면 시간대를 겹치지 않게 한다.
- 다른 env의 원본은 `source_env`를 넣는다. 예: `--params '{"engine":"mysql","source_host":"db-prod-01","source_env":"prod"}'` (일정을 만드는 사람이 admin이어야 한다).

### 결과 확인

| 어디서 | 무엇을 |
|---|---|
| `dbactl backup list --host <원본>` | `VERIFIED` 열: 마지막으로 restore_test에 성공한 시각 |
| `dbactl job get <job>` / `--json` | `seconds`, `gb_per_hour`, `rto_target_seconds`, `rto_exceeded` |
| 시험 서버 agent `/metrics` | `dba_restore_duration_seconds{engine,source}`, `dba_restore_rto_target_seconds`, `dba_restore_last_success_timestamp_seconds` |
| 알림 | `DBARestoreRTOExceeded`(목표 초과, warning), `DBARestoreTestStale`(8일 넘게 성공 없음, warning). 목표 초과는 controller도 Slack으로 보낸다 |

RTO 목표는 DESIGN 8.1 표를 따른다(DB백업의 원본 데이터 크기 기준). 500GB 이하는 4시간, 1TB 이하는 MySQL 8시간·MongoDB 12시간, 그보다 크면 24시간(best effort)이다.

**측정값 기록:** 운영 서버의 첫 몇 주 결과(GB/h)로 DESIGN 8.1의 수치를 확정한다. 목표를 계속 넘으면 디스크 처리량, `--threads`, 인덱스 비중을 먼저 보고, 그래도 안 되면 이중화를 검토한다(Q10).

## 2. 장애 시 동작

| 상황 | 동작 | 확인 방법 |
|---|---|---|
| **controller 중단** (서버·메타DB·네트워크) | agent는 **마지막으로 받은 정책으로 계속 DB백업**하고(D5) binlog/oplog도 계속 올린다. DB백업 기록은 agent의 outbox에 쌓였다가 controller가 돌아오면 1분 안에 전달된다. 1회성 Job, 일정, 보존 주기 삭제는 돌아올 때까지 미뤄진다 | 알림 `DBAAgentControllerDisconnected`, agent `/metrics`의 `dba_agent_controller_connected 0` |
| **Job 실행 중 agent 재시작** | 그 Job은 `FAILED: agent restarted while the job was in <단계>`로 보고된다(agent_update만 이어서 실행). in-place DB복구가 중간에 끊겼다면 기존 데이터는 `*.before-restore-<시각>`에 남아 있다 | `dbactl job get <id>` |
| **S3 장애** | DB백업은 실패로 기록되고 Slack 경고가 간다. binlog/oplog 업로드는 재시도하고, 15분 넘게 밀리면 `DBAPITRLagHigh` | `dbactl backup list --status failed` |
| **Slack 장애** | 알림은 큐(1000건)에 쌓여 3회 재시도 뒤 버려진다. controller 동작에는 영향이 없다 | controller 로그 |
| **master key·CA 분실** | controller가 기동을 거부한다. 새 CA를 만들지 않는다. 3절 순서로 키 백업에서 복원한다 | `journalctl -u dba-controller` |
| **controller 중단 중 설정 파일 변경** | agent는 파일백업 사본을 정책의 저장 위치에 계속 남긴다. 변경 보고는 outbox(`outbox-config/`)에 쌓였다가 돌아오면 전달되고, 그때 diff와 Slack이 나간다 | `dbactl conf history` |

controller 중단 시나리오는 `test/linux/run.sh ops`(`ops.sh failure`)가 실제 rpm 환경에서 확인한다. 정책 DB백업과 binlog 업로드가 이어지는지, controller가 돌아온 뒤 기록이 전달되는지, 실행 중인 Job이 agent 재시작에서 어떻게 보고되는지를 본다.

## 3. master key 복원 연습 (분기 1회)

키 백업(`dbactl vault export --out <파일>`)이 없거나 오래되었거나 passphrase를 아무도 모르면, controller를 잃었을 때 **모든 escrow 비밀번호를 풀 수 없다.** 그래서 정기적으로 확인한다.

### 운영 영향 없는 점검 (분기 1회)

1. passphrase를 나눠 가진 두 사람이 모인다.
2. S3의 `controller-keys/`에서 최신 키 백업을 controller 서버의 임시 디렉터리로 받는다.
3. 다른 디렉터리에 풀어 현재 파일과 같은지 비교한다. 같으면 그 키 백업으로 지금 controller를 되살릴 수 있다.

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

## 4. 파일백업 (웹 메뉴 "파일백업", `/config`)

설계는 [conf-backup-redesign.md](conf-backup-redesign.md), DESIGN 8.2. **서버별 파일백업 정책이 켜져 있어야** 자동 사본이 남는다. 새 서버는 기본 꺼짐이고, 0018 마이그레이션 전부터 엔진이 있던 서버는 켜짐으로 옮겨졌다.

```bash
dbactl conf policy show                                   # 서버별 정책
dbactl conf policy set db-prod-01 --on --every 5 --keep-days 400 --keep-min 10
dbactl conf policy set db-dev-03 --off                    # prod를 끄려면 admin
dbactl conf policy apply --hosts db-a,db-b --from db-prod-01   # 한 서버 정책을 여러 서버에
dbactl conf backup run db-prod-01 --note "my.cnf 손보기 전"   # 수동 파일백업 (Job)
dbactl conf files --host db-prod-01                            # 파일 목록과 파일별 규칙(RULE)
dbactl conf policy file db-prod-01 /etc/dba-agent/agent.yaml --off            # 이 파일은 빼기 (prod admin)
dbactl conf policy file db-prod-01 /etc/mysql/my.cnf --keep-days 1000 --notify warning
dbactl conf policy file db-prod-01 /etc/mysql/my.cnf --reset                  # 서버 정책으로 돌아감
dbactl conf backup list | show <id> | delete <id>             # 삭제: prod는 admin
dbactl conf policy set db-prod-01 --skip datadog-agent        # 이 패키지 파일은 빼기 (prod는 admin)
dbactl conf policy set db-prod-01 --extra-path /etc/logrotate.d/mysql --extra-key dsn   # 추가 경로·가릴 키 (주면 통째로 바꾼다)
dbactl conf policy set db-dev-03 --location both --storage archive --local-path /backup/conf --local-keep 20   # 저장 위치
dbactl conf policy set db-dev-03 --local-max-mb 200   # 로컬 사본 용량 상한(넘으면 오래된 자동 사본부터 지움, 0=없음)
dbactl conf restore db-dev-03 --key <사본 키> --wait                       # 파일 복원 (파일만 쓰기)
dbactl conf restore db-prod-01 --key <사본 키> --restart --confirm db-prod-01 --wait   # 쓰고 서비스 재시작 (prod admin)
```

**저장 위치**(conf-backup-redesign 14.4): 기본은 S3(agent 버킷)다. `--storage`로 이름 붙은 S3 저장소, `--location local`이면 서버 디스크(`/backup/conf` 아래)에만, `both`면 둘 다 남긴다. 로컬에는 파일마다 `--local-keep`개(기본 10)만 두고, `--local-max-mb`를 주면 디렉터리 합계가 그 아래가 되게 오래된 자동 사본부터 지운다(파일마다 최신 사본과 수동·DB백업 사본은 남기고, 그래도 넘으면 Slack 경고). 지우는 것은 controller 보존 작업이 만드는 `conf_delete` Job이다. 로컬만 두면 서버를 잃을 때 사본도 잃으니 prod는 `both`를 권한다. 위치를 바꾸면 그 파일의 이력이 새 위치에서 다시 시작한다.

**파일 복원**(14.5): `dbactl conf history`의 키나 파일백업 화면 이력 줄의 `복원…`(또는 비교 아래 `사본으로 복원…`)으로 한다. 가린 값(`***`)은 지금 파일의 같은 키 값으로 채우므로, 그 사이 비밀 옵션을 지운 파일에는 복원할 수 없다(거부 메시지에 키가 나온다. 그때는 수동으로 맞춘다). 쓰기 전에 검사하고 지금 파일을 "복원 전: <키>" 수동 파일백업으로 남기므로, 되돌릴 때는 그 사본으로 다시 복원한다. `--restart`가 서비스를 띄우지 못하면 agent가 이전 파일로 되돌리고 다시 시작한다. 엔진 재시작은 즉시이므로 유지관리 시간에 하거나 파일만 쓰고 server-edit로 재시작한다.

대상은 엔진 파일(my.cnf·mongod.conf)과 **설치된 패키지의 conf 파일**(exporter, datadog, dba-agent, prometheus, alertmanager, grafana; conf-backup-redesign 3.1), 서버별 추가 경로다. 추가 경로는 `/etc/` 아래만 받고 비밀 파일(키·인증서·secrets 디렉터리 등)은 거부한다. 형식은 경로로 정해지며(ini·yaml·env·text), text 파일은 값을 가리지 않으니 비밀이 있는 파일은 넣지 않는다.

```bash
dbactl conf files --host db-prod-01      # 이 서버에서 보관 중인 파일 (패키지, 경로, 사본 수, 마지막 변경)
dbactl conf history --host db-prod-01 --path /etc/mysqld-exporter/my.cnf     # 엔진 파일이 아니면 --path
```

켜져 있으면 agent가 대상 파일을 정책 주기(`--every`, 기본 5분)마다 비교해, 바뀌면 사본을 저장 위치에 남기고 controller에 알린다. S3에서는 엔진 파일이 `backups/<env>/<host>/<engine>/config/<파일>/`, 그 밖의 파일은 `conf/<패키지>/<경로>/` 아래다. 비밀 값은 `***`로 가린 뒤 올린다: 엔진 파일은 이름에 `password`가 든 옵션, 그 밖의 파일은 패키지별 키(기본 `password`·`secret`·`token`·`api_key`)와 정책의 추가 키. 비밀 값만 바뀐 것은 변경으로 치지 않는다.

```bash
dbactl conf history --host db-prod-01 --engine mysql   # 과거 이름 config도 된다
# DETECTED          KIND  CHANGE    BY                  SHA256
# 20261201T031500Z  auto  initial   j-20261201T031012-…  3fed65ee
# 20261210T020500Z  auto  modified  hand                9a1c0b77

dbactl conf diff --host db-prod-01 --engine mysql 20261201T031500Z           # 그때 → 지금, 옵션 단위
dbactl conf diff --host db-prod-01 --engine mysql 20261201T031500Z --unified # 줄 단위
dbactl conf show --host db-prod-01 --engine mysql                             # 지금 사본
dbactl conf show --host db-prod-01 --engine mysql 20261205T000000Z            # 그 시각에 유효했던 사본
dbactl conf show --host db-prod-01 --engine mysql --backup <backup_id>        # 그 DB백업을 뜰 때의 사본
```

- **누가 바꿨나:** `BY`가 Job id면 그 Job(install·update·restore·restore_test)이 바꾼 것이다. `hand`는 Job 밖에서 바뀐 것, 즉 **수동 변경**이다. Slack은 **수동 변경만** 알린다(정책 `notify`, 기본 prod warning·그 밖 info). Job 변경을 포함해 모두 감사 로그 `config.changed`에 옵션 diff와 함께 남는다.
- **DB복구할 때:** DB백업을 다른 서버에 DB복구하기 전에 `config show --backup <id>`로 그때의 설정(버퍼 풀, 문자셋, `lower_case_table_names` 등)을 확인한다. 같은 서버의 파일은 `conf restore`로 되돌릴 수 있다. 다른 서버에 옮기는 복원은 없으니 이 사본을 보고 수동으로 맞춘다.
- **확인이 멈추면:** `DBAConfigCheckStale`(30분 넘게 비교·기록 못 함, warning)이 뜬다. `journalctl -u dba-agent | grep 'config check'`로 S3 권한이나 파일 읽기 오류를 본다. 버킷 설정이 없는 agent는 저장 위치가 `local`일 때만 사본을 남긴다.
- **보존:** controller 보존 작업이 자동 사본을 `--keep-days`(기본 400일)가 지나면 지운다. 파일마다 최근 `--keep-min`개(기본 10), 보존 중인 DB백업이 가리키는 사본, 지우지 않은 수동 파일백업은 남는다. 파일별 규칙(`conf policy file`)이 서버 값을 덮는다. `current.json`은 하루 1회 다시 써서 S3 Lifecycle이 하나뿐인 사본을 지우지 않게 한다.
- **대상이 아닌 것:** `!include`로 읽는 파일, `mysqld-auto.cnf`(`SET PERSIST`), systemd drop-in, keyFile 같은 비밀 파일. `/etc/` 아래 일반 파일은 `--extra-path`로 넣을 수 있다. 실행 중인 값(`SHOW GLOBAL VARIABLES`)과 파일 값의 차이는 보지 않는다.

## 5. 웹 UI

설계는 [webui.md](webui.md)에 있다. 웹은 dbactl과 같은 운영자 API를 쓰고, 같은 역할(`dbactl role`)과 같은 확인 규칙(DESIGN 3.6)을 따른다. 비밀 조회, vault, 역할·토큰 발급, 호환표 수정, 보존 수동 실행은 웹에 없다. 이런 작업은 dbactl로만 한다.

### 켜기

`controller.yaml`에 `web:`을 넣고 controller를 다시 시작한다. 기본은 꺼져 있다.

```yaml
web:
  listen: ":8444"                              # 8443은 agent용(agent_listen). 다른 포트를 쓴다
  cert_file: /etc/dba-controller/web.crt       # 사내 CA 인증서. 비우면 내부 CA로 발급
  key_file: /etc/dba-controller/web.key
  server_names: [dba.internal.example]         # 내부 CA로 발급할 때 인증서에 넣을 이름
  session_idle: 0                              # 0이면 유휴 로그아웃 없음 (기본)
  session_max: 12h
  trusted_proxies: []                          # 앞에 LB가 있을 때만. X-Forwarded-For를 믿을 주소
```

- **보안 그룹:** 8444는 사무실·VPN 대역에서만 열어 둔다. 평문 HTTP 포트는 없다.
- **시계:** OTP는 서버 시계로 계산한다. controller 서버에 NTP(AWS는 `169.254.169.123`)가 돌고 있는지 확인한다. 시계가 30초 넘게 틀어지면 모든 사람의 OTP가 실패한다.
- **동작 확인:** 브라우저로 `https://<이름>:8444/`를 연다. 로그인 화면이 나오고, 브라우저 개발자 도구의 네트워크 탭에 controller 밖으로 나가는 요청이 없어야 한다.

### 인증서

| 방법 | 할 일 |
|---|---|
| **사내 인증서**(권장) | `cert_file`·`key_file`에 사내 CA가 발급한 인증서와 키를 둔다. 키는 `dba-controller` 사용자만 읽게(0400) 한다. 운영자 PC는 이미 사내 CA를 믿으므로 따로 할 일이 없다. 인증서를 바꾸면 controller를 다시 시작한다 |
| **내부 CA로 발급** | `cert_file`을 비운다. controller가 내부 CA(`/var/lib/dba-controller/ca.crt`)로 `server_names`에 대한 인증서를 만든다. 운영자 PC에 `ca.crt`를 "신뢰할 수 있는 루트 인증 기관"으로 설치해야 경고 없이 열린다. 이 CA는 agent mTLS에도 쓰이므로 **`ca.key`는 절대 옮기지 않는다** |

### 계정

계정 ID는 운영자의 OS 사용자 이름이다. 역할이 먼저 있어야 계정을 만들 수 있다. 계정 관리는 admin만 한다.

```bash
dbactl role set alice prod operator         # 역할이 먼저
dbactl web user add alice                   # 임시 비밀번호는 ID와 같다
dbactl web user list                        # 상태, OTP 등록, 세션 수, 마지막 로그인
dbactl web user reset alice                 # 비밀번호를 잊었을 때. 임시 비밀번호를 ID로
dbactl web user reset alice --totp          # 휴대폰을 잃어버렸을 때: OTP도 다시 등록
dbactl web user disable alice               # 퇴사·휴직. enable로 되돌린다
```

- 처음 로그인하면 새 비밀번호(비어 있지만 않으면 된다. ID 그대로도 된다)를 정하고, OTP 앱에 QR을 등록한다. QR을 찍을 수 없으면 화면의 Base32 문자열을 입력한다. 휴대폰을 쓸 수 없는 곳에서는 하드웨어 TOTP 토큰이나 PC용 OTP 프로그램을 쓴다.
- `reset`·`disable`은 그 사람의 웹 세션을 바로 끊는다. 역할이 모두 없어진 계정은 다음 요청에서 세션이 끊긴다. 역할을 바꾸면 다음 요청부터 바뀐 역할로 동작한다.
- 비밀번호나 OTP가 틀려도 계정을 잠그지 않는다. 실패는 감사 로그(`web.login_failed`)에 남고, 같은 IP의 로그인 시도는 1분에 10회로 제한된다. 본인이 아닌 시도가 보이면 그 IP를 감사 로그에서 확인한다.
- 로그인 뒤 `session_max`(기본 12시간)가 지나면 로그아웃된다. 유휴 로그아웃은 기본으로 없고, `session_idle`을 주면 그 시간 동안 요청이 없을 때 로그아웃된다.

### 감사 로그

웹에서 한 일은 감사 로그 `params`에 `via: "web"`과 IP가 붙는다. 웹의 감사 로그 화면에서는 "웹" 칩으로 보인다. CLI로도 볼 수 있다.

```bash
dbactl audit list --actor alice --since -24h
dbactl audit list --action web.login_failed --since -168h   # -duration은 h·m·s 단위(-7d는 안 됨)
dbactl audit list --env prod --action job.create --limit 200
dbactl audit list --before <id>            # 더 오래된 쪽으로 넘기기
```

| 확인할 것 | action |
|---|---|
| 로그인 실패 | `web.login_failed` (계정은 잠그지 않는다) |
| 계정 관리 | `web.user_add`, `web.user_reset`, `web.user_disable`, `web.user_enable` |
| 웹에서 만든 Job·예약·정책 변경 | `job.create`, `job.cancel`, `schedule.create`, `backup_policy.put` (params의 `via`) |

### 알림 이력 (웹 메뉴 "알림 이력", `/alerts`)

controller가 Slack으로 보낸 알림(DESIGN 9.6)은 메타DB `alert_log`에 남고 90일 보관한다. "알림이 왔어야 하는데 안 왔다"를 확인할 때 쓴다.

```bash
dbactl alert list --since -24h
dbactl alert list --status failed            # 재시도까지 실패한 것 (오류 문구가 STATUS에 붙는다)
dbactl alert list --env prod --q db-prod-01  # 내용 포함 검색
dbactl alert list --env global               # env 없는 알림 (보존 주기, vault 등)
dbactl alert summary 1234                    # 알림 요약(서버가 있는 warning·critical, 로그 수집 L5, C3부터 기본 꺼짐)
dbactl alert summary 1234 --prompt           # 모델에 보낸 로그까지 (prod는 prod operator 이상)
```

알림 요약을 켜려면 ([log-collection.md](log-collection.md) 10.1):

```bash
read -rs K && printf %s "$K" | dbactl log secret set anthropic.api_key   # 모델 API 키. 넣으면 켜짐
# Slack 스레드에 붙이려면 bot token 방식으로 바꾼다: bot에 chat:write를 주고 채널에 초대한 뒤
read -rs T && printf %s "$T" | dbactl log secret set slack.bot_token
# controller.yaml: slack.webhooks_file 을 지우고 slack.bot_channels: {default: C0123ABCD, prod: C0456EFGH}
```

| 결과 | 뜻 | 할 일 |
|---|---|---|
| `sent` | Slack이 받았다 | 채널 설정(webhook이 가리키는 채널)을 확인 |
| `failed` | 3회 재시도까지 실패 | 오류 문구 확인. 404·403이면 webhook URL이 지워졌거나 바뀐 것 |
| `dropped` | 큐(1000건)가 차서 버림 | 짧은 시간에 알림이 몰렸다. controller 로그 확인 |
| `no_channel` | 그 env의 webhook(또는 채널)도 `default`도 없음 | `slack.webhooks_file`이나 `slack.bot_channels`에 키 추가 |
| `off` | Slack 설정 없이 기록만 함 | `slack.webhooks_file` 또는 `slack.bot_channels` 설정 |
| `muted`·`grouped` | 얼럿설정으로 보내지 않음(꺼 둠·최소 등급, 반복 묶기) | `dbactl alert rule list`, [operator-manual.md](operator-manual.md) 9.2 |
| `queued` | 보내기 전에 controller가 멈춤 | 재시작 시각과 비교 |

Prometheus(Alertmanager) 알림은 여기에 없다.

### 서버 수정 (프로그램별 설치·업그레이드·삭제·중지)

서버 상세의 `수정` 또는 dbactl로 한다. 설계와 규칙은 [server-edit.md](server-edit.md).

```bash
dbactl agent maintenance db-stg-01                 # 유지관리 시간·자동 업그레이드·보류 중인 유지관리 보기
dbactl agent maintenance db-stg-01 02:00-05:00     # 바꾸기: 매일 (KST, "default"로 기본값 03:00-06:00)
dbactl agent maintenance db-stg-01 sat 03:00-06:00 # 요일 지정 (mon,thu 02:00-04:00처럼 여럿도)
dbactl change plan  --host db-stg-01 --at maintenance --item mysql:update --item node_exporter:install
dbactl change apply --host db-stg-01 --at now --item mysqld_exporter:stop
dbactl change list --host db-stg-01 --active
dbactl change get <id>
dbactl change cancel <id>                          # 시작하지 않은 단계를 취소
```

- 한 서버에 끝나지 않은 변경은 하나만 있을 수 있다.
- 유지관리 시간에 건 변경은 끝 시각에서 단계별 최소 시간(엔진 30분, 나머지 5분)을 뺀 때까지 시작하지 못하면 취소된다. 다음 날로 넘어가지 않는다.
- 중지한 exporter·엔진은 재부팅해도 멈춘 채다. 알림·문제 목록·백업정책 실행에서 빠지므로, 오래 둘 때는 감사 로그(`change.create`)로 누가 왜 멈췄는지 확인한다.
- 엔진 삭제는 데이터를 남긴다. 결과의 `kept` 경로를 치우기 전에는 같은 서버에 엔진을 다시 설치할 수 없다.
- **변경 전 파일백업**: 확인 화면의 체크박스(기본 켬)와 dbactl 기본값으로, change의 1단계가 그 서버 설정 파일의 수동 파일백업(메모 "<change id>: 요약")이 된다. 필요 없으면 체크를 끄거나 `--no-conf-backup`. 파일을 저장소에 쓰지 못하면 그 단계에서 change가 멈춘다.

### 메이저 업그레이드 (MySQL 8.4→9.7→26.10, MongoDB 8.3→9.0, 도구·exporter)

설계는 [major-upgrade.md](major-upgrade.md). 한 번에 한 단계만 올린다.

```bash
dbactl upgrade check --host db-stg-01 --program mysql --repo mysql97        # 바꾸지 않고 점검(BLOCK이 없어야 진행)
dbactl change apply --host db-stg-01 --at maintenance --item mysql:major@mysql97 --confirm db-stg-01
dbactl change apply --host db-dev-01 --at now --item mongodb:major@mongodb90 --confirm db-dev-01
dbactl upgrade fcv --host db-dev-01 --confirm db-dev-01                     # 며칠 지켜본 뒤 MongoDB FCV 올리기
```

- 시작 전에 전체 DB백업이 있는지 본다. 24시간 안 DB백업이 없으면 확인 화면에 경고만 나오고 막지는 않는다. MySQL은 새 mysqld가 데이터를 바꾼 뒤 실패하면 DB복구 말고는 되돌릴 길이 없다.
- 엔진 메이저 단계는 유지관리 시간이 60분 이상 남아야 시작한다. MySQL은 느린 종료(`innodb_fast_shutdown=0`)와 데이터 사전 업그레이드로 큰 서버일수록 오래 걸린다.
- 결과가 `restore: true`(Slack Critical)면 새 메이저로 바뀐 데이터다. 서버는 멈춰 있거나 새 버전으로 떠 있다. 직전 DB백업으로 DB복구한다(이전 메이저 rpm을 다시 설치해도 데이터를 읽지 못한다).
- MongoDB는 FCV를 올리기 전까지 이전 메이저로 돌아갈 수 있다. FCV를 올린 뒤에는 돌아갈 수 없다.
- 새 메이저에 맞는 DB백업 도구 규칙(D15)이 없으면 `tool_compat`에서 막힌다. MongoDB는 시리즈마다 규칙이 필요하다: `dbactl compat set mongodb 9.0 --tool-repo mongodb-tools100 --tool mongodb-tools --min-tool 100.20.0 --note "..."`. MySQL은 기본 규칙(`*`, Shell ≥ 서버)이 맞춘다.
- 새 기본 설정은 `my.cnf.rpmnew`·`mongod.conf.rpmnew`로 남는다. 바뀐 기본값을 비교해 필요한 것만 옮긴다.

**agent가 업그레이드 도중 재시작되어 Job이 FAILED("agent restarted while the job was in RUNNING")가 되면** 수동으로 정리한다. 자동으로 이어 가지 않는다.

1. `rpm -q mysql`(또는 `mongodb`)로 어느 메이저가 설치되어 있는지, `ls /etc/yum.repos.d/`로 저장소 파일을 본다. `<과거 저장소>.repo.major`가 남아 있으면 교체 도중이었다.
2. 패키지가 없거나 과거 메이저면: 새 저장소 파일을 지우고 `<과거 저장소>.repo.major`를 `<과거 저장소>.repo`로 되돌린 뒤 과거 패키지를 설치하고 `systemctl enable --now mysqld`. 설정 파일이 `.rpmsave`로 남았으면 되돌린다.
3. 새 메이저가 설치되어 있으면: `<과거 저장소>.repo.major`를 지우고 서버를 시작해 본다. 오류 로그에 데이터 사전 업그레이드가 시작된 흔적이 있으면 과거 메이저로 돌아가지 말고 DB복구한다.
4. 정리한 뒤 `dbactl upgrade check`로 다시 점검한다.

### 권장 버전과 자동 마이너 업그레이드

설계는 [server-maintenance.md](server-maintenance.md). 서버 상세의 "보류 중인 유지관리"에서 업그레이드할 프로그램을 골라 `지금 적용` 또는 `다음 유지관리 시간에 적용`을 누르면 요약 화면을 거쳐 변경이 만들어진다.

```bash
dbactl recommend list
dbactl recommend set node_exporter 1.9.1            # 모든 env admin. 어느 서버의 저장소 목록에 있는 버전만
dbactl recommend set mysql 8.4.13                   # 엔진은 메이저(저장소)마다 하나
dbactl recommend clear mysql mysql84
dbactl auto-upgrade show                            # env 기본값 (처음에는 모두 꺼짐)
dbactl auto-upgrade env dev on                      # 그 env의 admin
dbactl auto-upgrade host db-prod-01 on|off|env      # operator. prod에서 켜는 것은 admin
```

- 권장 버전은 버전 목록·보류 중인 유지관리·롤아웃의 기본값이다. 없으면 저장소 최신을 권장으로 본다.
- 자동 마이너 업그레이드는 **권장 버전이 있는** 도구·exporter·모니터링·dba-agent만 올린다. 엔진은 아직 사람이 한다.
- 유지관리 시간 1시간 전에 controller가 `auto`가 만든 변경을 하나 예약한다. 보류 중인 유지관리에 `자동 예약`으로 보이고, `이번 건 건너뛰기`(변경 취소)로 그 시간만 건너뛴다.
- env 순서: dev는 권장 버전을 정한 뒤 바로, stg는 3일 뒤 + dev 서버가 모두 그 버전이 된 뒤, prod는 6일 뒤 + stg 서버가 모두 그 버전이 된 뒤.
- 자동 변경이 실패하면 그 권장 버전의 자동 업그레이드가 모든 서버에서 멈추고 알림이 간다(`recommend.halt`). 원인을 고친 뒤 같은 버전으로 `dbactl recommend set`을 다시 하면 이어진다(대기일은 처음 정한 때부터).
- 버전 목록은 agent가 6시간마다 저장소를 조회해 인벤토리로 보낸 것이다. 방금 올린 빌드는 서버 수정 화면의 `지금 다시 조회`로 본다.

### 롤아웃 (패키지 하나를 여러 서버에)

웹 `패키지` → 패키지 상세에서 서버를 고르거나 dbactl로 한다. 서버마다 변경(change)을 하나씩 만들어 묶는다. 설계는 [package-view.md 6장](package-view.md#6-실행-모델-롤아웃--서버별-change의-묶음).

```bash
dbactl rollout plan  --program node_exporter --action update --env dev,stg,prod --at maintenance
dbactl rollout apply --program mysql --action update --version 8.4.13.1 --hosts db-stg-01,db-prod-01 --at maintenance --confirm prod
dbactl rollout list --active
dbactl rollout get <id>                            # 서버별 변경과 상태, 빠진 서버와 이유
dbactl rollout cancel <id>                         # 끝나지 않은 서버를 모두 취소 (실행 중인 단계는 끝까지)
```

- 기본: 동시에 1대(`--max-parallel`), dev가 모두 끝난 뒤 stg, 그다음 prod(`--no-env-order`로 끔), 한 대가 실패·만료되면 시작하지 않은 서버를 취소(`--continue-on-failure`로 끔).
- 유지관리 시간에 건 롤아웃은 서버마다 자기 시간에 시작한다. env 순서는 그대로 지켜지므로, dev가 끝나지 않으면 stg는 그날 시간을 놓쳐 만료될 수 있고, 만료도 실패로 보아 나머지를 멈춘다.
- 끝나지 않은 변경이 있는 서버, 권한이 없는 서버, 할 일이 없거나 막힌 서버는 빠지고 이유가 남는다.
- 엔진 설치·삭제·중지는 롤아웃으로 하지 않는다. 서버 수정에서 한 대씩 한다.
- 웹 서버 목록의 여러 대 `agent 업데이트`·`엔진 업데이트`도 롤아웃 확인 화면으로 간다. 과거 `새 Job` 화면(`/jobs/new`)은 없어졌다. 수동 DB백업은 `/backups/new`, DB복구·restore_test는 `/restore`에서 만든다(과거 주소는 그리로 넘긴다). 반복 업데이트는 예약(백업정책)으로 한다.
- 감사: `rollout.create`, `rollout.cancel`, `rollout.succeeded`·`rollout.failed`(실패면 알림), 서버마다 `change.create`.

### datadog-agent

exporter처럼 서버 수정·롤아웃으로 설치·업그레이드·중지·시작·삭제한다. 처음 설치할 때 서버에 `/etc/datadog-agent/datadog.yaml`이 없으면 agent가 만든다(API 키, site, 서버 이름, 태그 `env:<env>`·`managed_by:dba-agent`, `dd-agent` 0640). 있으면 건드리지 않는다.

```bash
read -rs K && printf %s "$K" | dbactl datadog key set   # API 키 (모든 env의 admin, 감사 datadog.key_set)
dbactl datadog status                                  # 키가 있는지(값은 보이지 않음), site
```

- 키는 controller vault에 하나(모든 env 공용)다. agent는 자기에게 온 datadog-agent 설치·업그레이드 Job이 실행되는 동안에만 받는다(감사 `datadog.key_fetch`). 키를 바꿔도 이미 있는 `datadog.yaml`은 그대로다.
- site는 controller.yaml `datadog.site`(기본 `datadoghq.com`).
- 설치·시작 뒤 `datadog-agent health`가 2분 안에 통과해야 성공이다. `unhealthy forwarder`면 키가 틀렸거나 Datadog에 닿지 않는 것이다(`journalctl -u datadog-agent`에 403).
- MySQL·MongoDB 수집 설정(`conf.d`)은 관리하지 않는다.

### AWS CLI, CloudWatch agent

- `aws-cli-v2`: 엔진과 상관없이 설치·업그레이드·삭제한다(`--item aws-cli-v2:install`). 명령은 `/usr/local/bin/aws`.
- `amazon-cloudwatch-agent`: `/etc/cwagent/config.json`을 서버에 두고 설치하면 적용하고 시작한다. 설정 없이 설치하면 꺼진 채 `중지됨`으로 남고, 파일을 둔 뒤 `시작`하면 적용한다. 이미 적용한 설정은 바꾸지 않는다. 로그는 `/opt/aws/amazon-cloudwatch-agent/logs/`. 자세한 것은 [package-view.md](package-view.md) 2.3.

### 진단 수집 (웹 메뉴 "진단", `/diag`)

설계와 파일 읽는 법은 [diag.md](diag.md)(분석 순서는 9.6). 정책은 서버·엔진별이고 기본 꺼짐이다. 꺼져 있어도 수동 수집은 된다.

```bash
dbactl diag policy set db-prod-01 --engine mysql --enable                       # 내장 기본 트리거로 감시 (operator)
dbactl diag policy set db-prod-01 --engine mysql --trigger 'qps:status:Questions/s>20000x3'
dbactl diag capture db-prod-01 --engine mysql --run-time 30 --note "느려짐 신고"   # 지금 수집 (Job)
dbactl diag list --host db-prod-01 --since 24h
dbactl diag search <capture-id> '<쿼리 일부>'
dbactl diag download <capture-id>
```

- prod 수집의 내용(파일·그래프·검색·내려받기)은 operator 이상만 보고, 처음 열 때 감사 `diag.view`가 남는다. 삭제는 prod admin.
- 묶음은 controller 메타DB에 있고 `keep_days`(기본 14일)와 전체 상한 `diag.max_total_gib`(기본 20GiB)로 지워진다.

### 화면 확인 (개발·배포 전)

`go test ./test/e2e/ -run Screenshots`로 화면을 역할(admin, dev operator·prod viewer)과 테마별로 찍는다. 결과는 `test/e2e/out/screenshots/index.html`에서 본다. 이 테스트는 CSP 위반, JS 오류, controller 밖으로 나간 요청이 하나라도 있으면 실패한다. 웹을 바꾼 뒤에는 이 갤러리를 한 번 훑어본다.

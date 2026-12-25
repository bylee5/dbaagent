# dba-agent 운영자 매뉴얼

> 대상: DBA 운영자 · 기준: dba-agent v0.5.70 (2026-12-24)
>
> 화면으로 하는 방법은 [웹 UI 사용 가이드](webui-guide.md)에 있습니다. 이 문서는 컨트롤 서버의 `dbactl` 명령과 운영 절차를 다룹니다. 더 자세한 절차는 [operations.md](operations.md)에 있습니다.

## 1. 시작하기

### 1.1 dbactl 쓰는 법

- 컨트롤 서버(dba-controller가 도는 서버)에 **본인 OS 계정**으로 SSH 접속해서 씁니다. `ec2-user` 같은 공용 계정은 쓰지 않습니다. 감사로그에 OS 계정 이름이 남습니다.
- 명령은 controller의 로컬 소켓(`/run/dba-controller/api.sock`)으로 갑니다. 비밀번호 입력은 없습니다.
- 모든 명령은 `--json`으로 JSON을 출력할 수 있고, `dbactl <명령> --help`로 옵션을 봅니다.
- 시간 인자(`--since`, `--until`)는 `-30m`, `-1h`, `-24h`, RFC 3339, `"YYYY-MM-DD HH:MM"`(KST)를 받습니다. 감사로그는 `h·m·s` 단위만 받습니다(`-168h`는 되고 `-7d`는 안 됨).

```bash
dbactl whoami          # 내 OS 계정과 env별 역할
dbactl agent list      # 볼 수 있는 서버 목록
```

### 1.2 역할

| 역할 | 할 수 있는 것 |
| --- | --- |
| viewer | 모든 조회. 배포·롤아웃 계획 보기 |
| operator | 수동 DB백업, DB복구, 배포·롤아웃, 정책 변경, 실행 취소 (prod 위험 작업은 서버 이름 입력) |
| admin | prod in-place DB복구, prod 메이저 업그레이드·파일 복원, prod에서 백업 끄기, 자동 DB백업 삭제, 엔진 삭제, 역할·계정 관리 |

- 역할은 env(prod·stg·dev)마다 따로 줍니다. 역할 부여는 admin만 합니다.
- prod 위험 작업에는 `--confirm <서버 이름>`이 필요합니다.

```bash
dbactl role set alice prod operator
dbactl role set alice dev admin
```

## 2. 서버 등록 (dba-agent 설치)

1. controller에서 1회용 토큰을 발급합니다(기본 24시간, 최대 168시간).

   ```bash
   dbactl agent token --host db-prod-02 --env prod
   ```

2. DB 서버에 `dba-agent` rpm을 설치하고, 출력된 다섯 줄을 `/etc/dba-agent/agent.yaml` 위쪽의 같은 키와 바꿉니다.
3. agent를 켜고 등록을 확인합니다.

   ```bash
   systemctl enable --now dba-agent
   journalctl -u dba-agent -n 20        # "enrolled" 확인
   dbactl agent list                    # STATUS online
   ```

4. 등록이 끝나면 `agent.yaml`에서 `bootstrap_token` 줄을 지웁니다(한 번 쓰면 다시 쓸 수 없습니다).
5. 동작 확인: `dbactl job create --host db-prod-02 --type noop --wait` → `SUCCEEDED`.
6. 새 서버는 **자동 DB백업·파일백업·서버진단·로그 수집이 모두 꺼져 있습니다.** 아래 3~8장대로 필요한 것을 켭니다.

### 2.1 Windows 서버 (MSSQL)

자세한 설계는 [windows-mssql.md](windows-mssql.md)에 있습니다.

1. 토큰 발급은 같습니다(`dbactl agent token --host win-db-01 --env prod`).
2. Windows 서버에서 관리자 PowerShell로 설치합니다. 스크립트가 zip의 SHA256을 확인하고, `C:\Program Files\dba-agent`와 `C:\ProgramData\dba-agent`에 ACL(SYSTEM·Administrators)을 걸고, 서비스 `dba-agent`를 등록·시작합니다.

   ```powershell
   .\install-dba-agent.ps1 -RepoUrl https://<저장소> -Controller https://<controller>:9443 -AgentEnv prod -Token <토큰> -CaFingerprint <지문>
   Get-Content C:\ProgramData\dba-agent\logs\dba-agent.log -Tail 20   # "enrolled" 확인
   ```

3. SQL Server는 **혼합 인증 모드**여야 합니다. agent 계정을 한 번 만듭니다. 관리자 로그인은 터미널에서 숨김 입력으로 받고 agent 공개키로 봉인해 넘기며, 어디에도 남지 않습니다.

   ```bash
   dbactl mssql adopt win-db-01 --confirm win-db-01   # prod는 --confirm, 인스턴스가 둘 이상이면 --instance SQLEXPRESS
   ```

4. exporter는 서버 수정에서 windows_exporter·sql_exporter를 설치합니다. sql_exporter용 로그인 `dba_exporter`는 agent가 만들고 비밀번호를 vault(`mssql.dba_exporter`)에 맡깁니다.
5. PITR을 켜기 전에, 다른 도구(유지관리 계획, 백업 솔루션)가 로그 백업을 받고 있으면 끕니다. 받고 있으면 그 DB는 `DBAMSSQLLogChainBroken` 알림이 가고 dba-agent의 로그 백업이 멈춥니다.
6. agent 업데이트는 Linux와 같이 controller에서 합니다(`dba-agent:update`). 새 exe가 5분 안에 뜨지 않으면 옛 exe로 되돌립니다.

dba-agent 업데이트는 서버에 접속하지 않고 controller에서 합니다.

```bash
dbactl change apply --host db-dev-01 --at now --item dba-agent:update
dbactl rollout apply --program dba-agent --action update --env dev,stg,prod --at maintenance --confirm prod
```

## 3. 서버 수정과 패키지 배포

### 3.1 유지관리 시간

```bash
dbactl agent maintenance db-stg-01                    # 보기
dbactl agent maintenance db-stg-01 02:00-05:00        # 매일 (KST)
dbactl agent maintenance db-stg-01 sat 03:00-06:00    # 요일 지정
dbactl agent maintenance db-stg-01 default            # 기본값 03:00-06:00
```

### 3.2 서버 한 대 수정 (배포)

```bash
dbactl change plan  --host db-stg-01 --at maintenance --item mysql:update --item node_exporter:install   # 미리보기
dbactl change apply --host db-stg-01 --at now --item mysqld_exporter:stop
dbactl change list --host db-stg-01 --active
dbactl change get <id>
dbactl change cancel <id>          # 시작하지 않은 단계를 취소
```

- 작업: `install`, `update`, `remove`, `stop`, `start`, `major@<저장소>`.
- 한 서버에 끝나지 않은 배포는 하나만 있을 수 있습니다.
- 유지관리 시간에 건 배포가 시간 안에 시작하지 못하면 취소됩니다(다음 날로 넘어가지 않음).
- **변경 전 파일백업**이 기본으로 1단계에 들어갑니다. 빼려면 `--no-conf-backup`.
- 중지한 exporter·엔진은 재부팅해도 멈춘 채이고, 알림과 문제 목록에서 빠집니다.
- 엔진 삭제는 데이터를 남깁니다. 남은 경로를 치우기 전에는 같은 서버에 엔진을 다시 설치할 수 없습니다.

### 3.3 롤아웃 (여러 서버에)

```bash
dbactl rollout plan  --program node_exporter --action update --env dev,stg,prod --at maintenance
dbactl rollout apply --program mysql --action update --version 8.4.13.1 --hosts db-stg-01,db-prod-01 --at maintenance --confirm prod
dbactl rollout list --active
dbactl rollout get <id>
dbactl rollout cancel <id>
```

- 기본: 동시에 1대, dev → stg → prod 순서, 한 대가 실패하면 나머지를 취소합니다.
- 엔진 설치·삭제·중지는 롤아웃으로 하지 않고 서버마다 합니다.

### 3.4 권장 버전과 자동 마이너 업그레이드

```bash
dbactl recommend list
dbactl recommend set node_exporter 1.9.1     # 모든 env의 admin
dbactl auto-upgrade show
dbactl auto-upgrade env dev on               # 그 env의 admin
dbactl auto-upgrade host db-prod-01 on|off|env
```

- 자동 업그레이드는 권장 버전이 있는 도구·exporter·모니터링·dba-agent만 올립니다. **엔진은 사람이 합니다.**
- env 순서: dev는 바로, stg는 3일 뒤(dev 완료 후), prod는 6일 뒤(stg 완료 후).
- 자동 배포가 실패하면 그 버전의 자동 업그레이드가 모두 멈춥니다. 고친 뒤 `recommend set`을 다시 하면 이어집니다.

### 3.5 메이저 업그레이드

```bash
dbactl upgrade check --host db-stg-01 --program mysql --repo mysql97       # 점검만. BLOCK이 없어야 진행
dbactl change apply --host db-stg-01 --at maintenance --item mysql:major@mysql97 --confirm db-stg-01
dbactl upgrade fcv --host db-dev-01 --confirm db-dev-01                    # MongoDB: 며칠 지켜본 뒤 FCV 올리기
```

- 한 번에 한 단계만 올립니다(MySQL 8.4 → 9.7 → 26.10, MongoDB 8.3 → 9.0).
- **시작 전에 DB백업을 확인합니다.** MySQL은 새 버전이 데이터를 바꾼 뒤 실패하면 DB복구 말고는 되돌릴 길이 없습니다.
- 결과에 `restore: true`(Slack Critical)가 나오면 직전 DB백업으로 DB복구합니다.
- MongoDB는 FCV를 올리기 전까지만 이전 메이저로 돌아갈 수 있습니다.
- 새 기본 설정은 `my.cnf.rpmnew`·`mongod.conf.rpmnew`로 남습니다. 필요한 것만 옮깁니다.

## 4. DB백업

### 4.1 백업정책 (자동 DB백업·PITR)

```bash
dbactl backup policy set --env prod --host db-prod-01 --engine mysql --cron "0 3 * * *" --pitr
dbactl backup policy set --env prod --host db-prod-01 --engine mysql --keep-daily 7 --keep-weekly 4 --keep-monthly 12
dbactl backup policy set --env stg --host db-stg-restore --disabled       # 끄기 (prod는 admin)
```

| 옵션 | 기본 | 뜻 |
| --- | --- | --- |
| `--cron`, `--tz` | `0 3 * * *`, Asia/Seoul | 실행 시각 |
| `--pitr`, `--binlog-days` | 꺼짐, 7 | binlog·oplog·WAL 수집과 보관 일수 |
| `--method` | 엔진 기본 | MySQL·MongoDB logical, PostgreSQL physical(`pg_basebackup`), MSSQL native. MySQL `physical`은 XtraBackup(MySQL 8.4) |
| `--mode` | full | `incremental`은 MySQL physical만 (`--incr-cron`, `--incr-max`) |
| `--location` | s3 | `s3`, `local`, `both` |
| `--local-keep`, `--local-max-gb` | 2, 0 | 로컬에 남길 전체 사슬 수, 로컬 용량 상한(0은 없음) |
| `--keep-daily/weekly/monthly` | 7 / 4 / 12 | GFS 보존 |

- prod는 `--location both`를 권합니다. 로컬만 두면 서버를 잃을 때 DB백업도 잃습니다.

### 4.2 수동 DB백업

```bash
dbactl backup run --host db-prod-01 --engine mysql --note "스키마 변경 전" --wait
dbactl backup list --host db-prod-01
dbactl backup get <id>
dbactl backup copy <id>              # 로컬에만 있는 DB백업을 S3로
dbactl backup delete <id>            # 수동: operator(prod admin), 자동: admin
```

- 메모(`--note`)는 필수이고, 수동 DB백업은 지울 때까지 보관합니다.

## 5. DB복구

### 5.1 DB복구 실행

```bash
dbactl restore run --host db-stg-02 --backup <id> --mode new-host --plan     # 사전 확인만
dbactl restore run --host db-stg-02 --backup <id> --mode new-host --wait
dbactl restore run --host db-stg-01 --backup <id> --mode in-place --confirm db-stg-01 --wait
dbactl restore run --host db-stg-02 --backup <id> --mode partial --include shop,crm.orders --wait
dbactl restore run --host db-stg-02 --backup <id> --mode new-host --until 2026-12-20T14:30:00+09:00 --wait   # PITR
```

- **먼저 `--plan`으로 사전 확인을 봅니다.** 오류가 있으면 실행되지 않습니다.
- in-place는 기존 데이터를 `*.before-restore-<시각>`로 옮겨 둡니다. 확인 후 웹 DB복구 화면의 옛 데이터 디렉터리에서 지웁니다.
- prod → stg/dev DB복구는 admin만, dev/stg → prod는 금지입니다.
- PostgreSQL([postgresql.md](postgresql.md) 8장): physical DB백업은 new-host·in-place(`--until` 가능, 항상 새 timeline), logical DB백업은 new-host·in-place·partial(`--include`는 DB 이름, 기존 DB는 `<db>_before_restore_<시각>`로 남김). 같은 메이저 판으로만 복구합니다. physical 복구가 기동 단계에서 실패하면 옛 데이터를 되돌려 기동하고, 복구하던 데이터는 `*.failed-restore-<시각>`에 남깁니다. 로그 수집은 정책에 소스 `postgresql`을 더해야 켜집니다(`dbactl log policy set <host> --add postgresql`).
- 다른 서버로 DB복구할 때는 `dbactl conf show --host <원본> --engine mysql --backup <id>`로 그때의 설정(버퍼 풀, 문자셋, `lower_case_table_names` 등)을 먼저 확인합니다.

### 5.2 restore_test (주 1회 DB복구 시험)

- 원본과 같은 엔진·메이저 버전의 **전용 시험 서버**를 둡니다(디스크는 원본 데이터의 1.2배 이상). 다른 용도로 쓰지 않고, 시험 서버의 자체 DB백업은 끕니다.

```bash
dbactl restore test --host db-stg-restore --source db-stg-01 --engine mysql --wait
dbactl schedule create weekly-restore-test-db-stg-01 --type restore_test --env stg --host db-stg-restore \
  --params '{"engine":"mysql","source_host":"db-stg-01"}' --cron "0 6 * * 0" --window 2h
```

- prod DB백업을 stg 시험 서버에서 시험하려면 `source_env: prod`를 넣습니다(admin).
- 결과: `dbactl backup list`의 `VERIFIED` 열, 알림 `DBARestoreRTOExceeded`(목표 초과), `DBARestoreTestStale`(8일 넘게 성공 없음).

## 6. 파일백업

```bash
dbactl conf policy show
dbactl conf policy set db-prod-01 --on --every 5 --keep-days 400 --keep-min 10
dbactl conf policy set db-prod-01 --location both --local-max-mb 200
dbactl conf backup run db-prod-01 --note "my.cnf 손보기 전"         # 수동 파일백업
dbactl conf files --host db-prod-01                                  # 대상 파일
dbactl conf history --host db-prod-01 --engine mysql                 # 이력 (BY가 hand면 직접 수정)
dbactl conf diff --host db-prod-01 --engine mysql 20261201T031500Z   # 그때 → 지금
dbactl conf restore db-dev-03 --key <사본 키> --wait                  # 파일만 쓰기
dbactl conf restore db-prod-01 --key <사본 키> --restart --confirm db-prod-01 --wait   # 쓰고 재시작 (prod admin)
```

- 직접 수정(Job 밖에서 바뀐 것)만 Slack으로 알립니다(기본 prod warning, 그 밖 info). 모든 변경은 감사로그 `config.changed`에 남습니다.
- 복원은 지금 파일을 "복원 전" 사본으로 남기므로, 되돌릴 때는 그 사본으로 다시 복원합니다.
- `--restart`로 서비스가 뜨지 않으면 agent가 이전 파일로 되돌립니다. 엔진 재시작은 즉시이므로 유지관리 시간에 합니다.
- `DBAConfigCheckStale`(30분 넘게 비교 못 함)이 뜨면 `journalctl -u dba-agent | grep 'config check'`로 원인을 봅니다.

## 7. 서버진단

> 진단 수집은 ClickHouse에 저장됩니다(원본 묶음과 세션·status·OS 행). ClickHouse가 설정되지 않으면 서버진단은 꺼집니다. 웹 상세는 파일 원문·검색·내려받기만 있습니다([diag.md](diag.md) v2.0).

```bash
dbactl diag policy set db-prod-01 --engine mysql --enable              # 기본 트리거로 감시
dbactl diag policy set db-prod-01 --engine mysql --trigger 'qps:status:Questions/s>20000x3'
dbactl diag capture db-prod-01 --engine mysql --run-time 30 --note "느려짐 신고"   # 지금 수집
dbactl diag list --host db-prod-01 --since 24h
dbactl diag search <capture-id> '<쿼리 일부>'
dbactl diag download <capture-id>
```

- 정책이 꺼져 있어도 수동 수집은 됩니다. 보존은 정책의 `keep_days`(기본 30일, failed는 7일)이고 ClickHouse TTL이 지웁니다. 전체 상한은 `diag.max_total_gib`(기본 100GiB)이며 넘으면 오래된 수집부터 지우고 Slack에 경고합니다.
- 옛 메타DB 수집(v1.1)은 옮기지 않습니다. 메타DB 마이그레이션 `0030`이 지우므로 필요한 것은 올리기 전에 `dbactl diag download`로 받아 둡니다.
- prod 수집 내용은 operator 이상만 보고, 처음 열 때 감사 `diag.view`가 남습니다.

## 8. 로그 수집

> 로그 수집은 수집·저장까지 맡습니다. 집계 조회는 없고, 로그인 실패 급증 알림과 알림 요약은 기본 꺼짐입니다(`log.auth_fail.enabled`, `log.summary.enabled`, [log-collection.md](log-collection.md) LA47).

### 8.1 수집 켜기

```bash
dbactl log policy set db-prod-01 --enable
dbactl log policy set db-prod-01 --sources mysql_error,mysql_slow,journal:system --backfill-hours 2
dbactl log policy set db-prod-01 --drop mysql_general
dbactl log status                      # 출처마다 상태·지연·오류
```

- 원격 출처(RDS·Aurora, agent 없는 EC2)는 모든 env의 admin이 `dbactl log source add`, `dbactl log ec2 map`으로 등록합니다.

### 8.2 조회

```bash
dbactl log search --host db-prod-01 --since -1h --level error
dbactl log slow --host db-prod-01 --since -24h --wide                    # fingerprint·digest도 보임
dbactl log slow --host db-prod-01 --digest 0x<32자>                       # pt-query-digest의 query ID로
dbactl log queries --env prod --op FAILED_CONNECT --since -1h             # 로그인 실패
dbactl log changes --host db-prod-01 --kind security --since -7d          # 권한 변경·DROP·계정 추가
dbactl log search --host db-prod-01 --q 'Access denied' --before <시각>    # 다음 100건
```

- 기간은 최대 7일, 최신순 100건입니다. 더 있으면 끝에 `--before` 값이 나옵니다.
- prod 쿼리 원문과 fingerprint는 prod operator 이상만 보고, 감사 `log.view`가 남습니다.
- 반복되는 정상 로그인 실패(모니터링 계정 등)는 `dbactl log auth-exception`으로 급증 알림에서 뺍니다.

## 9. 얼럿 (Slack 알림)

### 9.1 얼럿로그 확인

"알림이 왔어야 하는데 안 왔다"를 확인할 때 씁니다. 90일 보관합니다.

```bash
dbactl alert list --since -24h
dbactl alert list --status failed
dbactl alert list --env prod --q db-prod-01
dbactl alert summary <id>               # 얼럿 요약
dbactl alert summary <id> --prompt      # 모델에 보낸 로그까지 (prod는 prod operator 이상)
```

| 결과 | 뜻 | 할 일 |
| --- | --- | --- |
| `sent` | Slack이 받음 | 채널 설정 확인 |
| `failed` | 3회 재시도까지 실패 | 오류 문구 확인. 404·403이면 webhook이 지워졌거나 바뀜 |
| `dropped` | 큐(1000건)가 차서 버림 | 알림이 몰림. controller 로그 확인 |
| `no_channel` | 그 env와 default 채널이 모두 없음 | `slack.webhooks_file` 또는 `slack.bot_channels`에 추가 |
| `off` | Slack 설정 없이 기록만 | Slack 설정 |
| `queued` | 보내기 전에 controller가 멈춤 | 재시작 시각과 비교 |

- Prometheus(Alertmanager) 알림은 여기에 없습니다. Alertmanager에서 봅니다.

### 9.2 얼럿 요약 켜기

1. Slack bot에 `chat:write` 권한을 주고 알림 채널에 초대합니다.
2. bot token과 모델 API 키를 vault에 넣습니다(화면에 값이 남지 않게 `read -rs`로 입력).

   ```bash
   read -rs T && printf %s "$T" | dbactl log secret set slack.bot_token
   read -rs K && printf %s "$K" | dbactl log secret set anthropic.api_key
   ```

3. `controller.yaml`에서 `slack.webhooks_file`을 지우고 `slack.bot_channels: {default: <채널 ID>, prod: <채널 ID>}`를 넣은 뒤 controller를 다시 시작합니다.

- 요약 대상: 서버가 지정된 warning·critical 알림. 같은 서버는 10분에 한 번.
- 모델 API 키가 없으면 요약하지 않습니다. 끄려면 `log.summary.enabled: false`.

## 10. 웹 UI 계정 관리 (admin)

```bash
dbactl role set alice prod operator     # 역할이 먼저 있어야 함
dbactl web user add alice               # 임시 비밀번호는 ID와 같음
dbactl web user list
dbactl web user reset alice             # 비밀번호 분실
dbactl web user reset alice --totp      # 휴대폰 분실: OTP 다시 등록
dbactl web user disable alice           # 퇴사·휴직 (enable로 되돌림)
```

- 웹에서는 비밀 조회, vault, 역할·토큰 발급, 호환표 수정, 보존 수동 실행을 할 수 없습니다. dbactl로만 합니다.
- 로그인 실패로 계정을 잠그지 않습니다. 실패는 감사로그 `web.login_failed`에 남고, 같은 IP는 1분에 10회로 제한됩니다.

## 11. 감사로그

```bash
dbactl audit list --actor alice --since -24h
dbactl audit list --action web.login_failed --since -168h
dbactl audit list --env prod --action job.create --limit 200
dbactl audit list --before <id>          # 더 오래된 쪽으로
```

| 확인할 것 | action |
| --- | --- |
| 로그인 실패 | `web.login_failed` |
| 웹에서 만든 실행·예약·정책 변경 | `job.create`, `job.cancel`, `schedule.create`, `backup_policy.put` (params의 `via: web`) |
| 서버 수정·롤아웃 | `change.create`, `rollout.create`, `rollout.failed` |
| 설정 파일 변경 | `config.changed` |
| 원문 조회 | `diag.view`, `log.view` |

## 11.1 DB 계정 비밀번호 교체

agent가 만든 DB 계정(MySQL `exporter`·`root`·`dba_agent`, MongoDB `dba_exporter`·`dba_backup`·`dba_admin`, MSSQL `dba_exporter`·`dba_agent`, PostgreSQL `dba_exporter`·`dba_agent`)의 비밀번호를 새 무작위 값으로 바꿉니다. 애플리케이션 계정은 대상이 아닙니다. 자세한 규칙은 [credential-rotate.md](credential-rotate.md).

```bash
dbactl credential status                       # 서버·엔진·계정마다 vault 버전, 바뀐 날, 다음 교체 예정
dbactl credential rotate db-stg-01 --engine mysql --wait
dbactl credential rotate db-stg-01 --engine mysql --account dba_agent
dbactl credential rotate db-prod-01 --engine mysql --confirm db-prod-01   # prod는 admin
dbactl credential rotate db-prod-01 --engine mysql --confirm db-prod-01 --not-before 2026-12-26T03:00:00+09:00
```

- 순서: vault에 새 값 → DB → 서버의 비밀 파일 → exporter 재시작 → 새 값으로 접속 확인. 한 계정이 실패하면 그 계정은 이전 값으로 되돌리고 vault에도 이전 값을 새 버전으로 넣습니다. 끝나면 vault 최신 버전이 항상 DB 값과 같습니다.
- 비밀번호 값은 화면·결과·감사로그에 나오지 않습니다. 필요하면 `dbactl secret get`(admin).
- 같은 엔진의 DB백업·DB복구와 겹치지 않습니다(인스턴스 잠금).
- 주기 교체: controller 설정 `credential.rotate_days`(기본 0 = 끔)를 정하면 controller가 하루 한 번 보고, 그보다 오래된 엔진에 **다음 유지관리 시간**으로 교체 Job을 만듭니다(만든 사람 `scheduler`). 실패하면 기존 Job 실패 알림이 갑니다.

## 12. 장애 시 동작

| 상황 | 동작 | 확인 |
| --- | --- | --- |
| controller 중단 | agent는 마지막 정책으로 **DB백업과 binlog·oplog 업로드를 계속**합니다. 기록은 돌아오면 1분 안에 전달됩니다. 1회성 실행·예약·보존 삭제는 미뤄집니다 | `DBAAgentControllerDisconnected` |
| 실행 중 agent 재시작 | 그 실행은 `FAILED: agent restarted …`로 보고됩니다. 끊긴 in-place DB복구의 기존 데이터는 `*.before-restore-<시각>`에 있습니다 | `dbactl job get <id>` |
| S3 장애 | DB백업은 실패로 기록되고 Slack 경고. binlog·oplog는 재시도하고 15분 넘게 밀리면 `DBAPITRLagHigh` | `dbactl backup list --status failed` |
| Slack 장애 | 3회 재시도 후 버림. controller 동작에는 영향 없음 | 얼럿로그 `failed` |
| master key·CA 분실 | controller가 기동을 거부합니다. 키 백업에서 복원합니다(13장) | `journalctl -u dba-controller` |

메이저 업그레이드 도중 agent가 재시작되어 실패했다면 자동으로 이어 가지 않습니다. `rpm -q mysql`과 `/etc/yum.repos.d/`의 `.repo.major` 파일로 상태를 보고 손으로 정리한 뒤 `dbactl upgrade check`로 다시 점검합니다.

## 13. 정기 점검

| 주기 | 할 일 |
| --- | --- |
| 매일 | 얼럿로그 `failed`·`dropped`, 서버 목록의 문제 필터(PITR 지연, 인증서 만료 임박, exporter 멈춤, DB백업 늦음) |
| 주 1회 | restore_test 결과와 RTO, `dbactl log status` 오류 |
| 분기 1회 | **master key 복원 연습** (아래) |
| 키를 바꾼 뒤 | `dbactl vault rekey`나 메타DB 비밀번호 변경 뒤 바로 `dbactl vault export` |

**master key 복원 연습 (운영 영향 없음)**

1. passphrase를 나눠 가진 두 사람이 모입니다.
2. S3 `controller-keys/`에서 최신 키 백업을 임시 디렉터리로 받습니다.
3. 다른 디렉터리에 풀어 현재 파일과 비교합니다.

   ```bash
   d=$(mktemp -d)
   dba-controller -restore-keys dba-controller-keys-YYYYMMDD.age -restore-root $d
   for f in etc/dba-controller/keys/master.key var/lib/dba-controller/ca.key var/lib/dba-controller/ca.crt etc/dba-controller/secrets/mysql.cnf; do
     cmp $d/$f /$f && echo "same: /$f"
   done
   rm -rf $d dba-controller-keys-YYYYMMDD.age
   ```

4. 다르면 바로 `dbactl vault export`를 다시 하고 S3에 올립니다.
5. 날짜, 참가자, 결과를 기록합니다.

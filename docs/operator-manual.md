# dba-agent 운영자 매뉴얼

> 대상: DBA 운영자 · 기준: 설계 문서 v0.5.99 · dba-agent v1.7.0 (2026-12-31)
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

3. SQL Server가 없는 서버는 dba-agent로 설치할 수 있습니다(11.5). 설치하면 agent 계정까지 만들어지므로 아래 adopt는 하지 않습니다. 이미 설치된 SQL Server는 **혼합 인증 모드**여야 합니다. agent 계정을 한 번 만듭니다. 관리자 로그인은 터미널에서 숨김 입력으로 받고 agent 공개키로 봉인해 넘기며, 어디에도 남지 않습니다.

   ```bash
   dbactl mssql adopt win-db-01 --confirm win-db-01   # prod는 --confirm, 인스턴스가 둘 이상이면 --instance SQLEXPRESS
   ```

4. exporter는 서버 수정에서 windows_exporter·sql_exporter를 설치합니다. sql_exporter용 로그인 `dba_exporter`는 agent가 만들고 비밀번호를 vault(`mssql.dba_exporter`)에 맡깁니다.
5. PITR을 켜기 전에, 다른 도구(유지관리 계획, 백업 솔루션)가 로그 백업을 받고 있으면 끕니다. 받고 있으면 그 DB는 `DBAMSSQLLogChainBroken` 알림이 가고 dba-agent의 로그 백업이 멈춥니다.
6. agent 업데이트는 Linux와 같이 controller에서 합니다(`dba-agent:update`). 새 exe가 5분 안에 뜨지 않으면 과거 exe로 되돌립니다.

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
dbactl change apply --host db-stg-01 --at maintenance --item mysql:major@mysql97 --db-backup --confirm db-stg-01   # 엔진 단계 앞에 수동 DB백업
dbactl change apply --host db-dev-01 --at now --item dba-agent:major@dba-agent2 --confirm db-dev-01                # dba-agent 메이저 교체
dbactl change apply --host db-dev-01 --at maintenance --item postgresql:major@postgresql20 --db-backup --confirm db-dev-01   # PostgreSQL(pg_upgrade --link)
```

- 한 번에 한 단계만 올립니다(MySQL 8.4 → 9.7 → 26.10, MongoDB 8.3 → 9.0).
- **시작 전에 DB백업을 확인합니다.** MySQL은 새 버전이 데이터를 바꾼 뒤 실패하면 DB복구 말고는 되돌릴 길이 없습니다.
- 결과에 `restore: true`(Slack Critical)가 나오면 직전 DB백업으로 DB복구합니다.
- MongoDB는 FCV를 올리기 전까지만 이전 메이저로 돌아갈 수 있습니다.
- 새 기본 설정은 `my.cnf.rpmnew`·`mongod.conf.rpmnew`로 남습니다. 필요한 것만 옮깁니다.
- `--db-backup`(화면의 `변경 전 수동 DB백업`)은 엔진 단계 바로 앞에 그 엔진의 수동 DB백업을 받습니다. 백업 정책의 방식·저장 위치를 쓰고, 실패하면 뒤 단계는 취소됩니다. 데이터가 크면 유지보수 시간을 넘길 수 있으니 미리 따로 받는 편이 낫습니다.
- PostgreSQL 메이저 업그레이드(v0.5.78)는 같은 서버에서 `pg_upgrade --link`로 하고, `--db-backup`이 없으면 계획이 막습니다. 확장(`plpgsql` 말고)이 있거나 복제 중이면 점검에서 막힙니다. 과거 클러스터는 `<datadir>.old-<시각>`에 남으니 새 메이저가 잘 돌면 지웁니다. PITR은 업그레이드 뒤 첫 physical DB백업부터 다시 됩니다([postgresql.md](postgresql.md) 15장).
- dba-agent 메이저 교체(`dba-agent:major@dba-agent2`)는 컨트롤 서버를 먼저 올린 뒤 합니다. 저장소를 바꾸고 설치한 뒤 새 agent가 이어서 끝냅니다. 설치가 실패하면 원래 저장소로 돌아갑니다.
- 복제 중인 서버의 메이저 업그레이드는 3.6의 순차 메이저 업그레이드로 합니다.

### 3.6 이중화 (replica·전환·순차 업그레이드)

자동 failover는 하지 않습니다. 여러 서버에 걸친 작업은 Job을 앞 Job이 끝나야 시작하도록 묶어 만들고, 하나가 실패하면 뒤는 취소됩니다. 모든 명령은 `--plan`으로 먼저 점검하고, prod는 admin과 `--confirm`이 필요합니다([ha.md](ha.md)).

- 복제 상태(이중화 1단계, [ha.md](ha.md)): 서버 목록·상세에 역할·지연·멤버가 보이고, 복제가 멈추거나 지연이 300초를 넘으면 알림이 갑니다. `dbactl agent get <host> --json`의 `inventory.instances[].replication`으로도 봅니다. 자동 failover는 하지 않습니다.
- MySQL replica 만들기(v0.5.80, [ha.md](ha.md) 6장): 새로 설치한 같은 env·같은 메이저의 서버를 원본의 replica로 만듭니다. 먼저 `dbactl replica setup --source db-stg-01 --replica db-stg-02 --plan`으로 점검하고, `--plan` 없이 실행하면 원본에 복제 계정 → replica에 원본 DB백업 DB복구 → 복제 시작의 Job 3개가 차례로 돕니다(`--wait`로 끝까지 기다림). prod는 admin과 `--confirm <replica>`가 필요합니다. 원본에는 DB백업 이후의 binlog가 남아 있어야 합니다. 복제 계정 비밀번호는 vault(원본의 `mysql.dba_repl`)에 있고 사람이 다룰 일은 없습니다.
- MongoDB 멤버 추가(v0.5.80): `dbactl replica setup --engine mongodb --source <PRIMARY> --replica <새 서버> --plan`으로 점검하고 실행합니다. 새 서버는 데이터를 비우고(과거 디렉터리는 옆에 남음) initial sync로 채워집니다. 투표 멤버가 짝수가 되지 않도록 두 번째 멤버는 투표 없이 두고 세 번째를 더할 때 함께 올립니다.
- MySQL 전환(v0.5.80): `dbactl replica switchover --primary <원본> --replica <replica> --plan`으로 점검하고 실행합니다(prod는 admin과 `--confirm <원본>`). 원본이 쓰기를 멈추고 replica가 따라잡으면 replica가 새 원본이 되고 과거 원본은 그 replica가 됩니다. replica가 60초 안에 따라잡지 못하면 원본이 스스로 쓰기를 다시 엽니다. 응용 접속(DNS·프록시)은 끝난 뒤 직접 바꿉니다.
- MySQL 수동 승격 뒤 정리(v0.5.92, [ha.md](ha.md) 7.8): 원본이 죽어 replica를 수동으로 승격했다면, 과거 원본을 `super_read_only=ON`으로 다시 띄우고 `dbactl replica backfill --old <과거 원본> --new <새 원본> --wait`로 과거 원본에만 남은 트랜잭션과 충돌을 봅니다. 충돌이 없으면 `--execute`(prod는 `--confirm <새 원본>`)로 새 원본에 적용합니다. 새 원본에 pt-binlog-backfill이 있어야 하고, 끝나면 과거 원본은 `replica setup`으로 다시 만듭니다.
- MongoDB 전환(v0.5.81): `dbactl replica switchover --engine mongodb --primary <PRIMARY> --replica <SECONDARY> --plan`으로 점검하고 실행합니다. 대상의 priority를 가장 높게 올린 뒤 PRIMARY가 물러나, 몇 초 안에 대상이 PRIMARY가 됩니다. 투표권 없는 멤버(두 번째로 더한 멤버)는 PRIMARY가 될 수 없어 거절됩니다. replica set 연결 문자열을 쓰는 응용은 따로 바꿀 것이 없습니다.
- MongoDB 멤버 제거(v0.5.81): `dbactl replica remove --primary <PRIMARY> --member <host:port> --plan`. PRIMARY는 뺄 수 없습니다(먼저 전환). 빠진 서버의 mongod는 REMOVED 상태로 남고, 다시 넣을 때는 멤버 추가와 같은 명령을 씁니다.
- MySQL replica에서 DB백업(v0.5.81): replica 서버에 DB백업 정책을 두거나 `dbactl backup run --host <replica>`로 돌리면, 논리 DB백업은 replica의 SQL 스레드를 잠깐 멈추고 원본에 부담 없이 잠금 없는 덤프를 받은 뒤 다시 켭니다. 그동안과 따라잡는 동안 복제 알림은 오지 않습니다. 이 DB백업으로 PITR을 하려면 replica에도 binlog 수집을 켭니다.
- MySQL 순차 메이저 업그레이드(v0.5.81): `dbactl replica upgrade --primary <원본> --replica <replica> --repo mysql2610 --plan`으로 점검하고(먼저 두 서버 모두 `dbactl upgrade check`), `--confirm <원본>`과 함께 실행합니다. replica를 먼저 올리고, 전환해 새 원본으로 만든 뒤, 과거 원본을 올려 새 원본의 replica로 붙입니다. 쓰기는 전환하는 몇 초만 멈춥니다. 응용 접속은 전환이 끝나면 새 원본으로 옮깁니다.
- MongoDB replica set 순차 메이저 업그레이드(v0.5.82): `dbactl replica upgrade --engine mongodb --primary <PRIMARY> --replica <먼저 PRIMARY가 될 SECONDARY> --repo mongodb90 --plan`으로 점검하고 `--confirm <PRIMARY>`와 함께 실행합니다. SECONDARY를 모두 먼저 올리고, `--replica`로 PRIMARY를 넘긴 뒤, 과거 PRIMARY를 올립니다. 모든 멤버를 agent가 관리해야 하고 `--replica`에 투표권이 있어야 합니다. featureCompatibilityVersion은 그대로이니 다 잘 돌면 `mongodb_fcv`로 올립니다.
- PostgreSQL standby 만들기(v0.5.83, [ha.md](ha.md) 6.4): 같은 env·같은 메이저로 새로 설치한 서버에서 `dbactl replica setup --engine postgresql --source <원본> --replica <새 서버> --plan`으로 점검하고 실행합니다. DB백업 대신 `pg_basebackup`으로 원본을 바로 복사합니다. 원본의 `listen_addresses`가 기본값(localhost)이면 원본을 한 번 재시작해야 하므로 `--restart`를 붙여야 진행됩니다(없으면 아무것도 바꾸지 않고 멈춤). standby는 원본과 같은 DB 계정·비밀번호를 씁니다. 비밀번호 교체는 원본에서만 하면 되고(standby에 요청하면 거절됨), 끝나면 컨트롤 서버가 standby에 새 값을 넣는 `secret_restore`를 자동으로 만듭니다. standby를 버릴 때는 원본의 replication slot(`dba_<서버 이름>`)을 지웁니다(남으면 WAL이 최대 20GB 쌓임).
- PostgreSQL 전환(v0.5.83, [ha.md](ha.md) 7.7): `dbactl replica switchover --engine postgresql --primary <원본> --replica <standby> --plan`으로 점검하고 실행합니다. 원본을 깨끗이 멈추고 standby가 마지막 WAL까지 받았는지 확인한 뒤 standby를 승격하고, 과거 원본은 데이터 복사 없이 새 원본의 standby로 붙습니다(실습 약 10초 쓰기 멈춤). 마지막 단계가 실패하면 과거 원본은 일부러 멈춘 채로 남으니 `replica setup --engine postgresql`로 다시 만듭니다. 응용 접속은 끝난 뒤 직접 바꿉니다.
- 새 서버로 옮겨 올리는 방식은 기능이 없습니다. 새 서버 설치 → new-host DB복구 → 전환 순서로 수동으로 합니다([major-upgrade.md](major-upgrade.md) 11.3).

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
| `--method` | 엔진 기본 | MySQL·MongoDB logical, PostgreSQL physical(`pg_basebackup`), MSSQL native. MySQL `physical`은 XtraBackup(서버 MySQL 메이저와 같은 저장소 `xtrabackup84`·`xtrabackup97`의 `percona-xtrabackup`, 서버 수정에서 설치) |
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
dbactl restore run --host db-stg-01 --backup <id> --mode partial --include app.orders --until 2026-12-20T14:30:00+09:00 --wait   # MySQL 테이블 시점 DB복구
```

- **먼저 `--plan`으로 사전 확인을 봅니다.** 오류가 있으면 실행되지 않습니다.
- in-place는 기존 데이터를 `*.before-restore-<시각>`로 옮겨 둡니다. 확인 후 웹 DB복구 화면의 과거 데이터 디렉터리에서 지웁니다.
- prod → stg/dev DB복구는 admin만, dev/stg → prod는 금지입니다.
- PostgreSQL([postgresql.md](postgresql.md) 8장): physical DB백업은 new-host·in-place(`--until` 가능, 항상 새 timeline), logical DB백업은 new-host·in-place·partial(`--include`는 DB 이름, 기존 DB는 `<db>_before_restore_<시각>`로 남김). 같은 메이저 판으로만 복구합니다. physical 복구가 기동 단계에서 실패하면 과거 데이터를 되돌려 기동하고, 복구하던 데이터는 `*.failed-restore-<시각>`에 남깁니다. 로그 수집은 정책에 소스 `postgresql`을 더해야 켜집니다(`dbactl log policy set <host> --add postgresql`).
- MySQL 테이블 시점 DB복구(v0.5.91, [mysql-ops.md](mysql-ops.md) 4): partial에 `--until`을 주면 논리 DB백업에서 `--include` 테이블만 불러온 뒤, S3의 binlog에서 그 테이블 행 변경만 DB백업 위치부터 `--until` 직전까지 다시 적용하고 `verify`로 확인합니다. 다른 테이블은 그대로입니다. 대상에 같은 이름이 없어야 하므로 잘못 바뀐 테이블은 먼저 이름을 바꿔 둡니다(`RENAME TABLE app.orders TO app.orders_bad`). 서버에 `pt-binlog-backfill`(저장소 `pt-binlog-backfill0`)이 있어야 하고, 없으면 `--plan`에서 거절됩니다. DDL과 statement 형식 변경은 다시 적용하지 않습니다. 결과(테이블, 다시 적용한 행 변경 수, binlog 수, 검증)는 `dbactl job get <id>`와 웹 실행 상세에 나옵니다. MongoDB·PostgreSQL의 partial + until은 거절됩니다.
- 다른 서버로 DB복구할 때는 `dbactl conf show --host <원본> --engine mysql --backup <id>`로 그때의 설정(버퍼 풀, 문자셋, `lower_case_table_names` 등)을 먼저 확인합니다.

#### 5.1.1 다른 환경으로 복구할 때 마스킹

```bash
dbactl mask set app-users --engine mysql --rule app.users.email=email --rule app.users.phone=keep_last4 \
  --rule app.users.name=fixed:회원 --note "회원 개인정보"        # prod admin
dbactl restore run --host db-stg-01 --backup <prod DB백업> --mode partial --include app --mask-set app-users --wait
```

- prod DB백업을 stg·dev 서버로 복구하면 `--mask-set` 또는 `--no-mask`가 꼭 있어야 합니다. `--no-mask`는 감사 로그에 남습니다.
- 복구가 끝난 뒤 같은 Job에서 마스킹하고, 규칙마다 바뀐 행 수를 출력합니다. 복구되지 않은 표의 규칙은 건너뜁니다.
- 규칙이 컬럼에 맞지 않으면(길이·종류·NOT NULL) Job이 실패하고 "NOT fully masked"라고 나옵니다. 복구된 데이터를 지우거나 수동으로 마스킹합니다.
- 복구 직후 마스킹 전까지 원래 값이 잠깐 있으니 대상 서버 접속을 막아 둡니다. 자세한 것은 [masking.md](masking.md).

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
dbactl conf backup run db-prod-01 --note "my.cnf 고치기 전"         # 수동 파일백업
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
dbactl diag policy set db-dev-01 --engine postgresql --trigger 'tps:pg_stat:xact_commit/s>20000x3'
dbactl diag list --host db-prod-01 --since 24h
dbactl diag search <capture-id> '<쿼리 일부>'
dbactl diag download <capture-id>
```

- PostgreSQL(v0.5.78)은 값 `pg_stat`(var `connections`·`active`·`idle_in_xact`·`lock_waits`·`longest_xact`, 누적이라 `/s`로 쓰는 `xact_commit`·`xact_rollback`·`deadlocks`·`temp_bytes`·`tup_returned`)과 `replica_lag`·`cpu`를 씁니다. 수집 파일은 `pgstat`·`pg-activity`·`pg-lock-waits`(1초마다), `pg-settings`·`pg-stat-database`·`pg-replication`입니다([postgresql.md](postgresql.md) 13장).
- 정책이 꺼져 있어도 수동 수집은 됩니다. 보존은 정책의 `keep_days`(기본 30일, failed는 7일)이고 ClickHouse TTL이 지웁니다. 전체 상한은 `diag.max_total_gib`(기본 100GiB)이며 넘으면 오래된 수집부터 지우고 Slack에 경고합니다.
- 과거 메타DB 수집(v1.1)은 옮기지 않습니다. 메타DB 마이그레이션 `0030`이 지우므로 필요한 것은 올리기 전에 `dbactl diag download`로 받아 둡니다.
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
- dbactl로 S3·CloudWatch 출처를 볼 때: `dbactl log source browse --env prod --kind cloudwatch --group-prefix dms-`(그룹 목록), `--group <그룹>`(스트림 목록), `--kind s3 --bucket <버킷>`(접두사). `--region`을 빼면 `ap-northeast-2`입니다. DMS 태스크 로그는 `--format dms_task --host-by group --host-from '^(?P<host>.+)$'`로 등록하면 로그 그룹 이름(DMS 인스턴스 이름)이 서버 이름이 됩니다.
- S3 버킷이나 CloudWatch 로그 그룹을 따로 읽는 출처는 그 env의 admin이 웹 로그수집 › 수집 정책의 "출처 추가"로 등록합니다(양식에서 CloudWatch Logs·S3를 고름). 원격 출처 표의 "읽는 주기"는 0이면 기본값(CloudWatch 계열 30초, S3 60초)이며 실시간 수집이 아닙니다. "읽어 보기"로 처음 몇 줄이 어떻게 나뉘는지 확인한 뒤 저장하고, AWS가 거부하면 화면에 나온 IAM 정책을 controller 서버 Role에 더합니다.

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

**수동 패키지 변경**: 서버에서 dba-agent를 거치지 않고 rpm을 설치·업그레이드·삭제하면, 다음 인벤토리(5분 안)에 "dba-agent 실행 없이 패키지가 바뀌었습니다." 아래에 `서버: db-prod-01`, `패키지: mysql 8.4.3 -> 8.4.4`를 줄마다 적어 알립니다(prod warning, 그 밖 info). 웹·dbactl의 Job이 바꾼 것은 알리지 않고 감사로그 `package.changed`에만 남습니다. 수동 변경이 의도한 것이면 둡니다. 아니면 누가 바꿨는지 확인하고, 웹 서버 수정이나 `dbactl change`로 원하는 버전에 맞춥니다.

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
| `muted` | 최소 등급보다 낮거나 꺼 둔 종류라 보내지 않음 | 얼럿설정(9.2) 확인 |
| `grouped` | 반복 묶기 시간 안의 같은 알림이라 보내지 않음 | 얼럿설정(9.2) 확인. 마지막 것은 묶기가 끝나면 감 |
| `queued` | 보내기 전에 controller가 멈춤 | 재시작 시각과 비교 |

- Prometheus(Alertmanager) 알림은 여기에 없습니다. Alertmanager에서 봅니다.

### 9.2 알림 줄이기 (종류별 켜기·끄기, 최소 등급, 반복 묶기)

env마다 정합니다. 웹 `관리 › 얼럿설정`이나 dbactl로 바꿉니다(그 env의 operator 이상). 정하지 않으면 모든 종류를 보내고, 같은 대상의 같은 알림은 30분에 한 번 보냅니다.

```bash
dbactl alert kinds                                                   # 종류와 키
dbactl alert rule list
dbactl alert rule set --env dev --kind '*' --min-severity warning    # dev는 warning 이상만
dbactl alert rule set --env prod --kind replica.lag --repeat 6h      # 6시간에 한 번 (0, 30m, 6h, 1d, 1w)
dbactl alert rule set --env stg --kind config.hand_edit --off
dbactl alert rule reset --env stg --kind config.hand_edit            # 기본값으로
```

- prod critical도 끌 수 있습니다. 바꾼 기록은 감사로그 `alert_rule.put`·`alert_rule.delete`에 남습니다.
- 묶인 알림 중 마지막 것은 묶기가 끝나면 건수와 함께 보냅니다. 그 전에 controller를 다시 시작하면 Slack으로 가지 않고 얼럿로그에만 남습니다.
- Alertmanager 알림은 대상이 아닙니다(silence·route로 조절).

### 9.3 Slack 메시지에서 바로 바꾸기 (Socket Mode)

알림마다 `반복 묶기` 목록(30분·6시간·1일·1주일·이 종류 끄기)을 붙입니다. controller가 Slack으로 나가는 연결만 열므로 인바운드 포트는 필요 없습니다. **채널의 누구나 바꿀 수 있으니** 알림 채널의 구성원을 확인하고 켭니다.

1. Slack 앱 설정(api.slack.com/apps)에서 **Socket Mode**와 **Interactivity & Shortcuts**를 켭니다.
2. Basic Information의 **App-Level Tokens**에서 `connections:write` scope로 토큰(`xapp-…`)을 만들어 vault에 넣습니다.

   ```bash
   read -rs T && printf %s "$T" | dbactl log secret set slack.app_token
   ```

3. `controller.yaml`의 `slack:` 아래에 `socket_mode: true`를 넣고 controller를 다시 시작합니다. bot token 방식(9.4)을 권합니다. 답이 알림의 스레드에 붙습니다. webhook 방식은 같은 앱의 webhook이어야 하고, 실제 Slack에서 확인하지 않았습니다.
4. controller 로그에 `slack socket mode connected`가 나오는지 봅니다. `not connected`면 같은 줄의 이유를 봅니다(토큰 없음, `invalid_auth`, 프록시). 컨트롤 서버에서 `slack.com`과 `wss-primary.slack.com` 등 `*.slack.com`의 443으로 나갈 수 있어야 하며, 프록시는 `HTTPS_PROXY`를 따릅니다(http 프록시만).

- 고르면 그 env의 그 종류 전체에 적용되고, 무엇을 누가 바꿨는지 스레드에 답이 붙습니다. 감사로그의 행위자는 `slack:<사용자 ID>`입니다.
- 끈 종류는 웹 얼럿설정이나 `dbactl alert rule`로 다시 켭니다.

### 9.4 얼럿 요약 켜기

1. Slack bot에 `chat:write` 권한을 주고 알림 채널에 초대합니다.
   - `chat:write`는 Bot Token Scopes에 넣고 **Reinstall to Workspace**를 눌러야 토큰에 반영됩니다. 빠지면 얼럿로그에 `failed (slack: missing_scope (needed chat:write:bot, token has …))`가 남습니다.
   - 앱 이름과 아이콘은 Slack 앱 설정에서 정합니다(controller는 보낸 사람 이름·아이콘을 지정하지 않음). 이름은 `dba-agent`(Basic Information의 App name, App Home의 Bot Name), 아이콘은 [images/slack-app-icon.png](images/slack-app-icon.png)(512×512, 배경 `#1E2B4A`)를 씁니다.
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
| 패키지 설치·업그레이드·삭제 (Job이 한 것과 수동 변경 모두. `by: manual`이면 수동) | `package.changed` |
| 얼럿설정 변경 (Slack에서 바꾼 것은 행위자가 `slack:<사용자 ID>`) | `alert_rule.put`, `alert_rule.delete` |
| 원문 조회 | `diag.view`, `log.view` |
| MySQL 수동 승격 뒤 정리 | `replica.failover_backfill` |
| SQL Server 패치·설치 | `mssql.patch`, `mssql.install` |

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

## 11.2 비밀 파일을 잃었을 때, vault도 틀렸을 때

자세한 규칙은 [credential-reset.md](credential-reset.md).

**1순위: vault 값으로 서버의 비밀 파일 복원** (재시작 없음)

```bash
dbactl secret restore db-stg-01 --engine mysql --wait
dbactl secret restore db-prod-01 --engine mongodb --confirm db-prod-01 --wait   # prod는 admin
```

- `/etc/dba-agent/secrets/*`가 지워졌거나 exporter 설정의 비밀번호가 틀렸을 때 씁니다. 계정마다 vault 최신 값으로 접속되는지 먼저 보고, 되면 파일을 다시 쓰고 확인합니다. DB는 바꾸지 않습니다.
- 결과의 `state`: `restored`(다시 씀), `same`(이미 같음), `skipped`(파일이 없는 계정, 설치 안 된 exporter), 실패.
- "escrow 값으로 접속 안 됨"이 나오면 2순위로 갑니다. MSSQL `mssql.cnf`가 통째로 없으면 `mssql_adopt`를 다시 합니다.

**2순위: 지금 비밀번호 없이 재설정** (MySQL·MongoDB는 서비스가 잠시 멈춤)

```bash
dbactl credential reset db-dev-01 --engine mysql --confirm db-dev-01 --wait   # 모든 env admin
```

- MySQL은 `--skip-grant-tables --skip-networking`, MongoDB는 standalone(127.0.0.1, 인증 없음)으로 임시로 띄워 비밀번호를 바꾸고 서버를 다시 정상으로 띄웁니다. PostgreSQL은 재시작하지 않습니다. MSSQL은 지원하지 않습니다(단일 사용자 모드 runbook).
- 새 값을 vault에 먼저 넣으므로 DB 단계에서 실패하면 vault가 DB보다 앞섭니다. 원인을 고친 뒤 다시 실행합니다. 파일 단계에서 끊겼으면 `dbactl secret restore`로 마무리합니다.
- 실습 환경 MySQL에서 멈춘 시간은 약 3분이었습니다(서버 종료·기동 시간에 따라 다름). 유지관리 시간에 합니다.

**vault 봉인 모드** (선택, 모든 env admin)

```bash
dbactl vault status
dbactl vault seal               # passphrase 두 번 입력: master.key.sealed만 남고 master.key는 지워짐
dbactl vault unseal             # controller를 재시작한 뒤 passphrase로 엶
dbactl vault seal --disable     # 원문 master.key로 돌아감(자동 unseal)
```

- 봉인된 controller는 비밀 읽기·쓰기, 웹 로그인(OTP), Slack 알림, 로그 중계를 503으로 거부합니다. agent의 DB백업은 계속됩니다. 재시작한 뒤 바로 `unseal`을 합니다.
- 봉인 모드에서는 `vault rekey`가 거부됩니다(`seal --disable` → `rekey` → `seal`). `vault export`는 열린 상태에서만 됩니다.
- unseal passphrase는 키 백업 passphrase와 따로 두 사람이 나눠 보관합니다. 잃으면 키 백업으로 복원합니다.

## 11.3 설정 값 바꾸기 (MySQL, PostgreSQL, MongoDB, MSSQL)

MySQL은 my.cnf `[mysqld]` 옵션을, PostgreSQL은 `conf.d/zz-config-apply.conf`의 설정을 바꾸고 실행 중인 서버에 반영합니다. 자세한 규칙은 [config-apply.md](config-apply.md).

```bash
dbactl conf apply db-stg-01 --preset mysql-audit --wait          # audit 켜기(접속, DDL·DCL)
dbactl conf apply db-stg-01 --engine mysql --set long_query_time=2 --wait
dbactl conf apply db-prod-01 --engine mysql --set table_open_cache_instances=8 --restart --confirm db-prod-01
```

- 동적 변수는 `SET GLOBAL`로 바로 반영합니다. 재시작이 필요한 변수는 `--restart`(와 `--confirm`)가 없으면 아무것도 바꾸지 않고 실패합니다.
- 재시작한 서버가 뜨지 않으면 원래 my.cnf로 다시 띄웁니다. 끝에 실행 중인 값이 바란 값과 같은지 확인합니다.
- `datadir`·`socket`·`port`·binlog·GTID 등 agent와 PITR이 기대는 옵션은 바꿀 수 없습니다.
- PostgreSQL: `dbactl conf apply db-dev-01 --engine postgresql --set work_mem=8MB --wait`. reload 전에 서버가 새 값을 읽어 보고, 잘못된 값이거나 `shared_buffers`·`max_connections`처럼 재시작이 필요한데 `--restart`가 없으면 아무것도 바꾸지 않습니다. ALTER SYSTEM으로 같은 설정을 정해 둔 서버는 그쪽을 먼저 `ALTER SYSTEM RESET`합니다. 경로·WAL 보관·복구·로그 형식(`log_line_prefix` 등)은 바꿀 수 없습니다.
- MongoDB: `dbactl conf apply db-dev-01 --engine mongodb --set operationProfiling.slowOpThresholdMs=250 --wait`. 키는 `mongod.conf` 점 표기입니다. `setParameter.*`·`systemLog.verbosity`·`slowOpThresholdMs`는 바로 반영되고, 나머지(`net.maxIncomingConnections` 등)는 `--restart`가 필요합니다. 경로·포트·복제·보안·로그 키는 바꿀 수 없습니다.
- MSSQL: `dbactl conf apply db-win-01 --engine mssql --set "cost threshold for parallelism=30" --wait`. `sp_configure` 옵션을 `RECONFIGURE`로 바로 반영합니다. `xp_cmdshell`처럼 외부 코드를 여는 옵션은 거부합니다.
- MSSQL 재시작(v0.5.82): 재시작이 필요한 `sp_configure` 옵션(`user connections` 등)은 `dbactl conf apply … --engine mssql --restart --confirm <서버>`로 바꿉니다. SQL Server Agent가 돌고 있으면 함께 멈췄다가 다시 시작하므로 Agent 작업이 없는 시간에 합니다([config-apply.md](config-apply.md) 9.1).
- 웹: 서버 상세의 `설정 적용`(`/config/apply`). 같은 엔진 서버를 여럿 고르면 롤아웃 확인 화면으로 갑니다(아래 명령과 같음).
- 여러 서버에 같은 값: `dbactl rollout apply --program mysql --action config --set long_query_time=2 --env dev,stg,prod --at maintenance --confirm prod`. 롤아웃 규칙(한 대씩, dev → stg → prod, 실패 시 나머지 취소)을 따릅니다.
- 파일백업 정책이 켜진 서버는 이력에 이 실행이 바꾼 것으로 남습니다. 통째로 되돌릴 때는 파일 복원(6장)을 씁니다.

## 11.4 SQL Server 패치 (CU·GDR)

Windows 서버의 SQL Server에 Microsoft 누적 업데이트(CU)나 보안 업데이트(GDR)를 올립니다. 패치 파일은 rpmbuilder 저장소 `windows/mssql2019-patch/`·`windows/mssql2022-patch/`에 있어야 합니다. 자세한 규칙은 [mssql-patch.md](mssql-patch.md).

```bash
dbactl mssql patches                                   # 서버마다 빌드·경로·추천 패치·재부팅 대기
dbactl mssql patches win-db-01                         # 그 서버에 맞는 패치 전부
dbactl mssql patch win-db-01 --kb KB5xxxxxx --plan     # 점검만
dbactl mssql patch win-db-01 --kb KB5xxxxxx --backup system --wait
dbactl mssql patch win-db-01 --kb KB5xxxxxx --backup system --at maintenance --confirm win-db-01   # prod (admin)
```

- 웹: 서버 상세의 "SQL Server 패치" 카드에서 지금 빌드, 맞는 패치, 재부팅 필요 여부를 보고, 패치·옵션을 골라 `점검` → `적용`합니다. 패키지 화면 아래 "SQL Server 패치" 표에 모든 서버가 나옵니다.
- 여러 대: `dbactl mssql patch win-db-01 win-db-02 --kb KB5xxxxxx --backup system`. 모두 점검한 뒤 한 대씩 끝까지 기다리고, 실패하면 나머지는 시작하지 않습니다. 같은 메이저(2019·2022) 서버끼리만 같은 KB를 씁니다.
- **경로**: 빌드 세 번째 자리가 4000 미만이면 GDR 경로, 이상이면 CU 경로입니다. GDR 경로 서버에 CU를 올리면 GDR로 돌아갈 수 없으므로 `--allow-branch-change`(admin)가 필요합니다. 보통은 같은 경로의 패치를 고릅니다.
- **재부팅**: Windows가 이미 재부팅을 기다리면 시작하지 않습니다. 먼저 재부팅합니다. 패치 뒤 재부팅이 필요하면 기본(`--reboot notify`)은 Job이 성공으로 끝나고 Slack에 알림이 갑니다. 다음 점검 시간에 재부팅하세요. `--reboot auto`(admin)는 agent가 60초 뒤 재부팅하고 다시 확인합니다.
- **백업**: prod는 `--backup system`(master·model·msdb) 이상을 권합니다. `all`은 모든 DB를 COPY_ONLY로 받습니다. 로그 백업 체인은 끊기지 않습니다.
- 설치 프로그램이 SQL Server를 멈췄다 다시 띄웁니다(보통 몇 분, 큰 CU는 더). 그동안 접속이 끊깁니다.

되돌리기(자동으로 하지 않습니다):

1. Job 결과의 종료 코드와 `Summary.txt` 요약을 봅니다. 서버의 `C:\Program Files\Microsoft SQL Server\<160 또는 150>\Setup Bootstrap\Log\` 아래 최신 폴더에 자세한 로그가 있습니다.
2. 실패했지만 SQL Server가 이전 빌드로 떠 있으면(설치 프로그램이 거부한 경우) 그대로 둡니다. 원인을 고치고 다시 적용합니다.
3. 적용된 패치를 빼야 하면 서버에서 제어판 > 프로그램 > **설치된 업데이트**의 "SQL Server 20xx의 업데이트(KB…)"를 제거하고, SQL Server를 다시 시작합니다. `dbactl mssql patches <host>`로 빌드가 돌아왔는지 봅니다(인벤토리는 5분마다).
4. 제거해도 DB 내부 업그레이드는 남습니다. SQL Server가 뜨지 않거나 DB가 이상하면 적용 전 DB백업에서 복구합니다(5장, `--backup system`이면 master·msdb부터).
5. 패치 중 서버가 30분 넘게 연락이 없으면 Job은 실패로 바뀌고 Critical 알림이 갑니다. 서버에 접속해 서비스 `dba-agent`와 SQL Server 서비스를 확인합니다.

## 11.5 SQL Server 설치

SQL Server가 없는 Windows 서버에 SQL Server 2019·2022를 설치합니다. 설치 미디어는 rpmbuilder 저장소 `windows/mssql2019/`·`windows/mssql2022/`의 ISO입니다. 자세한 규칙은 [mssql-install.md](mssql-install.md).

```bash
dbactl mssql install win-db-01 --edition standard --plan               # 점검만
dbactl mssql install win-db-01 --edition standard --wait               # 2022, CU 경로 최신 패치 함께, D:\MSSQL, TCP 1433
dbactl mssql install win-db-01 --edition developer --major 2019 --instance DEV01 --port 14330 --patch gdr --firewall --wait
dbactl mssql install win-db-01 --edition standard --confirm win-db-01 --wait                         # prod (admin)
```

- 웹: 서버 상세의 "SQL Server 설치" 카드(Windows 서버이고 SQL Server가 없을 때 operator 이상에게 보임)에서 `점검` → `설치`.
- 사내 표준으로 설치합니다: 데이터 `<root>\Data`·로그 `<root>\Log`·tempdb `<root>\TempDB`·백업 `<root>\Backup`, 혼합 인증, 고정 TCP 포트, SQL Browser·명명된 파이프 끔, 정렬 `Korean_Wansung_CI_AS`, 최대 메모리 = 전체 − max(4GB, 10%).
- 설치가 끝나면 agent가 `dba_agent`를 만들어 vault에 맡기고 **sa를 끕니다**. sa 비밀번호는 어디에도 남지 않습니다. 서버에서 직접 관리할 때는 Windows 관리자 계정으로 접속합니다(`BUILTIN\Administrators`가 sysadmin).
- Developer 에디션은 개발·시험 전용 라이선스입니다. 운영에는 Standard를 씁니다.
- Windows가 재부팅을 기다리면 시작하지 않습니다. 설치 뒤 재부팅이 필요하면 Job은 성공으로 끝나고 알림이 갑니다.

실패했을 때(자동으로 되돌리지 않습니다):

1. Job 결과의 종료 코드와 `Summary.txt` 요약을 봅니다. 자세한 로그는 서버의 `C:\Program Files\Microsoft SQL Server\<160 또는 150>\Setup Bootstrap\Log\` 아래 최신 폴더에 있습니다.
2. setup이 실패했으면 반쯤 설치된 인스턴스를 서버에서 지웁니다: 제어판 > 프로그램 > "Microsoft SQL Server 20xx" 제거, 또는 미디어의 `setup.exe /Action=Uninstall /FEATURES=SQLENGINE /INSTANCENAME=<이름> /QUIET`. 그다음 다시 설치합니다.
3. setup은 성공했는데 설정 단계(포트·`dba_agent`·sa 끄기)에서 실패했으면 인스턴스는 그대로 씁니다. Windows 관리자로 접속해 원인을 고친 뒤 `dbactl mssql adopt`로 agent 계정을 만들고, sa가 켜져 있으면 끕니다(`ALTER LOGIN sa DISABLE`).

## 12. 장애 시 동작

| 상황 | 동작 | 확인 |
| --- | --- | --- |
| controller 중단 | agent는 마지막 정책으로 **DB백업과 binlog·oplog 업로드를 계속**합니다. 기록은 돌아오면 1분 안에 전달됩니다. 1회성 실행·예약·보존 삭제는 미뤄집니다 | `DBAAgentControllerDisconnected` |
| 실행 중 agent 재시작 | 그 실행은 `FAILED: agent restarted …`로 보고됩니다. 끊긴 in-place DB복구의 기존 데이터는 `*.before-restore-<시각>`에 있습니다 | `dbactl job get <id>` |
| S3 장애 | DB백업은 실패로 기록되고 Slack 경고. binlog·oplog는 재시도하고 15분 넘게 밀리면 `DBAPITRLagHigh` | `dbactl backup list --status failed` |
| Slack 장애 | 3회 재시도 후 버림. controller 동작에는 영향 없음 | 얼럿로그 `failed` |
| master key·CA 분실 | controller가 기동을 거부합니다. 키 백업에서 복원합니다(13장) | `journalctl -u dba-controller` |
| controller가 봉인 상태로 뜸 | 비밀·웹 로그인·Slack이 503. `dbactl vault unseal`(11.2) | `dbactl vault status` |
| 서버의 비밀 파일 분실 | agent가 그 엔진을 "관리 안 함"으로 봅니다. `dbactl secret restore`(11.2) | `dbactl job list --host <host>` |

dba-agent 메이저 교체 뒤 새 agent가 뜨지 않으면(서버가 `offline`) 자동으로 되돌리지 못합니다. 서버에서 `journalctl -u dba-agent`로 원인을 보고, 되돌리려면 `/etc/yum.repos.d/dba-agent2.repo`를 지우고 `dba-agent1.repo.major`를 `dba-agent1.repo`로 바꾼 뒤 `dnf downgrade dba-agent`(또는 이전 rpm 설치)를 합니다.

메이저 업그레이드 도중 agent가 재시작되어 실패했다면 자동으로 이어 가지 않습니다. `rpm -q mysql`과 `/etc/yum.repos.d/`의 `.repo.major` 파일로 상태를 보고 수동으로 정리한 뒤 `dbactl upgrade check`로 다시 점검합니다.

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

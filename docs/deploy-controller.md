# dba-controller 배포 (controller EC2)

controller EC2를 처음 구축하거나 다시 만들 때 쓰는 절차다. 설계 배경은 DESIGN.md 2.1, 3.3, 3.5.5, 9.6에 있다.

이 서버에 올라가는 것:

| 구성 | 패키지 | 비고 |
|---|---|---|
| dba-controller (agent API, scheduler, CA, vault, Slack 알림) | `dba-controller` (저장소 `dba-controller1`) | systemd `dba-controller.service` |
| dbactl (운영자 CLI) | 같은 rpm | 이 서버에서만 쓴다. 로컬 unix socket으로만 controller에 붙는다 |
| 메타DB MySQL 9.7 | `mysql` (저장소 `mysql97`) | 같은 EC2. systemd `mysqld.service` |
| dba-agent | `dba-agent` (저장소 `dba-agent1`) | 메타DB의 install·update·DB백업도 다른 서버와 똑같이 관리한다 |

## 1. EC2와 네트워크

- AL2023 x86_64. 1차 권장 사양은 m7i.large, 루트 30GiB, 메타DB용 EBS gp3 100GiB(`/data`).
- IMDSv2만 허용(`HttpTokens=required`).
- Instance Role은 dba-agent와 같은 정책을 쓴다(DESIGN 3.4). controller는 DB백업 버킷(`backup.bucket`, 5장)을 쓸 때만 그 버킷의 `s3:ListBucket`, `s3:GetObject`, `s3:DeleteObject`가 필요하다.
- 보안 그룹 인바운드:

| 포트 | 출발지 | 용도 |
|---|---|---|
| 8443/tcp | agent가 있는 서브넷 대역 | agent → controller (mTLS) |
| 22/tcp | 운영자 대역 | SSH. dbactl은 SSH로 접속해서 쓴다 |
| 9443/tcp | 모니터링 EC2 | Prometheus 리스너(http_sd, controller `/metrics`). `docs/deploy-monitoring.md` 2장 |
| 8444/tcp | 사무실·VPN 대역 | 웹 UI(켤 때만, 5장). `docs/webui.md` 3.1 |

  운영자 API(dbactl) 포트는 **없다**. dbactl은 로컬 unix socket으로만 붙는다(DESIGN 3.3). 웹 UI는 같은 API의 일부(allowlist)를 세션 인증으로 연다.
- Route 53 private zone에 레코드를 만든다. 예: `dba-controller.<내부도메인>` → EC2 private IP. 이 이름이 서버 인증서에 들어가므로, **나중에 바꾸면 모든 agent의 `controller_url`을 바꿔야 한다**. EC2를 다시 만들 때는 IP가 아니라 레코드를 새 IP로 돌린다.

## 2. 패키지 설치

사내 S3 yum 저장소(rpmbuilder)의 저장소 파일을 받은 뒤 설치한다(서명 검증 `gpgcheck=1`). `BASE`는 사내 저장소 주소다.

```bash
BASE=https://dba-repo.s3.ap-northeast-2.amazonaws.com
for r in mysql97 dba-controller1 dba-agent1; do
  curl -sfo /etc/yum.repos.d/$r.repo $BASE/repos/$r.repo
done
dnf install -y mysql dba-controller dba-agent
```

`dba-controller` rpm이 하는 일:

- 그룹 `dba-operators`, `dba-controller`와 서비스 계정 `dba-controller`를 만든다.
- 바이너리 `/opt/dba-controller/{dba-controller,dbactl}`, 명령 `/usr/local/bin/dba-controller`·`/usr/local/bin/dbactl`, systemd `dba-controller.service`를 둔다.
- `/etc/dba-controller/controller.yaml`(root:dba-controller 0640, 업데이트해도 보존), `secrets/`·`keys/`(dba-controller 0700)를 만든다.
- 서비스는 **켜지 않는다**. 아래 설정을 마친 뒤 직접 켠다.

## 3. 메타DB (MySQL 9.7)

`mysql` 패키지 기본 설정으로 `mysqld`를 띄운 뒤 root로 접속해서:

```sql
CREATE DATABASE dba_controller CHARACTER SET utf8mb4 COLLATE utf8mb4_0900_ai_ci;
CREATE USER 'dba_controller'@'localhost' IDENTIFIED BY '<32자 이상 랜덤>';
GRANT ALL ON dba_controller.* TO 'dba_controller'@'localhost';
```

- 스키마는 controller가 기동할 때 직접 마이그레이션한다(테이블을 미리 만들 필요 없다).
- 8.4로 만든 메타DB는 그대로 동작한다. 9.7로 올리려면 DB백업을 받고 `systemctl stop dba-controller` 뒤 서버에서 직접 메이저 업그레이드하고 controller를 다시 켠다.
- 접속 파일 `/etc/dba-controller/secrets/mysql.cnf`:

```ini
[client]
user=dba_controller
password=<위 비밀번호>
socket=/data/mysql/tmp/mysql.sock
```

```bash
install -o dba-controller -g dba-controller -m 0600 /dev/null /etc/dba-controller/secrets/mysql.cnf
vi /etc/dba-controller/secrets/mysql.cnf
```

  socket 경로는 `mysql` 패키지 설정(`/etc/mysql/my.cnf`)의 `socket` 값을 따른다. TCP를 쓰려면 `socket` 대신 `host=127.0.0.1`, `port=3306`을 쓴다.

## 4. Slack (선택)

`/etc/dba-controller/secrets/slack-webhooks.yaml` (dba-controller 0600):

```yaml
default: https://hooks.slack.com/services/...   # 환경별 URL이 없을 때
prod:    https://hooks.slack.com/services/...
```

그 다음 `controller.yaml`에서 `slack:` 두 줄의 주석을 푼다. **파일 없이 설정만 켜면 controller가 기동하지 않는다.** 설정하지 않으면 알림 없이 동작하고, 기동 로그에 그렇게 남는다.

## 5. controller.yaml

바꿀 곳만 적는다. 나머지는 예시 값을 그대로 둔다.

| 키 | 값 |
|---|---|
| `server_names` | Route 53 레코드 이름. 여러 개 가능 |
| `controller_url` | `https://<레코드>:8443`. 발급하는 토큰 안내문에 그대로 들어간다 |
| `admins` | prod·stg·dev 모두에서 admin이 될 이 서버의 OS 계정. 기동할 때마다 다시 부여한다 |
| `offline_after` | heartbeat가 이 시간 동안 없으면 offline 알림 (기본 5m) |
| `backup.bucket`, `backup.region` | agent와 같은 DB백업 S3 버킷. controller는 이 버킷으로 보존 정리(`retention_interval`, 기본 24h), PITR 범위, 파일백업 내용 보기, DB복구 사전 확인을 한다. 비우면 보존 정리를 하지 않고 이 기능들이 비거나 실패한다. controller Role에 `s3:ListBucket`, `s3:GetObject`, `s3:DeleteObject`가 필요하다 |
| `web:` | 웹 UI. 기본 꺼짐. 켤 때는 `docs/webui.md` 3.4, 계정은 `dbactl web user add` |
| `maintenance.default` | 서버 유지관리 시간 기본값 (기본 `03:00-06:00`, `docs/server-edit.md` 4.2) |
| `datadog.site` | datadog-agent가 보낼 Datadog site (기본 `datadoghq.com`, `docs/package-view.md` 2.2) |

`prometheus:`는 모니터링 EC2를 만들 때 켠다(`docs/deploy-monitoring.md` 3장).

## 6. 운영자 OS 계정

dbactl은 socket에 붙은 프로세스의 **OS 사용자**로 권한을 판단한다. 사람마다 계정을 따로 만든다. 공용 계정과 root는 쓰지 않는다. root에도 역할이 없으므로 대부분의 명령이 403이 된다.

```bash
useradd -m -G dba-operators alice          # admins에 넣을 사람
useradd -m -G dba-operators bob
```

- `dba-operators` 그룹이 아닌 계정은 socket에 접근할 수 없다.
- 그룹에 있어도 역할이 없으면 403이다. admin이 역할을 준다:

```bash
dbactl role set bob dev operator     # viewer | operator | admin, env마다 따로
dbactl whoami                        # 본인 역할 확인
```

## 7. 첫 기동

```bash
systemctl enable --now dba-controller
journalctl -u dba-controller -n 50
```

첫 기동에서 controller가 만드는 것:

| 파일 | 권한 | 내용 |
|---|---|---|
| `/var/lib/dba-controller/ca.crt`, `ca.key` | ca.key 0400 | 내부 CA |
| `/etc/dba-controller/keys/master.key` | 0400 | vault master key |
| `/run/dba-controller/api.sock` | dba-controller:dba-operators 0660 | 운영자 socket |

확인:

```bash
sudo -iu alice dbactl whoami          # prod/stg/dev admin
sudo -iu alice dbactl agent list      # 아직 비어 있다
```

## 8. 키 DB백업 (첫 기동 직후 필수)

**CA 개인키, master key, mysql.cnf는 메타DB백업에 들어 있지 않다.** 이것을 잃으면 메타DB백업이 있어도 보관된 DB 비밀번호를 풀 수 없고, 모든 agent를 다시 등록해야 한다.

```bash
sudo -iu alice dbactl vault export --out /tmp/dba-controller-keys-$(date +%Y%m%d).age
```

- passphrase는 16자 이상이며 두 번 입력한다. **두 사람이 나눠서 보관한다.**
- 결과 파일을 Object Lock이 걸린 제한 S3 prefix에 올리고, 로컬 파일은 지운다.
- `dbactl vault rekey`로 master key를 바꾼 뒤에는 **다시 export한다.** 이전 DB백업으로는 새 비밀을 풀 수 없다.
- 실행하려면 prod·stg·dev 모두에서 admin이어야 한다. 실행하면 Slack에 기록된다.

## 9. 이 서버에 dba-agent 설치

메타DB도 다른 DB 서버와 똑같이 관리한다. 운영 메타DB이므로 env는 `prod`로 둔다.

```bash
sudo -iu alice dbactl agent token --host $(hostname) --env prod
```

출력된 다섯 줄을 `/etc/dba-agent/agent.yaml` 위쪽의 같은 키와 바꾼 뒤:

```bash
systemctl enable --now dba-agent
journalctl -u dba-agent -n 20        # "enrolled" 확인
sudo -iu alice dbactl agent list     # STATUS online
```

등록이 끝나면 `agent.yaml`에서 `bootstrap_token` 줄을 지운다(한 번 쓰면 다시 쓸 수 없다).
다른 DB 서버도 같은 순서다. 토큰은 controller에서 발급하고, agent 서버에서 설정한다.

동작 확인:

```bash
sudo -iu alice dbactl job create --host $(hostname) --type noop --wait   # SUCCEEDED
```

## 10. controller를 다시 만들 때 (DB복구)

1. 새 EC2에 1~3을 진행한다. 메타DB는 최신 mysqlsh DB백업에서 복원한다.
2. 키 DB백업을 내려받아 복원한다. passphrase를 입력한다.

   ```bash
   dba-controller -restore-keys dba-controller-keys-YYYYMMDD.age
   ```

   `master.key`, `ca.crt`/`ca.key`, `mysql.cnf`를 원래 경로에 쓴다. 파일이 이미 있으면 멈춘다. 덮어쓰려면 `-force`를 준다. 다른 디렉터리에 풀어서 확인만 하려면 `-restore-root <dir>`를 준다.
3. 파일 소유자를 확인한다. 복원한 파일은 들어간 디렉터리의 소유자를 따른다. rpm이 만든 디렉터리라면 dba-controller다.

   ```bash
   stat -c '%a %U %n' /etc/dba-controller/keys/master.key /etc/dba-controller/secrets/mysql.cnf /var/lib/dba-controller/ca.*
   ```

   키 DB백업을 복원하기 전에 controller를 기동해도 아무것도 만들지 않고 멈춘다. mysql.cnf나 master key가 없으면 기동을 거부하고, 등록된 agent가 있는데 CA가 없으면 새 CA를 만들지 않는다(새 CA를 만들면 모든 agent가 끊긴다).
4. 4~7을 진행한다. 같은 CA이므로 **agent는 다시 등록할 필요가 없다.** Route 53 레코드를 새 IP로 돌리면 agent가 재시도 끝에 스스로 다시 붙는다.

## 11. 업데이트

```bash
dnf update dba-controller
```

controller가 돌고 있으면 rpm이 재시작한다. 메타DB 마이그레이션은 기동 시 자동으로 적용된다. 재시작하는 동안 agent는 재시도하고, agent의 반복 DB백업은 계속 돈다. `controller.yaml`은 업데이트해도 보존된다(`%config(noreplace)`).

dba-agent는 서버에 접속하지 않고 controller에서 올린다(DESIGN 6.6). 웹에서는 패키지 화면의 롤아웃이나 서버 수정으로 한다. agent_update 기능이 없는 이전 빌드는 처음 한 번만 그 서버에서 `dnf install dba-agent-<버전>`으로 올린다.

```bash
dbactl pkg versions --host db-dev-01 --repo dba-agent1                  # 올릴 수 있는 빌드
dbactl change apply --host db-dev-01 --at now --item dba-agent:update   # 한 대, 최신으로
dbactl rollout apply --program dba-agent --action update --env dev,stg,prod --at maintenance --confirm prod   # 여러 대, dev → stg → prod
dbactl schedule create agent-update-dev --cron '0 4 * * 6' --type agent_update --env dev   # 반복
```

## 12. 문제 해결

| 증상 | 확인 |
|---|---|
| dbactl: `permission denied` (socket) | 계정이 `dba-operators`에 있는지. 그룹을 추가한 뒤에는 다시 로그인해야 한다 |
| dbactl: 403 | `dbactl whoami`로 역할 확인. admin이 `dbactl role set`으로 준다 |
| controller가 기동 직후 종료 | `journalctl -u dba-controller`. 흔한 원인: mysql.cnf 권한(0600, dba-controller 소유), Slack 파일 없음, 메타DB 미기동 |
| agent가 exit 78로 멈춤, 재시작 안 함 | 설정 오류여서 재시도해도 소용없는 경우다(토큰 만료·재사용, CA 지문 불일치, 설정 누락). 로그를 보고 `agent.yaml`을 고친 뒤 `systemctl restart dba-agent` |
| agent가 offline 알림 | agent 서버에서 `systemctl status dba-agent`, 8443 보안 그룹, Route 53 레코드 |

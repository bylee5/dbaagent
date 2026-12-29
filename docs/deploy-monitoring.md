# 모니터링 EC2 배포 (Prometheus, Alertmanager, Grafana)

모니터링 EC2를 처음 구축하거나 다시 만들 때 쓰는 절차다. 설계 배경은 DESIGN.md 9장에 있다.
controller는 이미 `docs/deploy-controller.md` 순서로 떠 있어야 한다.

이 서버에 올라가는 것:

| 구성 | 패키지 (rpmbuilder 저장소) | 서비스, 포트 | 설정 |
|---|---|---|---|
| Prometheus | `prometheus` (`prometheus313`) | `prometheus`, 9090 | `/etc/prometheus/`, 데이터 `/data/prometheus` |
| Alertmanager | `alertmanager` (`alertmanager0`) | `alertmanager`, 9093 | `/etc/alertmanager/`, 데이터 `/data/alertmanager` |
| Grafana | `grafana` (`grafana13`) | `grafana-server`, 3000 | `/etc/grafana/`, 데이터 `/data/grafana` |
| dba-agent | `dba-agent` (`dba-agent1`) | `dba-agent`, 9900 | 다른 서버와 똑같이 등록한다 |
| node_exporter | `node-exporter` (`node-exporter1`) | `node_exporter`, 9100 | `exporter_install` Job으로 설치 |

설정 파일 원본은 이 저장소의 `deploy/monitoring/`에 있다. 서버에 복사한 뒤 controller 주소만 바꿔서 쓴다.

```
deploy/monitoring/
├── prometheus.yml                    → /etc/prometheus/prometheus.yml
├── rules/dba.yml                     → /etc/prometheus/rules/dba.yml
├── tests/dba_test.yml                (규칙 단위 테스트, 서버에는 복사하지 않음)
├── alertmanager.yml                  → /etc/alertmanager/alertmanager.yml
└── grafana/
    ├── provisioning/datasources/dba.yml  → /etc/grafana/provisioning/datasources/dba.yml
    ├── provisioning/dashboards/dba.yml   → /etc/grafana/provisioning/dashboards/dba.yml
    └── dashboards/dba-fleet.json          → /etc/grafana/dashboards/dba/dba-fleet.json
```

지표 장기 보관(Thanos, 선택)은 `deploy/monitoring/thanos/`와 12장, 설계는 [metrics-longterm.md](metrics-longterm.md).

## 1. EC2

- AL2023 x86_64. 100대 기준 권장 사양은 m7i.large(메모리 8GiB), 루트 30GiB, 데이터용 EBS gp3 100GiB(`/data`).
  지표 보존 기간이 30일일 때 기준이다(DESIGN 9.1).
- IMDSv2만 허용(`HttpTokens=required`). Instance Role은 dba-agent와 같은 정책을 쓴다.
- `/data`를 먼저 마운트한다. 패키지가 처음 설치될 때 `/data/prometheus` 등을 만든다.

## 2. 네트워크 (보안 그룹)

모니터링 EC2가 끌어오는(pull) 방식이다. 들어오는 쪽에서 모니터링 EC2만 허용한다.

| 대상 | 포트 | 출발지 | 용도 |
|---|---|---|---|
| controller | 9443/tcp | 모니터링 EC2 | 대상 목록(http_sd), controller `/metrics` |
| controller | 8443/tcp | 모니터링 EC2 | 이 서버의 dba-agent → controller |
| 모든 DB 서버, controller, 모니터링 EC2 | 9900/tcp | 모니터링 EC2 | dba-agent `/metrics` |
| 모든 DB 서버, controller, 모니터링 EC2 | 9100/tcp | 모니터링 EC2 | node_exporter |
| MySQL 서버 | 9104/tcp | 모니터링 EC2 | mysqld_exporter |
| MongoDB 서버 | 9216/tcp | 모니터링 EC2 | mongodb_exporter |
| 모니터링 EC2 | 3000/tcp | DBA 접속 대역 | Grafana |
| 모니터링 EC2 | 22/tcp | 운영자 대역 | SSH. Prometheus(9090)·Alertmanager(9093) 화면은 SSH 터널로 본다 |

- 대상 주소는 **controller가 본 heartbeat의 출발지 IP**다(`dbactl agent get <host>`의 `address`). agent와 controller 사이에 NAT나 프록시가 있으면 이 주소가 틀리므로, 같은 VPC 안에서 직접 연결되어야 한다.
- 슬랙 알림을 보내려면 모니터링 EC2에서 `hooks.slack.com:443`으로 나가는 연결이 필요하다(NAT 게이트웨이 등).

## 3. controller 쪽: Prometheus 리스너 켜기

controller EC2에서 한다.

```bash
# 토큰 (32자 이상). 이 값은 모니터링 EC2에도 그대로 복사한다
install -o dba-controller -g dba-controller -m 0600 /dev/null /etc/dba-controller/secrets/prometheus.token
openssl rand -hex 32 > /etc/dba-controller/secrets/prometheus.token
```

`/etc/dba-controller/controller.yaml` 끝의 주석을 풀고:

```yaml
prometheus:
  listen: ":9443"
  token_file: /etc/dba-controller/secrets/prometheus.token
```

```bash
systemctl restart dba-controller
journalctl -u dba-controller -n 20 | grep "prometheus listener"     # addr=[::]:9443

# 확인: 토큰 없이는 401, 토큰이 있으면 대상 목록
CA=/var/lib/dba-controller/ca.crt
curl -s -o /dev/null -w '%{http_code}\n' --cacert $CA https://dba-controller.internal.example:9443/metrics   # 401
curl -s --cacert $CA -H "Authorization: Bearer $(cat /etc/dba-controller/secrets/prometheus.token)" \
  'https://dba-controller.internal.example:9443/sd/v1/targets?type=agent'
```

- 주소의 이름은 `server_names`에 있어야 한다(controller 인증서에 들어가는 이름). 9443도 8443과 같은 인증서를 쓴다.
- 토큰이 없거나, 권한이 0600이 아니거나, 32자보다 짧으면 controller가 시작하지 않는다.
- 토큰을 바꿀 때: controller의 파일을 바꾸고 `systemctl restart dba-controller`, 이어서 모니터링 EC2의 `/etc/prometheus/dba-sd.token`을 바꾸고 `systemctl reload prometheus`. 그 사이 몇 분 동안 http_sd가 실패한다(대상 목록은 마지막 것을 유지한다).

## 4. 패키지 설치

모니터링 EC2에서 한다. 저장소 파일은 rpmbuilder 저장소에서 받는다(서명 검증 `gpgcheck=1`).

```bash
BASE=https://dba-repo.s3.ap-northeast-2.amazonaws.com
for r in prometheus313 alertmanager0 grafana13 dba-agent1; do
  curl -sfo /etc/yum.repos.d/$r.repo $BASE/repos/$r.repo
done
dnf -y install prometheus alertmanager grafana dba-agent
```

node-exporter는 여기서 설치하지 않는다. 6장에서 dba-agent의 `exporter_install` Job으로 설치한다(다른 서버와 같은 방식).

## 5. 설정

### 5.1 Prometheus

```bash
# controller CA와 토큰 (controller EC2의 /var/lib/dba-controller/ca.crt, 3장의 토큰)
install -m 0644 ca.crt /etc/prometheus/dba-ca.crt
install -o root -g prometheus -m 0640 /dev/null /etc/prometheus/dba-sd.token
vi /etc/prometheus/dba-sd.token                  # 3장의 토큰 한 줄

# 설정과 규칙. controller 주소를 실제 이름으로 바꾼다
install -m 0644 deploy/monitoring/prometheus.yml /etc/prometheus/prometheus.yml
sed -i 's/dba-controller.internal.example/<controller 이름>/g' /etc/prometheus/prometheus.yml
install -d -m 0755 /etc/prometheus/rules
install -m 0644 deploy/monitoring/rules/dba.yml /etc/prometheus/rules/dba.yml

# 보존 기간 30일 (기본 15d)
sed -i 's/--storage.tsdb.retention.time=15d/--storage.tsdb.retention.time=30d/' /etc/prometheus/prometheus.env

promtool check config /etc/prometheus/prometheus.yml
systemctl enable --now prometheus
```

### 5.2 Alertmanager

Slack webhook URL은 설정 파일에 넣지 않고 채널별 파일로 둔다.

| 파일 | 채널 | 받는 알림 |
|---|---|---|
| `/etc/alertmanager/slack-prod.url` | 예: `#dba-alert-prod` | prod의 critical, controller 알림 |
| `/etc/alertmanager/slack-default.url` | 예: `#dba-alert` | 나머지 (stg·dev, warning) |

```bash
for f in slack-prod slack-default; do
  install -o root -g alertmanager -m 0640 /dev/null /etc/alertmanager/$f.url
done
vi /etc/alertmanager/slack-prod.url          # https://hooks.slack.com/services/... 한 줄
vi /etc/alertmanager/slack-default.url

install -o root -g alertmanager -m 0640 deploy/monitoring/alertmanager.yml /etc/alertmanager/alertmanager.yml
amtool check-config /etc/alertmanager/alertmanager.yml
systemctl enable --now alertmanager
```

- controller가 직접 보내는 Slack 알림(DESIGN 9.6: Job 실패, agent 오프라인 등)과 채널을 같이 써도 되고 나눠도 된다. 이 파일들은 controller의 `slack-webhooks.yaml`과 별개다.
- 라우팅 확인: `amtool config routes test --config.file=/etc/alertmanager/alertmanager.yml env=prod severity=critical alertname=DBAAgentDown` → `slack-prod`.

### 5.3 Grafana

```bash
install -o root -g grafana -m 0640 deploy/monitoring/grafana/provisioning/datasources/dba.yml /etc/grafana/provisioning/datasources/dba.yml
install -o root -g grafana -m 0640 deploy/monitoring/grafana/provisioning/dashboards/dba.yml  /etc/grafana/provisioning/dashboards/dba.yml
install -d -o root -g grafana -m 0750 /etc/grafana/dashboards/dba
install -o root -g grafana -m 0640 deploy/monitoring/grafana/dashboards/dba-fleet.json /etc/grafana/dashboards/dba/
systemctl enable --now grafana-server
```

- `http://<모니터링 EC2>:3000`에 `admin`/`admin`으로 들어가서 비밀번호를 바로 바꾼다.
- 대시보드는 `DBA` 폴더의 `DBA fleet`이다. 화면에서 고친 내용은 저장되지 않는다(`allowUiUpdates: false`). 바꿀 때는 JSON을 이 저장소에서 고치고 다시 복사한다. Grafana가 파일을 주기적으로(기본 10초) 다시 읽는다.

## 6. 이 서버에 dba-agent와 node_exporter

controller EC2에서 토큰을 발급한다. 모니터링 EC2는 운영 시설이므로 env는 `prod`로 둔다.

```bash
sudo -iu alice dbactl agent token --host <모니터링 EC2 hostname> --env prod
```

출력된 다섯 줄을 모니터링 EC2의 `/etc/dba-agent/agent.yaml` 위쪽에 넣고 `systemctl enable --now dba-agent`. 등록이 끝나면 `bootstrap_token` 줄을 지운다.
자세한 내용은 `docs/deploy-controller.md` 9장과 같다.

node_exporter는 controller에서 Job으로 설치한다(prod이므로 `--confirm <host>`가 필요하다).

```bash
sudo -iu alice dbactl job create --host <모니터링 EC2> --type exporter_install \
  --params '{"exporter":"node_exporter"}' --confirm <모니터링 EC2> --wait
sudo -iu alice dbactl agent get <모니터링 EC2>     # address, node_exporter ... active
```

다른 DB 서버와 controller EC2도 같은 방법으로 node_exporter를 설치한다. 설치하면 1분 안에 Prometheus 대상에 나타난다(http_sd `refresh_interval: 60s`).

## 7. 확인

```bash
# Prometheus 대상: dba-controller, dba-agent, node 가 up
ssh -L 9090:127.0.0.1:9090 -L 9093:127.0.0.1:9093 <모니터링 EC2>
# 브라우저 http://localhost:9090/targets, http://localhost:9090/alerts

curl -s 'http://127.0.0.1:9090/api/v1/query?query=up' | python3 -m json.tool | grep -E '"(job|instance)"|"1"|"0"'
curl -s 'http://127.0.0.1:9090/api/v1/alertmanagers'          # activeAlertmanagers 에 127.0.0.1:9093

# Slack 전송 시험 (5분 뒤 자동으로 풀림)
amtool alert add DBATestAlert env=dev severity=warning --annotation=summary="모니터링 EC2 알림 시험" \
  --alertmanager.url=http://127.0.0.1:9093
```

## 8. 알림 규칙

`/etc/prometheus/rules/dba.yml` (DESIGN 9.3). 등급은 `env="prod"`이면 critical, 그 외 warning이다(표에 warning이라고 적은 것은 env와 관계없이 warning).

| 알림 | 조건 | 지속 |
|---|---|---|
| DBAControllerDown | controller `/metrics` 수집 실패 | 3분 |
| DBAControllerStoreDown | controller가 메타DB를 읽지 못함 | 3분 |
| DBAServiceDiscoveryFailing | http_sd 요청 실패 (토큰, CA, 9443) | 10분 |
| DBAAgentDown | agent `/metrics`(9900) 수집 실패 | 5분 |
| DBAAgentControllerDisconnected | agent는 살아 있지만 controller와 통신 실패 | 10분 |
| DBAAgentCertExpiring | agent 인증서가 14일 안에 만료 (자동 갱신 실패) | 1시간 |
| DBAExporterDown | 설치된 exporter 수집 실패 | 5분 |
| DBADiskUsageHigh | 파일시스템 사용률 85% 초과 | 10분 |
| DBABackupMissing | 마지막 성공 DB백업이 26시간보다 오래됨 | 즉시 |
| DBABackupNever | binlog·oplog는 수집되는데 성공한 DB백업 기록이 없음 | 26시간 |
| DBAPITRLagHigh | binlog·oplog 업로드가 15분 넘게 밀림 | 5분 |
| DBARestoreRTOExceeded | DB복구 시험이 RTO 목표보다 오래 걸림 (warning) | 즉시 |
| DBARestoreTestStale | DB복구 시험이 8일 넘게 성공하지 않음 (warning) | 즉시 |
| DBAConfigCheckStale | 설정 파일 확인이 30분 넘게 멈춤 (warning) | 즉시 |

- agent가 down이면 같은 호스트의 exporter down 알림을, controller가 down이면 http_sd 실패 알림을 억제한다(alertmanager.yml `inhibit_rules`).
- controller 알림(`DBAController*`)은 env 라벨이 없어 `slack-prod`로 간다.
- agent 오프라인(heartbeat 없음)은 controller도 Slack으로 바로 알린다(DESIGN 9.6). 두 경로가 겹치는 것은 의도한 것이다. controller가 죽으면 controller 알림이 끊기기 때문이다.
- 규칙을 고치면 단위 테스트를 같이 고친다: `cd deploy/monitoring/tests && promtool test rules dba_test.yml`.
- 서버에 반영: 파일을 복사하고 `promtool check rules /etc/prometheus/rules/dba.yml && systemctl reload prometheus`.

## 9. 업데이트

| 대상 | 방법 |
|---|---|
| dba-agent, node_exporter | controller에서 서버 수정·롤아웃(`dbactl change`, `dbactl rollout`, 웹 패키지 화면). `docs/deploy-controller.md` 11장 |
| prometheus, alertmanager, grafana | 이 서버에서 `dnf update <패키지>` 후 `systemctl restart <서비스>` (패키지는 실행 중인 서비스를 재시작하지 않는다) |
| 설정 (`deploy/monitoring/`) | 파일 복사 후 `systemctl reload prometheus` / `systemctl reload alertmanager`. Grafana 대시보드는 자동으로 다시 읽음 |

메이저 버전이 바뀌는 업데이트(예: `prometheus313` → 다음 저장소)는 저장소 파일을 바꾸는 작업이므로 릴리스 노트를 먼저 확인한다.

## 10. 다시 만들 때

- 지표는 30일 보존용이고 DB백업하지 않는다. 새 서버는 빈 상태에서 다시 수집한다. Thanos를 쓰면 그 앞의 지표는 버킷에 남아 있다. 과거 서버의 `thanos@compact`를 먼저 멈춘 뒤 새 서버에서 12장을 다시 한다(compactor는 버킷에 하나만).
- 보존할 것은 설정뿐이고 모두 이 저장소와 controller에 있다: `deploy/monitoring/`, controller의 `ca.crt`와 `prometheus.token`, Slack webhook URL.
- Alertmanager의 silence 기록(`/data/alertmanager`)은 사라진다. 진행 중인 silence가 있으면 다시 만든다.
- 이 서버의 dba-agent는 새로 등록한다. 과거 agent는 `dbactl agent list`에서 OFFLINE으로 남는다.

## 11. 문제 해결

| 증상 | 확인 |
|---|---|
| Prometheus 대상 목록이 비어 있음, `DBAServiceDiscoveryFailing` | `journalctl -u prometheus | grep http_sd`. 401이면 토큰 불일치, `x509`면 `dba-ca.crt`나 주소 이름(`server_names`), timeout이면 보안 그룹 9443 |
| 대상은 있는데 down (`connection refused`) | 그 서버의 `systemctl status dba-agent` 또는 `node_exporter`. `dbactl agent get <host>`의 metrics 포트와 exporter 상태 |
| 대상은 있는데 down (timeout) | 그 서버 보안 그룹의 9900, 9100 |
| 주소가 엉뚱한 IP | `dbactl agent get <host>`의 `address`. NAT·프록시를 거쳐 controller에 접속하고 있으면 그 IP가 보인다. 같은 VPC에서 직접 연결하도록 한다 |
| exporter가 목록에 없음 | 인벤토리 갱신 전이다(기본 5분, Job 직후에는 바로). `dbactl agent get <host>`에 보이는지 확인 |
| Slack이 오지 않음 | `journalctl -u alertmanager | grep -i slack`. 모니터링 EC2의 아웃바운드 443, URL 파일 권한(0640 root:alertmanager) |
| Grafana 패널이 비어 있음 | 데이터 소스 `Prometheus`(uid `dba-prometheus`)가 `http://127.0.0.1:9090`인지(Thanos를 쓰면 `10904`). CPU 패널은 수집 몇 분 뒤부터 보인다 |

## 12. 지표 장기 보관 (Thanos, 선택)

설계와 결정은 [metrics-longterm.md](metrics-longterm.md). rpmbuilder 저장소 `thanos0`이 있어야 한다(아직 없음).

```bash
# 1) 패키지 (thanos 바이너리와 thanos@.service)
curl -sfo /etc/yum.repos.d/thanos0.repo $BASE/repos/thanos0.repo
dnf -y install thanos

# 2) Prometheus: external_labels, 로컬 압축 끄기, 보존 15일
sed -i 's/^  evaluation_interval: 30s$/  evaluation_interval: 30s\n  external_labels:\n    monitor: dba-aws/' /etc/prometheus/prometheus.yml   # 알리바바는 dba-alibaba
sed -i 's/--storage.tsdb.retention.time=30d/--storage.tsdb.retention.time=15d --storage.tsdb.min-block-duration=2h --storage.tsdb.max-block-duration=2h/' /etc/prometheus/prometheus.env
promtool check config /etc/prometheus/prometheus.yml && systemctl restart prometheus

# 3) 저장소 설정과 서비스 (AWS는 objstore-s3.yml, 알리바바는 objstore-oss.yml에 키를 넣어서)
install -d -o root -g prometheus -m 0750 /etc/thanos
install -o root -g prometheus -m 0640 deploy/monitoring/thanos/objstore-s3.yml /etc/thanos/objstore.yml
vi /etc/thanos/objstore.yml                       # bucket 이름
install -m 0644 deploy/monitoring/thanos/thanos.env /etc/thanos/thanos.env
install -d -o prometheus -g prometheus -m 0750 /data/thanos
for c in sidecar store query compact; do systemctl enable --now thanos@$c; done

# 4) 수집과 알림
install -d -m 0755 /etc/prometheus/scrape.d
install -m 0644 deploy/monitoring/thanos/scrape-thanos.yml /etc/prometheus/scrape.d/thanos.yml
install -m 0644 deploy/monitoring/thanos/rules-thanos.yml /etc/prometheus/rules/thanos.yml
systemctl reload prometheus

# 5) Grafana가 Thanos Query를 보게 (대시보드는 그대로)
install -m 0644 deploy/monitoring/grafana/provisioning/datasources/dba-thanos.yml /etc/grafana/provisioning/datasources/dba.yml
systemctl restart grafana-server

# 6) 확인 (첫 블록은 2시간 뒤)
curl -s 127.0.0.1:10904/api/v1/stores | head        # sidecar와 store가 보임
thanos tools bucket ls --objstore.config-file=/etc/thanos/objstore.yml
```

- 끄기: Grafana 데이터소스를 원래 `dba.yml`로 되돌리고, `scrape.d/thanos.yml`·`rules/thanos.yml`을 치운 뒤 `thanos@*`을 멈춘다. Prometheus 플래그는 그대로 둬도 된다(로컬 압축만 꺼진 상태).
- 알림 네 개(`DBAThanos*`)는 [metrics-longterm.md](metrics-longterm.md) 7장.

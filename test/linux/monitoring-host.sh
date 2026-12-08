#!/usr/bin/env bash
# monitoring-host.sh <container> <network> <outdir> : run.sh monitoring 의 후반 (개발 PC 에서 실행).
# deploy/monitoring 의 설정 그대로 Prometheus·Alertmanager·Grafana 컨테이너를 같은 네트워크에 띄우고
# (controller 이름만 dbatest 로 바꿈) http_sd 로 찾은 대상이 실제로 수집되는지 확인한다.
set -euo pipefail
export MSYS_NO_PATHCONV=1
NAME=$1 NET=$2 OUT=$3
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
dpath() { (cd "$1" && (pwd -W 2>/dev/null || pwd)); }
mkdir -p "$OUT"
M=$(dpath "$ROOT/deploy/monitoring"); O=$(dpath "$OUT")
step() { echo; echo "=== $*"; }
cx() { docker exec "$NAME" "$@"; }
PROM=http://dbaagent-mon-prom:9090
pq() { cx curl -sfG "$PROM/api/v1/query" --data-urlencode "query=$1"; }
# json <python expression on d> : stdin JSON
json() { python -c "import json,sys; d=json.load(sys.stdin); print($1)"; }
wait_until() { # wait_until <seconds> <description> <command>
  local n=$1 what=$2; shift 2
  for _ in $(seq "$n"); do eval "$*" >/dev/null 2>&1 && return 0; sleep 1; done
  echo "timed out waiting for: $what" >&2; eval "$*" || true; return 1
}

step "monitoring configs from deploy/monitoring (controller: dbatest)"
docker cp "$NAME:/var/lib/dba-controller/ca.crt" "$O/dba-ca.crt"
cx cat /etc/dba-controller/secrets/prometheus.token > "$OUT/dba-sd.token"
sed -e 's/dba-controller\.internal\.example/dbatest/g' -e 's/127\.0\.0\.1:9093/dbaagent-mon-am:9093/' \
  "$ROOT/deploy/monitoring/prometheus.yml" > "$OUT/prometheus.yml"
sed 's|http://127.0.0.1:9090|http://dbaagent-mon-prom:9090|' \
  "$ROOT/deploy/monitoring/grafana/provisioning/datasources/dba.yml" > "$OUT/datasource.yml"
echo https://hooks.slack.invalid/services/test > "$OUT/slack.url"

docker run -d --name dbaagent-mon-am --network "$NET" \
  -v "$M/alertmanager.yml:/etc/alertmanager/alertmanager.yml:ro" \
  -v "$O/slack.url:/etc/alertmanager/slack-prod.url:ro" -v "$O/slack.url:/etc/alertmanager/slack-default.url:ro" \
  prom/alertmanager:latest >/dev/null
docker run -d --name dbaagent-mon-prom --network "$NET" \
  -v "$O/prometheus.yml:/etc/prometheus/prometheus.yml:ro" -v "$M/rules:/etc/prometheus/rules:ro" \
  -v "$O/dba-ca.crt:/etc/prometheus/dba-ca.crt:ro" -v "$O/dba-sd.token:/etc/prometheus/dba-sd.token:ro" \
  prom/prometheus:latest >/dev/null
if [ "${GRAFANA:-1}" = 1 ]; then
  # /var/lib/grafana on tmpfs: its first-start sqlite migrations take minutes on Docker Desktop.
  # exec: Grafana 12+ installs the prometheus datasource as a plugin binary under it
  docker run -d --name dbaagent-mon-grafana --network "$NET" --tmpfs /var/lib/grafana:uid=472,gid=0,mode=0770,exec \
    -v "$O/datasource.yml:/etc/grafana/provisioning/datasources/dba.yml:ro" \
    -v "$M/grafana/provisioning/dashboards/dba.yml:/etc/grafana/provisioning/dashboards/dba.yml:ro" \
    -v "$M/grafana/dashboards:/etc/grafana/dashboards/dba:ro" grafana/grafana:latest >/dev/null
fi

step "Prometheus: controller, agent, node_exporter all up"
want='up{job=~"dba-controller|dba-agent|node"} == 1'
wait_until 120 "3 targets up" "[ \"\$(pq '$want' | json 'len(d[\"data\"][\"result\"])')\" = 3 ]"
pq 'up' | json '"\n".join(r["metric"]["job"]+" "+r["metric"].get("instance","")+" up="+r["value"][1] for r in d["data"]["result"])'

step "labels from http_sd (instance=hostname, env)"
[ "$(pq 'up{job="dba-agent",instance="test1",hostname="test1",env="dev"}' | json 'len(d["data"]["result"])')" = 1 ]
[ "$(pq 'up{job="node",instance="test1",env="dev"}' | json 'len(d["data"]["result"])')" = 1 ]
pq 'dba_agent_info' | json 'd["data"]["result"][0]["metric"]'
[ "$(pq 'dba_agent_info{hostname="test1",env="dev",exported_env=""}' | json 'len(d["data"]["result"])')" = 1 ]
[ "$(pq 'dba_controller_agents{env="dev",status="online"}' | json 'd["data"]["result"][0]["value"][1]')" = 1 ]
[ "$(pq 'dba_controller_store_up' | json 'd["data"]["result"][0]["value"][1]')" = 1 ]

step "rules loaded, Alertmanager connected"
cx curl -sf "$PROM/api/v1/rules" | json '", ".join(r["name"] for g in d["data"]["groups"] for r in g["rules"])'
[ "$(cx curl -sf "$PROM/api/v1/rules" | json 'sum(len(g["rules"]) for g in d["data"]["groups"])')" = 11 ]
wait_until 60 "alertmanager discovered" "[ \"\$(cx curl -sf $PROM/api/v1/alertmanagers | json 'len(d[\"data\"][\"activeAlertmanagers\"])')\" = 1 ]"
cx curl -sf http://dbaagent-mon-am:9093/api/v2/status | json 'd["cluster"]["status"]'

step "every dashboard query is valid PromQL and returns data"
python -c "
import json,sys
for p in json.load(open(sys.argv[1], encoding='utf-8'))['panels']:
    for t in p['targets']:
        print(p['title'] + '\t' + t['expr'].replace('\$env','.*').replace('\$hostname','.*'))
" "$M/grafana/dashboards/dba-fleet.json" | tr -d '\r' | while IFS=$'\t' read -r title expr; do
  n=$(pq "$expr" | json 'len(d["data"]["result"])')
  printf '  %-32s %s series\n' "$title" "$n"
  case "$title" in "Jobs finished"*|"CPU busy") ;; *) [ "$n" -gt 0 ] || { echo "no data: $expr" >&2; exit 1; } ;; esac
done

if [ "${GRAFANA:-1}" = 1 ]; then
  step "Grafana: provisioned datasource and dashboard"
  G=http://admin:admin@dbaagent-mon-grafana:3000
  wait_until 180 "grafana" "cx curl -sf $G/api/health"
  wait_until 30 "dashboard provisioned" "cx curl -sf $G/api/dashboards/uid/dba-fleet"
  cx curl -sf "$G/api/dashboards/uid/dba-fleet" | json 'd["meta"]["folderTitle"] + " / " + d["dashboard"]["title"] + " (" + str(len(d["dashboard"]["panels"])) + " panels)"'
  cx curl -sf "$G/api/datasources/uid/dba-prometheus/health" | json 'd["status"] + ": " + d["message"]'
fi
echo; echo "monitoring: OK"

#!/usr/bin/env bash
# monitoring.sh : run.sh monitoring 이 컨테이너(호스트명 dbatest, docker 네트워크) 안에서 실행.
# controller 의 Prometheus 리스너(:9443)를 켜고 agent·node_exporter 를 준비한다.
# 이후 run.sh 가 같은 네트워크의 Prometheus·Alertmanager·Grafana 컨테이너로 수집을 확인한다.
set -euo pipefail
. /usr/local/bin/lib.sh
TOKEN=/etc/dba-controller/secrets/prometheus.token

step "rpms: node-exporter 1.13.1, dba-agent 0.1.1, dba-controller"
build_node_exporter_rpms 1.13.1
build_dba_rpms 0.1.1

step "controller with prometheus.listen :9443"
dnf -y -q install /root/rpmbuild/RPMS/x86_64/dba-controller-0.1.0-1.DBA.x86_64.rpm
mkdir -p /etc/dba-controller/secrets
od -An -tx1 -N32 /dev/urandom | tr -d ' \n' > $TOKEN   # = openssl rand -hex 32 (no openssl in this image)
chown dba-controller: $TOKEN; chmod 600 $TOKEN
CTRL_HOST=dbatest CTRL_EXTRA="prometheus: {listen: ':9443', token_file: $TOKEN}" setup_controller
wait_for "prometheus listener" "curl -s -o /dev/null --cacert /var/lib/dba-controller/ca.crt https://dbatest:9443/metrics"

step "agent (connects to https://dbatest:8443, so the controller sees the container IP)"
setup_agent 0.1.1 test1
as_alice "dbactl job create --host test1 --type exporter_install --params '{\"exporter\":\"node_exporter\"}' --wait" | grep -E '^state'
wait_for "inventory with node_exporter" "as_alice 'dbactl agent get test1' | grep -q 'node_exporter.*active'"
as_alice "dbactl agent get test1" | grep -E '^address|node_exporter'

step "http_sd (curl)"
ip=$(getent ahostsv4 dbatest | awk 'NR==1{print $1}')
sd() { curl -s -o /tmp/sd.json -w '%{http_code}' --cacert /var/lib/dba-controller/ca.crt "$@"; }
[ "$(sd https://dbatest:9443/sd/v1/targets?type=agent)" = 401 ]
[ "$(sd -H "Authorization: Bearer $(cat $TOKEN)" https://dbatest:9443/sd/v1/targets?type=agent)" = 200 ]
cat /tmp/sd.json; echo
grep -q "\"$ip:9900\"" /tmp/sd.json
[ "$(sd -H "Authorization: Bearer $(cat $TOKEN)" https://dbatest:9443/sd/v1/targets?type=node_exporter)" = 200 ]
grep -q "\"$ip:9100\"" /tmp/sd.json
echo; echo "monitoring (controller side): OK"

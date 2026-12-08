#!/usr/bin/env bash
# exporter.sh : run.sh exporter 가 컨테이너 안에서 실행. rpmbuilder 의 node-exporter1 spec 으로
# 실제 node_exporter rpm 두 버전을 만들어 서명 저장소에 넣고, dbactl 로 설치·업데이트한다.
set -euo pipefail
. /usr/local/bin/lib.sh
RAW=https://raw.githubusercontent.com/bylee5/rpmbuilder/main/packages/prometheus/node-exporter1

step "node-exporter rpm (rpmbuilder spec, 공식 릴리스 tarball)"
mkdir -p /root/ne && cd /root/ne
for f in node-exporter1.spec node_exporter.service node-exporter.env; do curl -sfO "$RAW/$f"; done
cp node_exporter.service node-exporter.env /root/rpmbuild/SOURCES/
for v in 1.13.0 1.13.1; do
  curl -sfL -o /root/rpmbuild/SOURCES/node_exporter-$v.linux-amd64.tar.gz \
    "https://github.com/prometheus/node_exporter/releases/download/v$v/node_exporter-$v.linux-amd64.tar.gz"
  rpmbuild -bb --define "dist .DBA" --define "app_ver $v" node-exporter1.spec >/tmp/ne.log 2>&1 || { tail -20 /tmp/ne.log; exit 1; }
done
repo.sh add node-exporter1 /root/rpmbuild/RPMS/x86_64/node-exporter-*.rpm

step "controller and agent"
build_dba_rpms 0.1.1
setup_controller
setup_agent 0.1.1 test1

step "dbactl pkg versions --repo node-exporter1"
as_alice "dbactl pkg versions --host test1 --repo node-exporter1"

step "exporter_install node_exporter 1.13.0"
as_alice "dbactl job create --host test1 --type exporter_install --params '{\"exporter\":\"node_exporter\",\"version\":\"1.13.0\"}' --wait" | grep -E '^(state|result)|answers'
systemctl is-enabled node_exporter && systemctl is-active node_exporter
/usr/local/bin/node_exporter --version 2>&1 | grep 'version 1.13.0'
curl -sf localhost:9100/metrics > /tmp/ne.metrics; grep '^node_exporter_build_info' /tmp/ne.metrics

step "exporter_update (latest: 1.13.1)"
as_alice "dbactl job create --host test1 --type exporter_update --params '{\"exporter\":\"node_exporter\"}' --wait" | grep -E '^(state|result)'
/usr/local/bin/node_exporter --version 2>&1 | grep 'version 1.13.1'
curl -sf localhost:9100/metrics > /tmp/ne.metrics; grep '^node_exporter_build_info' /tmp/ne.metrics | grep 1.13.1

step "inventory (dbactl agent get)"
wait_for "inventory with node_exporter 1.13.1" "as_alice 'dbactl agent get test1' | grep -q 'node_exporter.*1.13.1.*active'"
as_alice "dbactl agent get test1"

step "agent /metrics (:9900)"
curl -sf localhost:9900/metrics > /tmp/agent.metrics; grep -E '^dba_(job_total|agent_controller_connected|agent_info)' /tmp/agent.metrics

echo; echo "exporter: OK"

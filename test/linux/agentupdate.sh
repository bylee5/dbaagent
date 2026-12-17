#!/usr/bin/env bash
# agentupdate.sh : run.sh agentupdate 가 컨테이너 안에서 실행. 실패하면 0 이 아닌 값으로 끝남.
set -euo pipefail
. /usr/local/bin/lib.sh

step "rpm 빌드 (packaging/rpm spec)"
build_dba_rpms 1.0.0 1.0.1
ls /srv/repo/yum/al2023/x86_64/dba-agent1/

step "controller (rpm, memory store)"
setup_controller

step "agent 1.0.0 (rpm from the signed repository)"
setup_agent 1.0.0 test1

step "dbactl pkg versions"
as_alice "dbactl pkg versions --host test1 --repo dba-agent1"

step "agent_update to the latest (1.0.1)"
as_alice "dbactl job create --host test1 --type agent_update --wait"
rpm -q dba-agent
[ "$(dba-agent -version)" = 1.0.1 ] || { echo "binary is $(dba-agent -version)"; exit 1; }
for _ in $(seq 100); do as_alice "dbactl agent list" | grep -q ' 1.0.1 ' && break; sleep 0.2; done
as_alice "dbactl agent list" | grep ' 1.0.1 '
journalctl -u dba-agent -o cat --no-pager | grep -E 'handed off|resuming|job succeeded' | sed 's/^/  log: /'
systemctl list-units --all 'dba-agent-update-*' --no-legend | sed 's/^/  leftover unit: /'

step "downgrade needs allow_downgrade"
if as_alice "dbactl job create --host test1 --type agent_update --params '{\"version\":\"1.0.0\"}' --wait" >/tmp/out 2>&1; then
  cat /tmp/out; echo "downgrade without allow_downgrade succeeded"; exit 1
fi
grep -m1 'message:' /tmp/out
as_alice "dbactl job create --host test1 --type agent_update --params '{\"version\":\"1.0.0\",\"allow_downgrade\":true}' --wait" | grep -E '^(state|result)'
[ "$(dba-agent -version)" = 1.0.0 ] || { echo "binary is $(dba-agent -version)"; exit 1; }
for _ in $(seq 100); do as_alice "dbactl agent list" | grep -q ' 1.0.0 ' && break; sleep 0.2; done
as_alice "dbactl agent list"
echo; echo "agentupdate: OK"

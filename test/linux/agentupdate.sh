#!/usr/bin/env bash
# agentupdate.sh : run.sh agentupdate 가 컨테이너 안에서 실행. 실패하면 0 이 아닌 값으로 끝남.
set -euo pipefail
step() { echo; echo "=== $*"; }
as_alice() { su - alice -c "$*"; }

step "rpm 빌드 (packaging/rpm spec)"
for v in 0.1.0 0.1.1; do
  rpmbuild -bb --define "dist .DBA" --define "app_ver $v" /root/specs/dba-agent0.spec >/tmp/rpmbuild.log 2>&1 || { tail -20 /tmp/rpmbuild.log; exit 1; }
done
rpmbuild -bb --define "dist .DBA" --define "app_ver 0.1.0" /root/specs/dba-controller0.spec >/tmp/rpmbuild.log 2>&1 || { tail -20 /tmp/rpmbuild.log; exit 1; }
repo.sh add dba-agent0 /root/rpmbuild/RPMS/x86_64/dba-agent-0.1.*.rpm
ls /srv/repo/yum/al2023/x86_64/dba-agent0/

step "controller (rpm, memory store)"
dnf -y -q install /root/rpmbuild/RPMS/x86_64/dba-controller-0.1.0-1.DBA.x86_64.rpm
useradd -m -G dba-operators alice
cat > /etc/dba-controller/controller.yaml <<'YAML'
agent_listen: ":8443"
server_names: [localhost]
controller_url: https://localhost:8443
operator_socket: /run/dba-controller/api.sock
operator_group: dba-operators
state_dir: /var/lib/dba-controller
master_key_file: /etc/dba-controller/keys/master.key
store:
  type: memory
admins: [alice]
YAML
systemctl start dba-controller
for _ in $(seq 50); do [ -S /run/dba-controller/api.sock ] && break; sleep 0.2; done
as_alice "dbactl whoami"

step "agent 0.1.0 (rpm from the signed repository)"
curl -sf -o /etc/yum.repos.d/dba-agent0.repo http://127.0.0.1:8080/repos/dba-agent0.repo
dnf -y -q install dba-agent-2:0.1.0-1.DBA
as_alice "dbactl agent token --host test1 --env dev" | sed -n '/^controller_url/,/^bootstrap_token/p' > /tmp/id.yaml
{ cat /tmp/id.yaml; cat <<'YAML'
state_dir: /var/lib/dba-agent
repo_base_url: http://127.0.0.1:8080
YAML
} > /etc/dba-agent/agent.yaml
systemctl start dba-agent
for _ in $(seq 100); do as_alice "dbactl agent list" | grep -q ' online ' && break; sleep 0.2; done
as_alice "dbactl agent list"

step "dbactl pkg versions"
as_alice "dbactl pkg versions --host test1 --repo dba-agent0"

step "agent_update to the latest (0.1.1)"
as_alice "dbactl job create --host test1 --type agent_update --wait"
rpm -q dba-agent
[ "$(dba-agent -version)" = 0.1.1 ] || { echo "binary is $(dba-agent -version)"; exit 1; }
for _ in $(seq 100); do as_alice "dbactl agent list" | grep -q ' 0.1.1 ' && break; sleep 0.2; done
as_alice "dbactl agent list" | grep ' 0.1.1 '
journalctl -u dba-agent -o cat --no-pager | grep -E 'handed off|resuming|job succeeded' | sed 's/^/  log: /'
systemctl list-units --all 'dba-agent-update-*' --no-legend | sed 's/^/  leftover unit: /'

step "downgrade needs allow_downgrade"
if as_alice "dbactl job create --host test1 --type agent_update --params '{\"version\":\"0.1.0\"}' --wait" >/tmp/out 2>&1; then
  cat /tmp/out; echo "downgrade without allow_downgrade succeeded"; exit 1
fi
grep -m1 'message:' /tmp/out
as_alice "dbactl job create --host test1 --type agent_update --params '{\"version\":\"0.1.0\",\"allow_downgrade\":true}' --wait" | grep -E '^(state|result)'
[ "$(dba-agent -version)" = 0.1.0 ] || { echo "binary is $(dba-agent -version)"; exit 1; }
for _ in $(seq 100); do as_alice "dbactl agent list" | grep -q ' 0.1.0 ' && break; sleep 0.2; done
as_alice "dbactl agent list"
echo; echo "agentupdate: OK"

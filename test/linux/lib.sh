#!/usr/bin/env bash
# lib.sh : 컨테이너 안 테스트 스크립트가 함께 쓰는 함수 (source 해서 사용)
set -euo pipefail
step() { echo; echo "=== $*"; }
as_alice() { su - alice -c "$*"; }

# build_dba_rpms <agent versions...> : packaging/rpm spec 으로 rpm 빌드, dba-agent 는 dba-agent0 저장소에 넣음
build_dba_rpms() {
  for v in "$@"; do
    rpmbuild -bb --define "dist .DBA" --define "app_ver $v" /root/specs/dba-agent0.spec >/tmp/rpmbuild.log 2>&1 || { tail -20 /tmp/rpmbuild.log; exit 1; }
  done
  rpmbuild -bb --define "dist .DBA" --define "app_ver 0.1.0" /root/specs/dba-controller0.spec >/tmp/rpmbuild.log 2>&1 || { tail -20 /tmp/rpmbuild.log; exit 1; }
  repo.sh add dba-agent0 /root/rpmbuild/RPMS/x86_64/dba-agent-*.rpm
}

# build_node_exporter_rpms <versions...> : rpmbuilder 의 node-exporter1 spec 과 공식 tarball 로 rpm 을 만들어
# node-exporter1 저장소에 넣음 (인터넷 필요)
build_node_exporter_rpms() {
  local raw=https://raw.githubusercontent.com/bylee5/rpmbuilder/main/packages/prometheus/node-exporter1
  mkdir -p /root/ne && cd /root/ne
  for f in node-exporter1.spec node_exporter.service node-exporter.env; do curl -sfO "$raw/$f"; done
  cp node_exporter.service node-exporter.env /root/rpmbuild/SOURCES/
  for v in "$@"; do
    curl -sfL -o /root/rpmbuild/SOURCES/node_exporter-$v.linux-amd64.tar.gz       "https://github.com/prometheus/node_exporter/releases/download/v$v/node_exporter-$v.linux-amd64.tar.gz"
    rpmbuild -bb --define "dist .DBA" --define "app_ver $v" node-exporter1.spec >/tmp/ne.log 2>&1 || { tail -20 /tmp/ne.log; exit 1; }
  done
  repo.sh add node-exporter1 /root/rpmbuild/RPMS/x86_64/node-exporter-*.rpm
  cd - >/dev/null
}

# setup_controller : rpm 설치, memory store, admin alice.
#   CTRL_HOST: agent 가 접속할 이름 (기본 localhost), CTRL_EXTRA: controller.yaml 에 덧붙일 내용
setup_controller() {
  dnf -y -q install /root/rpmbuild/RPMS/x86_64/dba-controller-0.1.0-1.DBA.x86_64.rpm
  useradd -m -G dba-operators alice
  cat > /etc/dba-controller/controller.yaml <<YAML
agent_listen: ":8443"
server_names: [localhost, ${CTRL_HOST:-localhost}]
controller_url: https://${CTRL_HOST:-localhost}:8443
operator_socket: /run/dba-controller/api.sock
operator_group: dba-operators
state_dir: /var/lib/dba-controller
master_key_file: /etc/dba-controller/keys/master.key
store:
  type: memory
admins: [alice]
${CTRL_EXTRA:-}
YAML
  systemctl start dba-controller
  for _ in $(seq 50); do [ -S /run/dba-controller/api.sock ] && break; sleep 0.2; done
  as_alice "dbactl whoami"
}

# setup_agent <version> <host> : 서명 저장소에서 dba-agent 설치, 토큰으로 등록
setup_agent() {
  curl -sf -o /etc/yum.repos.d/dba-agent0.repo http://127.0.0.1:8080/repos/dba-agent0.repo
  dnf -y -q install "dba-agent-2:$1-1.DBA"
  as_alice "dbactl agent token --host $2 --env dev" | sed -n '/^controller_url/,/^bootstrap_token/p' > /tmp/id.yaml
  { cat /tmp/id.yaml; cat <<'YAML'
state_dir: /var/lib/dba-agent
repo_base_url: http://127.0.0.1:8080
inventory_interval: 10s
YAML
  } > /etc/dba-agent/agent.yaml
  systemctl start dba-agent
  for _ in $(seq 100); do as_alice "dbactl agent list" | grep -q ' online ' && break; sleep 0.2; done
  as_alice "dbactl agent list"
}

# wait_for <description> <command> : 최대 30초
wait_for() {
  local what="$1"; shift
  for _ in $(seq 150); do eval "$*" >/dev/null 2>&1 && return 0; sleep 0.2; done
  echo "timed out waiting for: $what" >&2; return 1
}

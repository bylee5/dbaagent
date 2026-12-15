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

# build_top_rpms : rpmbuilder 의 mysqltop0·mongodbtop0 spec 으로 rpm 을 만들어 각 저장소에 넣음.
#   소스(GitHub 태그)와 휠(PyPI)은 rpmbuild 가 spec 의 Source URL 에서 직접 받는다 (인터넷 필요)
build_top_rpms() {
  local raw=https://raw.githubusercontent.com/bylee5/rpmbuilder/main/packages
  rpm -q python3-pip >/dev/null 2>&1 || dnf -y -q install python3-pip >/dev/null
  mkdir -p /root/top && cd /root/top
  curl -sfO $raw/mysql/mysqltop0/mysqltop0.spec
  curl -sfO $raw/mongodb/mongodbtop0/mongodbtop0.spec
  curl -sf -o /root/rpmbuild/SOURCES/mysqltop.ini $raw/mysql/mysqltop0/mysqltop.ini
  curl -sf -o /root/rpmbuild/SOURCES/mongodbtop.ini $raw/mongodb/mongodbtop0/mongodbtop.ini
  for s in mysqltop0 mongodbtop0; do
    rpmbuild -bb --define "dist .DBA" --define "_disable_source_fetch 0" $s.spec >/tmp/top.log 2>&1 || { tail -20 /tmp/top.log; exit 1; }
  done
  repo.sh add mysqltop0 /root/rpmbuild/RPMS/x86_64/mysqltop-*.rpm
  repo.sh add mongodbtop0 /root/rpmbuild/RPMS/x86_64/mongodbtop-*.rpm
  cd - >/dev/null
}

# setup_controller : rpm 설치, memory store (CTRL_CNF 가 있으면 그 [client] 파일로 MySQL 메타DB), admin alice.
#   CTRL_HOST: agent 가 접속할 이름 (기본 localhost), CTRL_EXTRA: controller.yaml 에 덧붙일 내용
setup_controller() {
  dnf -y -q install /root/rpmbuild/RPMS/x86_64/dba-controller-0.1.0-1.DBA.x86_64.rpm
  useradd -m -G dba-operators alice
  local store='store: {type: memory}'
  if [ -n "${CTRL_CNF:-}" ]; then store='store: {type: mysql, mysql_cnf: /etc/dba-controller/secrets/mysql.cnf, database: dba_controller}'; fi
  cat > /etc/dba-controller/controller.yaml <<YAML
agent_listen: ":8443"
server_names: [localhost, ${CTRL_HOST:-localhost}]
controller_url: https://${CTRL_HOST:-localhost}:8443
operator_socket: /run/dba-controller/api.sock
operator_group: dba-operators
state_dir: /var/lib/dba-controller
master_key_file: /etc/dba-controller/keys/master.key
$store
admins: [alice]
${CTRL_EXTRA:-}
YAML
  if [ -n "${CTRL_CNF:-}" ]; then # the metadata DB's [client] file (DESIGN 3.5.5: dba-controller 0600)
    printf '%s\n' "$CTRL_CNF" > /etc/dba-controller/secrets/mysql.cnf
    chown dba-controller: /etc/dba-controller/secrets/mysql.cnf; chmod 600 /etc/dba-controller/secrets/mysql.cnf
  fi
  if [ -n "${CTRL_ENV:-}" ]; then # e.g. S3 credentials for retention
    mkdir -p /etc/systemd/system/dba-controller.service.d
    { echo "[Service]"; for kv in $CTRL_ENV; do echo "Environment=$kv"; done; } > /etc/systemd/system/dba-controller.service.d/test-env.conf
    systemctl daemon-reload
  fi
  systemctl start dba-controller
  for _ in $(seq 1500); do [ -S /run/dba-controller/api.sock ] && break; sleep 0.2; done  # a MySQL store migrates first (over a minute on a slow disk)
  [ -S /run/dba-controller/api.sock ] || { journalctl -u dba-controller -n 20 --no-pager; exit 1; }
  as_alice "dbactl whoami"
}

# setup_agent <version> <host> : 서명 저장소에서 dba-agent 설치, 토큰으로 등록.
#   AGENT_EXTRA: agent.yaml 에 덧붙일 내용, AGENT_ENV: "K=V ..." dba-agent 서비스 환경 변수
setup_agent() {
  curl -sf -o /etc/yum.repos.d/dba-agent0.repo http://127.0.0.1:8080/repos/dba-agent0.repo
  dnf -y -q install "dba-agent-2:$1-1.DBA"
  as_alice "dbactl agent token --host $2 --env dev" | sed -n '/^controller_url/,/^bootstrap_token/p' > /tmp/id.yaml
  { cat /tmp/id.yaml; cat <<'YAML'
state_dir: /var/lib/dba-agent
repo_base_url: http://127.0.0.1:8080
inventory_interval: 10s
YAML
    echo "${AGENT_EXTRA:-}"
  } > /etc/dba-agent/agent.yaml
  if [ -n "${AGENT_ENV:-}" ]; then # e.g. S3 credentials (on EC2 the Instance Role provides them)
    mkdir -p /etc/systemd/system/dba-agent.service.d
    { echo "[Service]"; for kv in $AGENT_ENV; do echo "Environment=$kv"; done; } > /etc/systemd/system/dba-agent.service.d/test-env.conf
    systemctl daemon-reload
  fi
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

# build_mysql_rpms : rpmbuilder 의 mysql84·mysqlsh·mysqld-exporter0 spec 으로 rpm 을 만들어 저장소에 넣음.
#   소스 tarball 은 run.sh 가 /root/rpmbuild/SOURCES 에 넣어 둔다 (MYSQL_VERS, MYSQLSH_VER, MYSQLD_EXPORTER_VER).
#   mysql 은 시험 시간을 줄이려고 공식 minimal tarball 로, 감사 플러그인(소스 빌드) 없이 만든다.
build_mysql_rpms() {
  local raw=https://raw.githubusercontent.com/bylee5/rpmbuilder/main/packages
  mkdir -p /root/my && cd /root/my
  curl -sfO $raw/mysql/mysql84/mysql84.spec
  curl -sfO $raw/mysql/mysqlsh/mysqlsh.spec
  curl -sfO $raw/prometheus/mysqld-exporter0/mysqld-exporter0.spec
  curl -sf -o /root/rpmbuild/SOURCES/my.cnf $raw/mysql/common/my.cnf
  curl -sf -o /root/rpmbuild/SOURCES/mysqld.service $raw/mysql/common/mysqld.service
  for f in mysqld_exporter.service mysqld-exporter.env; do curl -sf -o /root/rpmbuild/SOURCES/$f $raw/prometheus/mysqld-exporter0/$f; done
  # mysqld-exporter 의 my.cnf 는 mysql 의 my.cnf 와 이름이 같다: rpm 을 따로 만든다
  sed -i 's|^%global tarname    mysql-%{mysql_ver}-linux-glibc%{glibc}-%{_arch}$|%global tarname    mysql-%{mysql_ver}-linux-glibc%{glibc}-%{_arch}-minimal|' mysql84.spec
  grep -q -- '-minimal$' mysql84.spec
  for v in $MYSQL_VERS; do
    rpmbuild -bb --without server_audit --define "dist .DBA" --define "mysql_ver $v" mysql84.spec >/tmp/rb.log 2>&1 || { tail -30 /tmp/rb.log; exit 1; }
  done
  rpmbuild -bb --define "dist .DBA" --define "mysqlsh_ver $MYSQLSH_VER" mysqlsh.spec >/tmp/rb.log 2>&1 || { tail -30 /tmp/rb.log; exit 1; }
  mkdir -p /root/exp/SOURCES && cp /root/rpmbuild/SOURCES/mysqld_exporter* /root/rpmbuild/SOURCES/mysqld-exporter.env /root/exp/SOURCES/
  curl -sf -o /root/exp/SOURCES/my.cnf $raw/prometheus/mysqld-exporter0/my.cnf
  rpmbuild -bb --define "_sourcedir /root/exp/SOURCES" --define "dist .DBA" --define "app_ver $MYSQLD_EXPORTER_VER" mysqld-exporter0.spec >/tmp/rb.log 2>&1 || { tail -30 /tmp/rb.log; exit 1; }
  repo.sh add mysql84 /root/rpmbuild/RPMS/x86_64/mysql-8*.rpm
  repo.sh add mysqlsh /root/rpmbuild/RPMS/x86_64/mysql-shell-*.rpm
  repo.sh add mysqld-exporter0 /root/rpmbuild/RPMS/x86_64/mysqld-exporter-*.rpm
  cd - >/dev/null
}

# build_mongo_rpms : rpmbuilder 의 mongodb83·mongodb-tools100·mongosh2·mongodb-exporter0 spec 으로 rpm 을 만들어 저장소에 넣음.
#   소스 tarball 은 run.sh 가 /root/rpmbuild/SOURCES 에 넣어 둔다 (MONGO_VERS, MONGO_TOOLS_VER, MONGOSH_VER, MONGODB_EXPORTER_VER).
build_mongo_rpms() {
  local raw=https://raw.githubusercontent.com/bylee5/rpmbuilder/main/packages
  mkdir -p /root/mg && cd /root/mg
  curl -sfO $raw/mongodb/mongodb83/mongodb83.spec
  curl -sfO $raw/mongodb/mongodb-tools100/mongodb-tools100.spec
  curl -sfO $raw/mongodb/mongosh2/mongosh2.spec
  curl -sfO $raw/prometheus/mongodb-exporter0/mongodb-exporter0.spec
  for f in mongod.conf mongod.service; do curl -sf -o /root/rpmbuild/SOURCES/$f $raw/mongodb/common/$f; done
  for f in mongodb_exporter.service mongodb-exporter.env; do curl -sf -o /root/rpmbuild/SOURCES/$f $raw/prometheus/mongodb-exporter0/$f; done
  for v in $MONGO_VERS; do
    rpmbuild -bb --define "dist .DBA" --define "mongo_ver $v" mongodb83.spec >/tmp/rb.log 2>&1 || { tail -30 /tmp/rb.log; exit 1; }
  done
  rpmbuild -bb --define "dist .DBA" --define "tools_ver $MONGO_TOOLS_VER" mongodb-tools100.spec >/tmp/rb.log 2>&1 || { tail -30 /tmp/rb.log; exit 1; }
  rpmbuild -bb --define "dist .DBA" --define "msh_ver $MONGOSH_VER" mongosh2.spec >/tmp/rb.log 2>&1 || { tail -30 /tmp/rb.log; exit 1; }
  rpmbuild -bb --define "dist .DBA" --define "app_ver $MONGODB_EXPORTER_VER" mongodb-exporter0.spec >/tmp/rb.log 2>&1 || { tail -30 /tmp/rb.log; exit 1; }
  repo.sh add mongodb83 /root/rpmbuild/RPMS/x86_64/mongodb-8*.rpm
  repo.sh add mongodb-tools100 /root/rpmbuild/RPMS/x86_64/mongodb-tools-*.rpm
  repo.sh add mongosh2 /root/rpmbuild/RPMS/x86_64/mongosh-*.rpm
  repo.sh add mongodb-exporter0 /root/rpmbuild/RPMS/x86_64/mongodb-exporter-*.rpm
  cd - >/dev/null
}

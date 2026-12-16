#!/usr/bin/env bash
# labctl.sh <phase> : lab.sh 가 controller 컨테이너(ctl) 안에서 실행. 웹 UI 실습 환경 (lab.sh 머리말 참고).
#
#   old        rpm 빌드, 저장소에 "지금 설치된" 버전만 넣음 (MySQL 8.4.13, MongoDB 8.3.16, mongosh 2.14.0,
#              mysqld_exporter 0.17.2, dba-agent 0.1.0) 과 아무 데도 설치하지 않는 node_exporter 1.9.1·mysqltop·mongodbtop
#   controller controller (메타DB·S3·웹 UI :8444), alice 를 세 env 의 admin 과 웹 계정으로
#   token <host> <env>   agent 등록 token (agent.yaml 의 앞 5줄)
#   engines    db-prod-01·db-stg-01 에 MySQL, db-dev-01 에 MongoDB 설치
#   backups    서버마다 백업 한 번
#   new        저장소에 새 버전을 넣음 (MySQL 8.4.13.1, MongoDB 8.3.17, mongosh 2.14.3,
#              mysqld_exporter 0.21.0, dba-agent 0.1.1)
set -euo pipefail
. /usr/local/bin/lib.sh
# .repo 의 baseurl 은 agent 의 repo_base_url(http://127.0.0.1:8080) 아래여야 한다: ctl 은 직접, DB 서버는 repo-proxy.py 로
export MYSQLSH_VER=26.10.0.1 MONGO_TOOLS_VER=100.20.1 MONGODB_EXPORTER_VER=0.55.0   # 한 버전만 쓰는 것
S3='backup: {bucket: dba-backups, region: us-east-1, endpoint: "http://minio:9000"}'
S3ENV="AWS_ACCESS_KEY_ID=dbatest AWS_SECRET_ACCESS_KEY=dbatest-secret"
RPMS=/root/rpmbuild/RPMS/x86_64
job() { # job <host> <type> <params> [confirm]
  as_alice "dbactl job create --host $1 --type $2 --params '$3' ${4:+--confirm $4} --wait" > /tmp/job.out 2>&1 || true
  grep -E '^(state|message)' /tmp/job.out
  grep -q '^state: *SUCCEEDED' /tmp/job.out || { cat /tmp/job.out; exit 1; }
}

case "${1:-}" in
old)
  step "repository server (systemd, :8080; other containers reach it as repo:8080)"
  cat > /etc/systemd/system/lab-repo.service <<'UNIT'
[Unit]
Description=lab yum repository
[Service]
ExecStart=/usr/bin/python3 -m http.server 8080 -b 0.0.0.0 -d /srv/repo
Restart=always
[Install]
WantedBy=multi-user.target
UNIT
  REPO_SERVE=0 repo.sh init
  systemctl daemon-reload && systemctl enable --now lab-repo
  wait_for "repository" "curl -sf http://127.0.0.1:8080/keys/RPM-GPG-KEY-DBA"

  step "dba rpms: agent 0.1.0 and 0.1.1, controller 0.1.0 (only 0.1.0 published)"
  for v in 0.1.0 0.1.1; do
    rpmbuild -bb --define "dist .DBA" --define "app_ver $v" /root/specs/dba-agent0.spec >/tmp/rb.log 2>&1 || { tail -20 /tmp/rb.log; exit 1; }
  done
  rpmbuild -bb --define "dist .DBA" --define "app_ver 0.1.0" /root/specs/dba-controller0.spec >/tmp/rb.log 2>&1 || { tail -20 /tmp/rb.log; exit 1; }
  repo.sh add dba-agent0 $RPMS/dba-agent-0.1.0-*.rpm

  step "MySQL 8.4.13, mysql-shell, mysqld_exporter 0.17.2"
  MYSQL_VERS=8.4.13 MYSQLD_EXPORTER_VER=0.17.2 build_mysql_rpms
  step "MongoDB 8.3.16, mongodb-tools, mongosh 2.14.0, mongodb_exporter"
  MONGO_VERS=8.3.16 MONGOSH_VER=2.14.0 build_mongo_rpms
  step "node_exporter 1.9.1 (not installed anywhere: the servers page shows it under 설치 가능)"
  build_node_exporter_rpms 1.9.1
  step "mysqltop, mongodbtop (not installed anywhere: 설치 가능)"
  build_top_rpms
  ls /srv/repo/yum/al2023/x86_64/ ;;

controller)
  step "controller: MySQL metadata DB, S3, web UI on :8444"
  CTRL_HOST=ctl CTRL_CNF=$'[client]\nuser=dba_controller\npassword=metadb-pw\nhost=metadb\nport=3306' \
    CTRL_EXTRA="$S3"$'\nweb:\n  listen: ":8444"' CTRL_ENV="$S3ENV" setup_controller
  systemctl enable dba-controller
  for e in prod stg dev; do as_alice "dbactl role set alice $e admin" >/dev/null; done
  as_alice "dbactl web user add alice" | tee /root/web-alice.txt ;;

token)
  as_alice "dbactl agent token --host $2 --env $3" | sed -n '/^controller_url/,/^bootstrap_token/p' ;;

engines)
  wait_for "three agents online" "[ \"\$(as_alice 'dbactl agent list' | grep -c ' online ')\" = 3 ]"
  as_alice "dbactl agent list"
  step "MySQL 8.4.13 on db-prod-01 (prod: confirm) and db-stg-01"
  job db-prod-01 install '{"engine":"mysql","repo":"mysql84","version":"8.4.13"}' db-prod-01
  job db-stg-01 install '{"engine":"mysql","repo":"mysql84","version":"8.4.13"}'
  step "MongoDB 8.3.16 on db-dev-01"
  job db-dev-01 install '{"engine":"mongodb","repo":"mongodb83","version":"8.3.16","settings":{"replication.oplogSizeMB":"990"}}'
  step "backup tools, installed on their own (compat rule: mongodb-tools for 8.3)"
  as_alice "dbactl compat set mongodb 8.3 --tool-repo mongodb-tools100 --tool mongodb-tools --min-tool 100.20.0 --note 'lab: tools 100.20 for 8.3'"
  job db-prod-01 tool_install '{"tool":"mysql-shell"}' db-prod-01
  job db-stg-01 tool_install '{"tool":"mysql-shell"}'
  job db-dev-01 tool_install '{"tool":"mongodb-tools"}'
  job db-dev-01 tool_install '{"tool":"mongosh"}' ;;

backups)
  step "a backup of each server, so the backups page has something"
  for he in db-prod-01:mysql db-stg-01:mysql db-dev-01:mongodb; do
    as_alice "dbactl backup run --host ${he%%:*} --engine ${he##*:} --note lab --wait" | grep -E '^backup ' || true
  done ;;

new)
  step "newer builds: MySQL 8.4.13.1, mysqld_exporter 0.21.0"
  MYSQL_VERS=8.4.13.1 MYSQLD_EXPORTER_VER=0.21.0 build_mysql_rpms
  step "MongoDB 8.3.17, mongosh 2.14.3"
  MONGO_VERS=8.3.17 MONGOSH_VER=2.14.3 build_mongo_rpms
  step "dba-agent 0.1.1"
  repo.sh add dba-agent0 $RPMS/dba-agent-0.1.1-*.rpm
  for r in mysql84 mysqld-exporter0 mongodb83 mongosh2 dba-agent0; do
    echo "$r: $(ls /srv/repo/yum/al2023/x86_64/$r/*.rpm | xargs -n1 basename | tr '\n' ' ')"
  done ;;

*) sed -n '2,11p' "$0"; exit 1 ;;
esac

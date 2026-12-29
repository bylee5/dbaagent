#!/usr/bin/env bash
# labctl.sh <phase> : lab.sh 가 controller 컨테이너(ctl) 안에서 실행. 웹 UI 실습 환경 (lab.sh 머리말 참고).
#
#   old        rpm 빌드, 저장소에 "지금 설치된" 버전만 넣음 (MySQL 8.4.13, MongoDB 8.3.16, mongosh 2.14.0,
#              mysqld_exporter 0.17.2, dba-agent 1.0.0) 과 아무 데도 설치하지 않는 node_exporter 1.9.1·mysqltop·mongodbtop
#              그리고 lab.sh 가 rpmbuilder 에서 복사해 둔 rpm(/root/rb/<저장소>/: postgresql19 등)
#   infra      이 컨테이너 안의 메타DB(MySQL 공식 tarball)·S3(SeaweedFS)·ClickHouse(rpm, 스키마·계정)
#   controller controller (메타DB·S3·ClickHouse·웹 UI :8444), alice 를 세 env 의 admin 과 웹 계정으로
#   token <host> <env>   agent 등록 token (agent.yaml 의 앞 5줄)
#   engines    db-prod-01 에 MySQL·MongoDB, db-stg-01 에 MySQL·PostgreSQL 설치 (작은 메모리 값)
#   backups    서버마다 백업 한 번
#   new        저장소에 새 버전을 넣음 (MySQL 8.4.13.1, MongoDB 8.3.17, mongosh 2.14.3,
#              mysqld_exporter 0.21.0, dba-agent 1.0.1)
set -euo pipefail
. /usr/local/bin/lib.sh
# .repo 의 baseurl 은 agent 의 repo_base_url(http://127.0.0.1:8080) 아래여야 한다: ctl 은 직접, DB 서버는 repo-proxy.py 로
export MYSQLSH_VER=26.10.0.1 MONGO_TOOLS_VER=100.20.1 MONGODB_EXPORTER_VER=0.55.0   # 한 버전만 쓰는 것
S3='backup: {bucket: dba-backups, region: us-east-1, endpoint: "http://minio:9100"}'
CH_PW="relay:lab-ch-relay events:lab-ch-events reader:lab-ch-reader"   # lab only
# small engines: the containers have 2g and the Docker VM about 10g (innodb_dedicated_server would take the VM's)
MYSQL_SET='"settings":{"innodb_dedicated_server":"OFF","innodb_buffer_pool_size":"256M","innodb_redo_log_capacity":"256M"}'
MONGO_SET='"settings":{"replication.oplogSizeMB":"990","storage.wiredTiger.engineConfig.cacheSizeGB":"0.25"}'
PG_SET='"settings":{"shared_buffers":"128MB"}'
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

  step "dba rpms: agent 1.0.0 and 1.0.1, controller 1.0.0 (only 1.0.0 published)"
  for v in 1.0.0 1.0.1; do
    rpmbuild -bb --define "dist .DBA" --define "app_ver $v" /root/specs/dba-agent1.spec >/tmp/rb.log 2>&1 || { tail -20 /tmp/rb.log; exit 1; }
  done
  rpmbuild -bb --define "dist .DBA" --define "app_ver 1.0.0" /root/specs/dba-controller1.spec >/tmp/rb.log 2>&1 || { tail -20 /tmp/rb.log; exit 1; }
  repo.sh add dba-agent1 $RPMS/dba-agent-1.0.0-*.rpm

  step "MySQL 8.4.13, mysql-shell, mysqld_exporter 0.17.2"
  MYSQL_VERS=8.4.13 MYSQLD_EXPORTER_VER=0.17.2 build_mysql_rpms
  step "MongoDB 8.3.16, mongodb-tools, mongosh 2.14.0, mongodb_exporter"
  MONGO_VERS=8.3.16 MONGOSH_VER=2.14.0 build_mongo_rpms
  step "node_exporter 1.9.1 (not installed anywhere: the servers page shows it under 설치 가능)"
  build_node_exporter_rpms 1.9.1
  step "mysqltop, mongodbtop (not installed anywhere: 설치 가능)"
  build_top_rpms
  step "rpmbuilder builds copied by lab.sh (PostgreSQL 19, postgres_exporter, postgresqltop, XtraBackup 8.4)"
  for d in /root/rb/*/; do [ -d "$d" ] && ls "$d"*.rpm >/dev/null 2>&1 && repo.sh add "$(basename "$d")" "$d"*.rpm; done
  ls /srv/repo/yum/al2023/x86_64/ ;;

infra)
  step "metadata DB: MySQL 8.4.13 (official minimal tarball) on 127.0.0.1:3306, small"
  dnf -y -q install libaio numactl-libs xz >/dev/null 2>&1 || true
  id metadb >/dev/null 2>&1 || useradd -r -M -s /sbin/nologin metadb
  mkdir -p /opt/metadb /var/lib/metadb && tar xJf /root/rpmbuild/SOURCES/mysql-8.4.13-linux-glibc2.28-x86_64-minimal.tar.xz -C /opt/metadb --strip-components=1
  cat > /etc/metadb.cnf <<'CNF'
[mysqld]
user = metadb
basedir = /opt/metadb
datadir = /var/lib/metadb/data
socket = /var/lib/metadb/mysqld.sock
bind-address = 127.0.0.1
port = 3306
mysqlx = OFF
skip-log-bin
performance_schema = OFF
innodb_buffer_pool_size = 128M
innodb_redo_log_capacity = 64M
max_connections = 200
log-error = /var/lib/metadb/error.log
CNF
  chown -R metadb: /var/lib/metadb
  [ -d /var/lib/metadb/data ] || /opt/metadb/bin/mysqld --defaults-file=/etc/metadb.cnf --initialize-insecure
  cat > /etc/systemd/system/lab-metadb.service <<'UNIT'
[Unit]
Description=lab controller metadata DB (MySQL)
After=network.target
[Service]
User=metadb
ExecStart=/opt/metadb/bin/mysqld --defaults-file=/etc/metadb.cnf
LimitNOFILE=65535
Restart=on-failure
[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload && systemctl enable --now lab-metadb
  wait_for "metadata DB" "/opt/metadb/bin/mysql -uroot -S /var/lib/metadb/mysqld.sock -e 'SELECT 1'"
  /opt/metadb/bin/mysql -uroot -S /var/lib/metadb/mysqld.sock -e "
    CREATE DATABASE IF NOT EXISTS dba_controller;
    CREATE USER IF NOT EXISTS dba_controller@'127.0.0.1' IDENTIFIED BY 'metadb-pw';
    CREATE USER IF NOT EXISTS dba_controller@localhost IDENTIFIED BY 'metadb-pw';
    GRANT ALL ON dba_controller.* TO dba_controller@'127.0.0.1', dba_controller@localhost;"

  step "S3: SeaweedFS on :9100 (the DB servers reach it as minio:9100), bucket dba-backups"
  mkdir -p /var/lib/lab-s3
  printf '%s' '{"identities":[{"name":"dbatest","credentials":[{"accessKey":"dbatest","secretKey":"dbatest-secret"}],"actions":["Admin","Read","Write","List","Tagging"]}]}' > /etc/lab-s3.json
  # the yum repository has :8080, ClickHouse :9000: weed's own ports are moved off them
  cat > /etc/systemd/system/lab-s3.service <<'UNIT'
[Unit]
Description=lab S3 (SeaweedFS)
After=network.target
[Service]
ExecStart=/usr/local/bin/weed server -dir=/var/lib/lab-s3 -ip=127.0.0.1 -ip.bind=0.0.0.0 -master.port=9333 -volume.port=8081 -filer.port=8888 -master.volumeSizeLimitMB=256 -volume.max=0 -s3 -s3.port=9100 -s3.config=/etc/lab-s3.json
Restart=on-failure
[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload && systemctl enable --now lab-s3
  for _ in $(seq 120); do
    echo "s3.bucket.create -name dba-backups" | weed shell -master=localhost:9333 >/dev/null 2>&1
    echo s3.bucket.list | weed shell -master=localhost:9333 2>/dev/null | grep -q dba-backups && break
    sleep 1
  done
  echo s3.bucket.list | weed shell -master=localhost:9333 2>/dev/null | grep -q dba-backups

  step "ClickHouse (rpmbuilder clickhouse268) on 127.0.0.1:8123, small; schema and accounts (deploy/clickhouse)"
  if ls /root/ch/clickhouse-*.rpm >/dev/null 2>&1; then
    dnf -y -q install /root/ch/clickhouse-*.rpm >/dev/null
    cat > /etc/clickhouse-server/config.d/lab.xml <<'XML'
<clickhouse>
    <max_server_memory_usage>1073741824</max_server_memory_usage>
    <mark_cache_size>134217728</mark_cache_size>
    <index_mark_cache_size>0</index_mark_cache_size>
    <logger><level>warning</level></logger>
    <trace_log remove="1"/>
    <text_log remove="1"/>
    <metric_log remove="1"/>
    <asynchronous_metric_log remove="1"/>
</clickhouse>
XML
    # no watchdog process (a second clickhouse of about 120MB)
    mkdir -p /etc/systemd/system/clickhouse-server.service.d
    printf "[Service]\nEnvironment=CLICKHOUSE_WATCHDOG_ENABLE=0\n" > /etc/systemd/system/clickhouse-server.service.d/lab.conf
    systemctl daemon-reload && systemctl enable --now clickhouse-server
    wait_for "ClickHouse" "clickhouse-client -q 'SELECT 1'"
    sh /root/chschema/apply.sh schema >/dev/null
    for kv in $CH_PW; do export "CH_PW_$(echo "${kv%%:*}" | tr a-z A-Z)=${kv#*:}"; done
    CH_PW_COLLECTOR=lab-ch-collector sh /root/chschema/apply.sh accounts >/dev/null
    clickhouse-client -q "SELECT name FROM system.users ORDER BY name FORMAT CSV" | tr '\n' ' '; echo
  else
    echo "no clickhouse rpm in /root/ch: log collection stays off"
  fi ;;

controller)
  step "controller: MySQL metadata DB, S3, ClickHouse, web UI on :8444"
  extra="$S3"$'\nweb:\n  listen: ":8444"'
  systemctl is-active -q clickhouse-server && extra="$extra"$'\nlog:\n  clickhouse_url: http://127.0.0.1:8123'
  [ -n "${SLACK_CHANNEL:-}" ] && extra="$extra"$'\nslack:\n  bot_channels: {default: '"$SLACK_CHANNEL"'}'
  CTRL_HOST=ctl CTRL_CNF=$'[client]\nuser=dba_controller\npassword=metadb-pw\nhost=127.0.0.1\nport=3306' \
    CTRL_EXTRA="$extra" CTRL_ENV="$S3ENV" setup_controller
  # the metadata DB is in this container: start after it
  mkdir -p /etc/systemd/system/dba-controller.service.d
  printf "[Unit]\nAfter=lab-metadb.service lab-s3.service clickhouse-server.service\nWants=lab-metadb.service\n" > /etc/systemd/system/dba-controller.service.d/lab-order.conf
  systemctl daemon-reload && systemctl enable dba-controller
  for e in prod stg dev; do as_alice "dbactl role set alice $e admin" >/dev/null; done
  if systemctl is-active -q clickhouse-server; then
    for kv in $CH_PW; do printf %s "${kv#*:}" | as_alice "dbactl log secret set clickhouse.${kv%%:*}" >/dev/null; done
    as_alice "dbactl log secret status"
  fi
  as_alice "dbactl web user add alice" | tee /root/web-alice.txt ;;

token)
  as_alice "dbactl agent token --host $2 --env $3" | sed -n '/^controller_url/,/^bootstrap_token/p' ;;

engines)
  wait_for "two agents online" "[ \"\$(as_alice 'dbactl agent list' | grep -c ' online ')\" = 2 ]"
  as_alice "dbactl agent list"
  step "MySQL 8.4.13 on db-prod-01 (prod: confirm) and db-stg-01"
  job db-prod-01 install '{"engine":"mysql","repo":"mysql84","version":"8.4.13",'"$MYSQL_SET"'}' db-prod-01
  job db-stg-01 install '{"engine":"mysql","repo":"mysql84","version":"8.4.13",'"$MYSQL_SET"'}'
  step "MongoDB 8.3.16 on db-prod-01"
  job db-prod-01 install '{"engine":"mongodb","repo":"mongodb83","version":"8.3.16",'"$MONGO_SET"'}' db-prod-01
  if [ -d /srv/repo/yum/al2023/x86_64/postgresql19 ]; then
    step "PostgreSQL 19 on db-stg-01"
    job db-stg-01 install '{"engine":"postgresql","repo":"postgresql19",'"$PG_SET"'}'
  fi
  step "backup tools, installed on their own (compat rule: mongodb-tools for 8.3)"
  as_alice "dbactl compat set mongodb 8.3 --tool-repo mongodb-tools100 --tool mongodb-tools --min-tool 100.20.0 --note 'lab: tools 100.20 for 8.3'"
  job db-prod-01 tool_install '{"tool":"mysql-shell"}' db-prod-01
  job db-stg-01 tool_install '{"tool":"mysql-shell"}'
  job db-prod-01 tool_install '{"tool":"mongodb-tools"}' db-prod-01
  job db-prod-01 tool_install '{"tool":"mongosh"}' db-prod-01 ;;

backups)
  step "a backup of each server, so the backups page has something"
  for he in db-prod-01:mysql db-stg-01:mysql db-prod-01:mongodb db-stg-01:postgresql; do
    as_alice "dbactl backup run --host ${he%%:*} --engine ${he##*:} --note lab --wait" | grep -E '^backup ' || true
  done ;;

new)
  step "newer builds: MySQL 8.4.13.1, mysqld_exporter 0.21.0"
  MYSQL_VERS=8.4.13.1 MYSQLD_EXPORTER_VER=0.21.0 build_mysql_rpms
  step "MongoDB 8.3.17, mongosh 2.14.3"
  MONGO_VERS=8.3.17 MONGOSH_VER=2.14.3 build_mongo_rpms
  step "dba-agent 1.0.1"
  repo.sh add dba-agent1 $RPMS/dba-agent-1.0.1-*.rpm
  rm -rf /root/rpmbuild/BUILD/* /root/rpmbuild/BUILDROOT/*   # the rpms are in the repository; the trees take GBs
  for r in mysql84 mysqld-exporter0 mongodb83 mongosh2 dba-agent1; do
    echo "$r: $(ls /srv/repo/yum/al2023/x86_64/$r/*.rpm | xargs -n1 basename | tr '\n' ' ')"
  done ;;

*) sed -n '2,14p' "$0"; exit 1 ;;
esac

#!/usr/bin/env bash
# ops.sh <phase> : run.sh ops 가 두 컨테이너에서 차례로 실행 (M5 운영 강화, DESIGN 11).
#   db1 (dbatest): controller (메타DB: dbaagent-metadb 컨테이너) + agent db1 + MySQL 원본
#   db2          : agent db2 (env stg) + MySQL 시험 서버 (restore_test 대상: dev 백업을 controller 경유로 읽음)
#
#   source      (db1) rpm, controller, db1 에 MySQL 설치·데이터·백업, db2 등록 token
#   db2         (db2) 저장소·token 으로 agent 설치
#   restoretest (db1) db2 에 MySQL 설치, restore_test 두 번(new-host → in-place), verified_at, 주간 일정
#   db2-check   (db2) 복구된 데이터, 교체된 데이터 디렉터리 삭제, restore_test 상태 파일, 지표
#   failure     (db1) 실행 중 Job 의 agent 재시작, controller 중단 중 정책 백업·binlog 업로드, 복구 후 outbox 전달
#   keys        (db1) master key 복구 연습: vault export → 키·CA·메타DB 접속 파일 분실 → 기동 거부 → -restore-keys → 복구
set -euo pipefail
. /usr/local/bin/lib.sh
S3='backup: {bucket: dba-backups, region: us-east-1, endpoint: "http://minio:9000"}'
S3ENV="AWS_ACCESS_KEY_ID=dbatest AWS_SECRET_ACCESS_KEY=dbatest-secret"
SECRETS=/etc/dba-agent/secrets/mysql.cnf
q() { mysql --defaults-extra-file=$SECRETS -N -e "$1"; }
job_ok() { grep -q '^state: *SUCCEEDED' /tmp/job.out || { cat /tmp/job.out; journalctl -u dba-agent -n 40 --no-pager; exit 1; }; }
backup_now() { # backup_now : prints the id of a new backup of db1
  as_alice "dbactl backup run --host db1 --note lab --wait" > /tmp/backup.out
  awk '/^backup /{sub(":", "", $2); print $2}' /tmp/backup.out
}
last_backup() { grep -o '"id":"[^"]*"' /var/lib/dba-agent/backup-last-mysql.json | head -1 | cut -d'"' -f4; }

case "${1:-}" in
source)
  step "rpms: mysql $MYSQL_VERS, mysql-shell $MYSQLSH_VER, mysqld-exporter $MYSQLD_EXPORTER_VER"
  build_mysql_rpms
  build_dba_rpms 0.1.1

  step "controller with the MySQL metadata DB, agent db1"
  CTRL_HOST=dbatest CTRL_CNF=$'[client]\nuser=dba_controller\npassword=metadb-pw\nhost=metadb\nport=3306' \
    CTRL_EXTRA="$S3" CTRL_ENV="$S3ENV" setup_controller
  AGENT_EXTRA="$S3" AGENT_ENV="$S3ENV" setup_agent 0.1.1 db1

  step "db1: MySQL with data and a backup"
  as_alice "dbactl job create --host db1 --type install --params '{\"engine\":\"mysql\",\"repo\":\"mysql84\",\"version\":\"8.4.13\"}' --wait" > /tmp/job.out; job_ok
  q "CREATE DATABASE app; CREATE TABLE app.t (id INT PRIMARY KEY, v VARCHAR(40))"
  q "SET SESSION cte_max_recursion_depth = 20000; INSERT INTO app.t WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 20000) SELECT i, SHA1(i) FROM n"
  q "CREATE DATABASE shop; CREATE TABLE shop.orders (id INT PRIMARY KEY, total DECIMAL(10,2)); INSERT INTO shop.orders VALUES (1, 9.5), (2, 20)"
  id=$(backup_now); [ -n "$id" ]; echo "backup $id"

  step "token for db2"
  as_alice "dbactl agent token --host db2 --env stg" | sed -n '/^controller_url/,/^bootstrap_token/p' > /tmp/db2-id.yaml
  grep -q 'https://dbatest:8443' /tmp/db2-id.yaml ;;

db2)
  step "db2: agent from db1's repository (served here on loopback) and token"
  nohup python3 -m http.server 8080 -b 127.0.0.1 -d /srv/repo >/var/log/repo-http.log 2>&1 &
  for _ in $(seq 50); do curl -sf -o /dev/null http://127.0.0.1:8080/keys/RPM-GPG-KEY-DBA && break; sleep 0.2; done
  curl -sf -o /etc/yum.repos.d/dba-agent0.repo http://127.0.0.1:8080/repos/dba-agent0.repo
  dnf -y -q install "dba-agent-2:0.1.1-1.DBA"
  { cat /tmp/db2-id.yaml; printf 'state_dir: /var/lib/dba-agent\nrepo_base_url: http://127.0.0.1:8080\ninventory_interval: 10s\n%s\n' "$S3"; } > /etc/dba-agent/agent.yaml
  mkdir -p /etc/systemd/system/dba-agent.service.d
  { echo "[Service]"; for kv in $S3ENV; do echo "Environment=$kv"; done; } > /etc/systemd/system/dba-agent.service.d/test-env.conf
  systemctl daemon-reload
  systemctl start dba-agent
  for _ in $(seq 100); do [ -s /var/lib/dba-agent/agent.crt ] && break; sleep 0.2; done
  ls /var/lib/dba-agent ;;

restoretest)
  step "db2 enrolled; MySQL on the test server"
  wait_for "db2 online" "as_alice 'dbactl agent list' | grep -q '^db2 .* online '"
  as_alice "dbactl job create --host db2 --type install --params '{\"engine\":\"mysql\",\"repo\":\"mysql84\",\"version\":\"8.4.13\"}' --wait" > /tmp/job.out; job_ok
  id=$(as_alice "dbactl backup list --host db1 --status ok" | awk 'NR==2{print $1}')

  step "restore_test needs a source and refuses the source itself"
  ! as_alice "dbactl restore test --host db2 --engine mysql --source-env dev --wait" 2>/dev/null
  as_alice "dbactl restore test --host db1 --source db1 --engine mysql --wait" 2>&1 | tee /tmp/rt.out || true
  grep -q 'must not be the source' /tmp/rt.out
  as_alice "dbactl restore test --host db2 --source db1 --engine mysql --wait" 2>&1 | tee /tmp/rt.out || true
  grep -q 'no successful consistent mysql backup of db1 (stg)' /tmp/rt.out   # the source env defaults to the test server's

  step "first restore_test (new-host): the newest backup of db1 (dev) onto db2 (stg) through the controller, timed"
  as_alice "dbactl restore test --host db2 --source db1 --source-env dev --engine mysql --wait" | tee /tmp/rt.out
  grep -q "^restored $id of db1 onto db2 in " /tmp/rt.out
  grep -q '^RTO target 4h0m0s: within' /tmp/rt.out
  as_alice "dbactl backup get $id" | grep -q '"verified_at"'
  as_alice "dbactl backup list --host db1"
  curl -sf http://db2:9900/metrics | grep -E '^dba_restore_(duration|rto_target|last_success_timestamp)_seconds\{engine="mysql",source="db1"\}' | tee /tmp/m.out
  [ "$(wc -l < /tmp/m.out)" = 3 ]

  step "second restore_test (in-place over the first): the newer backup"
  q "INSERT INTO app.t VALUES (20001,'x'),(20002,'y'),(20003,'z'),(20004,'w'),(20005,'v')"
  id2=$(backup_now); [ -n "$id2" ] && [ "$id2" != "$id" ]
  as_alice "dbactl restore test --host db2 --source db1 --source-env dev --engine mysql --wait --json" | tee /tmp/rt.json
  grep -q "\"backup_id\": \"$id2\"" /tmp/rt.json
  grep -q '"mode": "in-place"' /tmp/rt.json
  grep -q '"rto_exceeded": false' /tmp/rt.json
  ! grep -q '"old_datadir"' /tmp/rt.json   # removed: nobody needs the previous test copy

  step "weekly restore_test schedule (fires once here)"
  at=$(date -u -d '+5 seconds' +%Y-%m-%dT%H:%M:%SZ)
  as_alice "dbactl schedule create rt-weekly --type restore_test --env stg --host db2 --params '{\"engine\":\"mysql\",\"source_host\":\"db1\",\"source_env\":\"dev\"}' --at $at"
  for _ in $(seq 240); do
    [ "$(as_alice 'dbactl job list --host db2' | grep restore_test | grep -c SUCCEEDED)" -ge 3 ] && break; sleep 1
  done
  as_alice "dbactl job list --host db2" | grep restore_test
  [ "$(as_alice 'dbactl job list --host db2' | grep restore_test | grep -c SUCCEEDED)" -ge 3 ] 

  step "each cross-env restore_test read db1's backups through the controller (audited once per job)"
  mysql --defaults-extra-file=/etc/dba-controller/secrets/mysql.cnf -N dba_controller \
    -e "SELECT actor, env, JSON_UNQUOTE(params->'$.prefix') FROM audit_log WHERE action='source.grant'" | tee /tmp/grant.out
  [ "$(grep -c '^agent:db2	stg	backups/dev/db1/mysql/$' /tmp/grant.out)" -ge 3 ] ;;

db2-check)
  step "db2: the restored data, nothing left aside, the restore_test state"
  [ "$(q 'SELECT COUNT(*) FROM app.t')" = 20005 ]
  [ "$(q 'SELECT SUM(total) FROM shop.orders')" = 29.50 ]
  if ls -d /data/mysql/*.before-restore-* 2>/dev/null; then echo "replaced data left on the test server"; exit 1; fi
  cat /var/lib/dba-agent/restore-test-mysql.json; echo
  grep -q '"source_host":"db1"' /var/lib/dba-agent/restore-test-mysql.json ;;

failure)
  step "a job cut off by an agent restart is reported failed"
  as_alice "dbactl job create --host db1 --type noop --params '{\"sleep\":\"120s\"}'" > /tmp/jid
  jid=$(awk '/^created /{print $2}' /tmp/jid); [ -n "$jid" ]
  wait_for "noop running" "as_alice 'dbactl job get $jid' | grep -q '^state: *RUNNING'"
  systemctl restart dba-agent
  wait_for "noop failed" "as_alice 'dbactl job get $jid' | grep -q '^state: *FAILED'"
  as_alice "dbactl job get $jid" | grep 'agent restarted while the job was in'

  step "the agent fetches a 2-minute policy"
  as_alice "dbactl backup policy set --env dev --host db1 --cron '*/2 * * * *' --keep-daily 7"
  for _ in $(seq 90); do grep -q '\*/2' /var/lib/dba-agent/backup-policy-mysql.json 2>/dev/null && break; sleep 1; done
  grep '\*/2' /var/lib/dba-agent/backup-policy-mysql.json

  step "controller down: the agent's own schedule still backs up and binlogs still ship (D5)"
  before=$(last_backup)
  systemctl stop dba-controller
  wait_for "agent notices" "curl -sf localhost:9900/metrics | grep -q '^dba_agent_controller_connected 0'"
  cur=$(q "SHOW BINARY LOG STATUS" | awk '{print $1}')
  q "INSERT INTO app.t VALUES (30001,'while the controller is down')"
  q "FLUSH BINARY LOGS"
  uuid=$(q "SELECT @@server_uuid")
  obj="http://minio:8888/buckets/dba-backups/backups/dev/db1/mysql/binlog/$uuid/$cur"
  for _ in $(seq 90); do curl -sf -o /tmp/shipped "$obj" && cmp -s /tmp/shipped "/data/mysql/binlog/$cur" && break; sleep 1; done
  cmp /tmp/shipped "/data/mysql/binlog/$cur"
  for _ in $(seq 200); do [ "$(last_backup)" != "$before" ] && break; sleep 1; done
  during=$(last_backup); [ "$during" != "$before" ]
  echo "scheduled backup $during while the controller was down"
  systemctl is-active dba-controller && exit 1 || true

  step "controller back: the outbox delivers the record"
  systemctl start dba-controller
  for _ in $(seq 50); do [ -S /run/dba-controller/api.sock ] && break; sleep 0.2; done
  for _ in $(seq 150); do as_alice "dbactl backup list --host db1" | grep -q "^$during .* ok " && break; sleep 1; done
  as_alice "dbactl backup list --host db1" | grep "^$during .* ok "
  wait_for "agent reconnected" "curl -sf localhost:9900/metrics | grep -q '^dba_agent_controller_connected 1'"
  as_alice "dbactl backup policy set --env dev --host db1 --disabled --keep-daily 7" ;;

keys)
  PASS='drill-passphrase-2026-12'
  step "key backup (dbactl vault export)"
  echo "$PASS" | as_alice "dbactl vault export --out /home/alice/keys.age"
  cp /home/alice/keys.age /root/keys.age
  ca_before=$(sha256sum /var/lib/dba-controller/ca.crt | cut -d' ' -f1)
  pw_before=$(as_alice "dbactl secret get db1 mysql.dba_agent")

  step "the controller host is lost: master key, CA and metadata DB credentials are gone"
  systemctl stop dba-controller
  mkdir -p /root/lost
  mv /etc/dba-controller/keys /var/lib/dba-controller /root/lost/
  mv /etc/dba-controller/secrets/mysql.cnf /root/lost/
  install -d -m 0700 -o dba-controller -g dba-controller /etc/dba-controller/keys /var/lib/dba-controller  # as the rpm creates them
  start=$(date +%s)

  step "started before the restore, it stops without creating a new CA"
  systemctl start dba-controller || true
  sleep 3
  journalctl -u dba-controller -n 5 --no-pager | grep -E 'mysql.cnf|no such file'
  [ ! -e /var/lib/dba-controller/ca.crt ]
  systemctl stop dba-controller

  step "a wrong passphrase opens nothing"
  ! echo 'not-the-passphrase-at-all' | dba-controller -restore-keys /root/keys.age 2>/tmp/err
  grep -q 'decrypting key backup' /tmp/err

  step "restore the key backup (dba-controller -restore-keys)"
  echo "$PASS" | dba-controller -restore-keys /root/keys.age
  stat -c '%a %U %n' /etc/dba-controller/keys/master.key /var/lib/dba-controller/ca.key /etc/dba-controller/secrets/mysql.cnf | tee /tmp/own
  grep -q '^400 dba-controller /etc/dba-controller/keys/master.key' /tmp/own
  grep -q '^600 dba-controller /etc/dba-controller/secrets/mysql.cnf' /tmp/own
  [ "$(grep -c ' dba-controller ' /tmp/own)" = 3 ]

  step "only the master key missing: the controller refuses and keeps the CA"
  mv /etc/dba-controller/keys/master.key /root/lost/master.key.drill
  systemctl start dba-controller || true
  sleep 3
  journalctl -u dba-controller -n 5 --no-pager | grep 'restore it from the key backup'
  systemctl stop dba-controller
  [ "$(sha256sum /var/lib/dba-controller/ca.crt | cut -d' ' -f1)" = "$ca_before" ]
  echo "$PASS" | dba-controller -restore-keys /root/keys.age -force

  step "the rebuilt controller: same CA, agents reconnect, escrow opens, jobs run"
  systemctl reset-failed dba-controller || true
  systemctl start dba-controller
  for _ in $(seq 50); do [ -S /run/dba-controller/api.sock ] && break; sleep 0.2; done
  [ "$(sha256sum /var/lib/dba-controller/ca.crt | cut -d' ' -f1)" = "$ca_before" ]
  [ "$(as_alice "dbactl secret get db1 mysql.dba_agent")" = "$pw_before" ]
  wait_for "db1 and db2 online" "[ \"\$(as_alice 'dbactl agent list' | grep -cE '^db[12] .* online ')\" = 2 ]"
  as_alice "dbactl agent list"
  as_alice "dbactl job create --host db2 --type noop --wait" > /tmp/job.out; job_ok
  echo "rebuilt in $(( $(date +%s) - start ))s (including the refused starts)"
  as_alice "dbactl backup list --host db1" | head -3
  echo; echo "ops: OK" ;;

*) sed -n '2,11p' "$0"; exit 1 ;;
esac

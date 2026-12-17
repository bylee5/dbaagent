#!/usr/bin/env bash
# mysql.sh : run.sh mysql 이 컨테이너 안에서 실행. rpmbuilder spec 으로 만든 실제 MySQL 8.4 rpm 으로
# install(계정·escrow·mysqld_exporter, 도구는 따로 tool_install) 과 update(8.4.13 → 8.4.13.1) 를 확인한다.
set -euo pipefail
. /usr/local/bin/lib.sh
SECRETS=/etc/dba-agent/secrets/mysql.cnf
q() { mysql --defaults-extra-file=$SECRETS -N -e "$1"; }

step "rpms: mysql $MYSQL_VERS, mysql-shell $MYSQLSH_VER, mysqld-exporter $MYSQLD_EXPORTER_VER"
build_mysql_rpms
build_dba_rpms 1.0.1

step "controller and agent"
CTRL_EXTRA='backup: {bucket: dba-backups, region: us-east-1, endpoint: "http://minio:9000"}' CTRL_ENV="AWS_ACCESS_KEY_ID=dbatest AWS_SECRET_ACCESS_KEY=dbatest-secret" setup_controller
AGENT_EXTRA=$'backup: {bucket: dba-backups, region: us-east-1, endpoint: "http://minio:9000"}\nconfig_every: 10s' AGENT_ENV="AWS_ACCESS_KEY_ID=dbatest AWS_SECRET_ACCESS_KEY=dbatest-secret"   setup_agent 1.0.1 db1

step "backup tool check (D15): the mysql * rule needs mysql-shell >= server"
as_alice "dbactl pkg versions --host db1 --repo mysql84"

step "conf backup on (docs/conf-backup-redesign.md 5): new servers start off"
as_alice "dbactl conf policy show db1" | grep -E ' no '
as_alice "dbactl conf policy set db1 --on"
for _ in $(seq 90); do journalctl -u dba-agent --no-pager | grep -q '"msg":"conf policy".*"enabled":true' && break; sleep 1; done
journalctl -u dba-agent --no-pager | grep -q '"msg":"conf policy".*"enabled":true'

step "install mysql 8.4.13"
as_alice "dbactl job create --host db1 --type install --params '{\"engine\":\"mysql\",\"repo\":\"mysql84\",\"version\":\"8.4.13\"}' --wait" | tee /tmp/job.out | grep -E '^(state|result|message)|progress' || true
grep -q '^state: *SUCCEEDED' /tmp/job.out || { journalctl -u dba-agent -n 40 --no-pager; tail -30 /data/mysql/logs/error.log; exit 1; }

step "accounts and files"
stat -c '%a %U %n' $SECRETS | grep '^600 root'
grep -q '^user=dba_agent' $SECRETS
q "SELECT VERSION(), @@log_bin, @@gtid_mode, @@log_bin_basename"
[ "$(q 'SELECT @@log_bin')" = 1 ]
q "SELECT CONCAT(user,'@',host) FROM mysql.user WHERE user IN ('root','dba_agent','exporter') ORDER BY 1"
# root is not usable with any local file
! grep -rq root /etc/dba-agent/secrets/
as_alice "dbactl secret list --host db1" | grep -E 'mysql\.(root|dba_agent|exporter)'
stat -c '%a %U:%G %n' /etc/mysqld-exporter/my.cnf | grep '^640 root:mysqld_exporter'
curl -sf localhost:9104/metrics > /tmp/x.metrics; grep '^mysql_up 1' /tmp/x.metrics

step "the engine install leaves the tools alone: a backup says so, tool_install adds mysql-shell"
! rpm -q mysql-shell
as_alice "dbactl backup run --host db1 --note 'no tool yet' --wait" 2>&1 | tee /tmp/job.out || true
grep -q 'backup tool mysql-shell is not installed' /tmp/job.out
as_alice "dbactl job create --host db1 --type tool_install --params '{\"tool\":\"mysql-shell\"}' --wait" | tee /tmp/job.out | grep -E '^(state|message)'
grep -q '^state: *SUCCEEDED' /tmp/job.out
mysqlsh --version
wait_for "inventory with mysql" "as_alice 'dbactl agent get db1' | grep -qE '^mysql .*8.4.13-1.DBA .*running +yes +yes'"
as_alice "dbactl agent get db1" | sed -n '/^ENGINE/,$p'

step "a second install is refused"
as_alice "dbactl job create --host db1 --type install --params '{\"engine\":\"mysql\",\"repo\":\"mysql84\"}' --wait" 2>&1 | grep -E '^(state|message)' | tee /tmp/job.out || true
grep -q 'already installed and managed' /tmp/job.out

step "data survives the update"
q "CREATE DATABASE app; CREATE TABLE app.t (id INT PRIMARY KEY, v VARCHAR(10)); INSERT INTO app.t VALUES (1,'a'),(2,'b')"

step "update to the latest 8.4 (8.4.13.1)"
as_alice "dbactl job create --host db1 --type update --params '{\"engine\":\"mysql\"}' --wait" | tee /tmp/job.out | grep -E '^(state|result|message)'
grep -q '^state: *SUCCEEDED' /tmp/job.out || { journalctl -u dba-agent -n 40 --no-pager; tail -30 /data/mysql/logs/error.log; exit 1; }
rpm -q mysql | grep 8.4.13.1
[ "$(q 'SELECT COUNT(*) FROM app.t')" = 2 ]
wait_for "inventory with 8.4.13.1" "as_alice 'dbactl agent get db1' | grep -q '8.4.13.1-1.DBA'"

step "a downgrade needs allow_downgrade"
as_alice "dbactl job create --host db1 --type update --params '{\"engine\":\"mysql\",\"version\":\"8.4.13\"}' --wait" 2>&1 | grep -E '^(state|message)' | tee /tmp/job.out || true
grep -q 'allow_downgrade' /tmp/job.out

step "config history (DESIGN 8.2): the install job wrote my.cnf, a manual edit is reported by hand"
hist() { as_alice "dbactl conf history --host db1 --engine mysql"; }
wait_for "first copy of my.cnf" "hist | grep -qE ' initial +j-'"
hist
prev=$(hist | tail -1 | awk '{print $1}')
printf '\n[mysqld]\nmax_connections = 321\n[mysqldump]\npassword = e2e-secret\n' >> /etc/mysql/my.cnf
wait_for "manual change" "hist | tail -1 | grep -qE ' modified +hand '"
# current.json is overwritten in place: the lab's S3 (SeaweedFS) has served the old one for a moment
wait_for "current.json of the change" "as_alice 'dbactl conf show --host db1 --engine mysql' | grep -q '^max_connections = 321$'"
hist
as_alice "dbactl conf diff --host db1 --engine mysql $prev" | tee /tmp/diff.out
grep -qE '^[+~] \[mysqld\] max_connections = (.* → )?321$' /tmp/diff.out
grep -q '^+ \[mysqldump\] password = \*\*\*$' /tmp/diff.out
as_alice "dbactl conf diff --host db1 --engine mysql $prev --unified" | grep -q '^+max_connections = 321$'
as_alice "dbactl conf show --host db1 --engine mysql" > /tmp/show.out
grep -q '^password = \*\*\*$' /tmp/show.out
if grep -q e2e-secret /tmp/show.out; then echo "secret in the copy"; exit 1; fi
curl -sf localhost:9900/metrics | grep -E '^dba_config_last_(check|change)_timestamp_seconds\{engine="mysql"\} '

step "manual conf backup: a conf_backup job copies my.cnf into a set kept until deleted"
as_alice "dbactl conf backup run db1 --note 'e2e before tuning'" | tee /tmp/cb.out
cb=$(awk '/^conf backup /{print $3}' /tmp/cb.out); cbjob=$(awk '/^conf backup /{print $7}' /tmp/cb.out)
as_alice "dbactl job wait $cbjob" | grep -q 'SUCCEEDED'
wait_for "manual copy recorded" "as_alice 'dbactl conf backup show $cb' | grep -q '/etc/mysql/my.cnf'"
as_alice "dbactl conf history --host db1 --engine mysql" | grep -q "manual $cb"
as_alice "dbactl conf backup delete $cb"
if as_alice "dbactl conf backup list --host db1" | grep -q "$cb"; then echo "deleted conf backup still listed"; exit 1; fi

step "conf files of the installed packages (conf-backup-redesign 2단계): the exporter's my.cnf is kept masked"
wait_for "exporter my.cnf copied" "as_alice 'dbactl conf files --host db1' | grep -q '/etc/mysqld-exporter/my.cnf'"
as_alice "dbactl conf files --host db1" | tee /tmp/files.out
grep -q 'mysqld-exporter' /tmp/files.out
as_alice "dbactl conf show --host db1 --path /etc/mysqld-exporter/my.cnf" > /tmp/xshow.out
grep -Eq '^password *= *\*\*\*' /tmp/xshow.out
if grep -Eq '^password *= *[^* ]' /tmp/xshow.out; then echo "exporter password in the copy"; exit 1; fi

step "PITR on (backup-redesign 7): binlog shipping is off until the server's settings turn it on"
as_alice "dbactl backup policy set --env dev --host db1 --disabled --pitr"
for _ in $(seq 90); do grep -q '"pitr":true' /var/lib/dba-agent/backup-policy-mysql.json 2>/dev/null && break; sleep 1; done
grep -q '"pitr":true' /var/lib/dba-agent/backup-policy-mysql.json   # the agent fetches the settings every minute

step "backup (mysqlsh → S3, manifest last)"
q "INSERT INTO app.t VALUES (3,'c')"
q "CREATE USER 'app'@'%' IDENTIFIED BY 'app-pw-1'; GRANT SELECT ON app.* TO 'app'@'%'"
as_alice "dbactl backup run --host db1 --note lab --wait" | tee /tmp/backup.out
id=$(awk '/^backup /{sub(":", "", $2); print $2}' /tmp/backup.out)
[ -n "$id" ]
wait_for "backup record" "as_alice 'dbactl backup list --host db1' | grep -q \"^$id .* ok \""
as_alice "dbactl backup list --host db1"
as_alice "dbactl backup get $id" > /tmp/b.json
grep -q '"gtid_executed": "[0-9a-f-]*:1-' /tmp/b.json
grep -q '"binlog_file": "mysql-bin.0000' /tmp/b.json
grep -q '"consistent": true' /tmp/b.json
grep -q '"config_key": "backups/dev/db1/mysql/config/my.cnf/history/' /tmp/b.json   # the my.cnf it was taken with
[ "$(as_alice "dbactl conf show --host db1 --engine mysql --backup $id" | head -1)" = "$(as_alice "dbactl conf show --host db1 --engine mysql" | head -1)" ]

step "an inconsistent dump is allowed in dev and recorded as such"
as_alice "dbactl backup run --host db1 --note lab --inconsistent --threads 2 --wait"

step "binlog shipping: a rotated file reaches the bucket whole"
q "INSERT INTO app.t VALUES (4,'d')"
cur=$(q "SHOW BINARY LOG STATUS" | awk '{print $1}')
q "FLUSH BINARY LOGS"
uuid=$(q "SELECT @@server_uuid")
# SeaweedFS filer (port 8888) serves the bucket objects by path
obj="http://minio:8888/buckets/dba-backups/backups/dev/db1/mysql/binlog/$uuid/$cur"
for _ in $(seq 90); do curl -sf -o /tmp/shipped "$obj" && cmp -s /tmp/shipped "/data/mysql/binlog/$cur" && break; sleep 1; done
cmp /tmp/shipped "/data/mysql/binlog/$cur"  # the shipper runs every 30s
curl -sf "http://minio:8888/buckets/dba-backups/backups/dev/db1/mysql/binlog/$uuid/?pretty=y" | grep -o "mysql-bin.[0-9]*" | sort -u || true
wait_for "dba_pitr_lag_seconds" "curl -sf http://127.0.0.1:9900/metrics | grep -q '^dba_pitr_lag_seconds{engine=\"mysql\"} '"
curl -sf http://127.0.0.1:9900/metrics | grep '^dba_pitr_lag_seconds{engine="mysql"} '

step "PITR target: rows 4 and 5 before it, row 6 after"
q "INSERT INTO app.t VALUES (5,'e')"
sleep 2; until=$(date -u +%Y-%m-%dT%H:%M:%SZ); sleep 2
q "INSERT INTO app.t VALUES (6,'f')"
cur=$(q "SHOW BINARY LOG STATUS" | awk '{print $1}')
q "FLUSH BINARY LOGS"
for _ in $(seq 90); do curl -sf -o /tmp/shipped "http://minio:8888/buckets/dba-backups/backups/dev/db1/mysql/binlog/$uuid/$cur" && cmp -s /tmp/shipped "/data/mysql/binlog/$cur" && break; sleep 1; done
cmp /tmp/shipped "/data/mysql/binlog/$cur"

step "new-host is refused on a server with application schemas"
as_alice "dbactl restore run --host db1 --backup $id --mode new-host --wait" 2>&1 | tee /tmp/r.out || true
grep -q 'use in-place' /tmp/r.out

step "in-place needs --confirm"
as_alice "dbactl restore run --host db1 --backup $id --mode in-place --until $until" 2>&1 | tee /tmp/r.out || true
grep -q 'requires --confirm db1' /tmp/r.out

step "in-place restore of $id, PITR until $until"
as_alice "dbactl restore run --host db1 --backup $id --mode in-place --until $until --confirm db1 --wait" 2>&1 | tee /tmp/r.out || true
grep -q '^restored ' /tmp/r.out || { journalctl -u dba-agent -n 40 --no-pager; tail -30 /data/mysql/logs/error.log; exit 1; }
[ "$(q 'SELECT GROUP_CONCAT(id ORDER BY id) FROM app.t')" = "1,2,3,4,5" ]
[ "$(q "SELECT COUNT(*) FROM mysql.user WHERE user='app'")" = 1 ]
ls -d /data/mysql/data.before-restore-* /data/mysql/binlog.before-restore-*
[ "$(q 'SELECT @@server_uuid')" != "$uuid" ]   # a new server: its binlogs ship under a new prefix
curl -sf localhost:9104/metrics | grep '^mysql_up 1'

step "partial: one table back from the backup"
q "DROP TABLE app.t"
as_alice "dbactl restore run --host db1 --backup $id --mode partial --include app.t --wait"
[ "$(q 'SELECT GROUP_CONCAT(id ORDER BY id) FROM app.t')" = "1,2,3" ]

step "backup policy: per server (no env default), the agent fetches it"
as_alice "dbactl backup policy show db1"
as_alice "dbactl backup policy set --env dev --host db1 --cron '*/2 * * * *' --keep-daily 1 --keep-weekly 0 --keep-monthly 0 --pitr"
as_alice "dbactl backup policy list --env dev"
for _ in $(seq 90); do grep -q '\*/2' /var/lib/dba-agent/backup-policy-mysql.json 2>/dev/null && break; sleep 1; done
grep '\*/2' /var/lib/dba-agent/backup-policy-mysql.json   # the agent fetches the policy every minute

step "the agent's own schedule takes backups (D5): two, so retention has one to delete"
sched() { as_alice "dbactl backup list --host db1 --status ok" | awk '$5=="auto"' | wc -l; }
for _ in $(seq 480); do [ "$(sched)" -ge 2 ] && break; sleep 1; done
[ "$(sched)" -ge 2 ]
as_alice "dbactl backup list --host db1" | grep ' auto '
curl -sf localhost:9900/metrics | grep -E '^dba_backup_(last_success_timestamp_seconds|bytes|duration_seconds)'
as_alice "dbactl backup policy set --env dev --host db1 --disabled --pitr --keep-daily 1 --keep-weekly 0 --keep-monthly 0"

step "retention: keep-daily 1 keeps only the newest automatic backup; manual backups stay"
as_alice "dbactl backup retention" | tee /tmp/ret.out
grep -qE '^deleted [1-9][0-9]* backup' /tmp/ret.out
[ "$(sched)" = 1 ]
as_alice "dbactl backup list --host db1"
curl -sf -o /dev/null "http://minio:8888/buckets/dba-backups/backups/dev/db1/mysql/full/$id/manifest.json"   # manual: no retention

step "a manual backup is deleted by hand"
as_alice "dbactl backup delete $id"
if curl -sf -o /dev/null "http://minio:8888/buckets/dba-backups/backups/dev/db1/mysql/full/$id/manifest.json"; then echo "manifest of $id still there"; exit 1; fi

echo; echo "mysql: OK"

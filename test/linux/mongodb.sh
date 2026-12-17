#!/usr/bin/env bash
# mongodb.sh : run.sh mongodb 이 컨테이너 안에서 실행. rpmbuilder spec 으로 만든 실제 MongoDB 8.3 rpm 으로
# install(rs0·keyFile·계정·escrow·mongodb_exporter; mongosh·mongodb-tools 는 따로 tool_install), update(8.3.16 → 8.3.17),
# mongodump 백업을 확인한다.
set -euo pipefail
. /usr/local/bin/lib.sh
SECRETS=/etc/dba-agent/secrets/mongodb.conf
FILER=http://minio:8888/buckets/dba-backups
msh() { mongosh --quiet -u dba_admin -p "$(awk -F= '/^password=/{print $2; exit}' $SECRETS)" --authenticationDatabase admin "$@"; }
job() { # job <json params> <type> : 결과를 /tmp/job.out 에 남기고 SUCCEEDED 가 아니면 실패
  as_alice "dbactl job create --host db1 --type $2 --params '$1' --wait" 2>&1 | tee /tmp/job.out | grep -E '^(state|result|message)|progress' || true
  grep -q '^state: *SUCCEEDED' /tmp/job.out || { journalctl -u dba-agent -n 40 --no-pager; tail -20 /data/mongodb/logs/mongod.log; exit 1; }
}

step "rpms: mongodb $MONGO_VERS, mongodb-tools $MONGO_TOOLS_VER, mongosh $MONGOSH_VER, mongodb-exporter $MONGODB_EXPORTER_VER"
build_mongo_rpms
build_dba_rpms 1.0.1

step "controller and agent"
CTRL_EXTRA='backup: {bucket: dba-backups, region: us-east-1, endpoint: "http://minio:9000"}' CTRL_ENV="AWS_ACCESS_KEY_ID=dbatest AWS_SECRET_ACCESS_KEY=dbatest-secret" setup_controller
AGENT_EXTRA='backup: {bucket: dba-backups, region: us-east-1, endpoint: "http://minio:9000"}
oplog_every: 15s
config_every: 10s' AGENT_ENV="AWS_ACCESS_KEY_ID=dbatest AWS_SECRET_ACCESS_KEY=dbatest-secret"   setup_agent 1.0.1 db1

as_alice "dbactl pkg versions --host db1 --repo mongodb83"

step "conf backup on (docs/conf-backup-redesign.md 5): new servers start off"
as_alice "dbactl conf policy show db1" | grep -E ' no '
as_alice "dbactl conf policy set db1 --on"
for _ in $(seq 90); do journalctl -u dba-agent --no-pager | grep -q '"msg":"conf policy".*"enabled":true' && break; sleep 1; done
journalctl -u dba-agent --no-pager | grep -q '"msg":"conf policy".*"enabled":true'

step "install mongodb 8.3.16"
job '{"engine":"mongodb","repo":"mongodb83","version":"8.3.16","settings":{"replication.oplogSizeMB":"990"}}' install

step "the engine install leaves the tools alone; tool_install adds them"
! rpm -q mongosh mongodb-tools
# the rule for 8.3 (D15): later updates keep mongodb-tools new enough
as_alice "dbactl compat set mongodb 8.3 --tool-repo mongodb-tools100 --tool mongodb-tools --min-tool 100.20.0 --note 'tools 100.20 supports 8.3'"
job '{"tool":"mongodb-tools"}' tool_install
job '{"tool":"mongosh"}' tool_install

step "replica set, accounts and files"
stat -c '%a %U %n' $SECRETS | grep '^600 root'
grep -q '^user=dba_admin' $SECRETS && grep -q '^user=dba_backup' $SECRETS
stat -c '%a %U:%G' /etc/mongodb/keyfile | grep '^400 mongodb:mongodb'
grep -q 'oplogSizeMB: 990' /etc/mongodb/mongod.conf
grep 'bindIp' /etc/mongodb/mongod.conf
msh --eval 'const s = rs.status(); s.set + " " + s.members[0].stateStr + " " + s.members[0].name' | tee /tmp/rs.out
grep -q "^rs0 PRIMARY $(uname -n):27017$" /tmp/rs.out
[ "$(msh --eval 'db.version()')" = 8.3.16 ]
msh admin --eval 'db.getUsers().users.map(u => u.user).sort().join(",")' | grep -x 'dba_admin,dba_backup,dba_exporter'
# no credentials: the localhost exception is gone once dba_admin exists
if mongosh --quiet --eval 'db.adminCommand({listDatabases: 1}).ok' >/dev/null 2>&1; then echo "unauthenticated access works"; exit 1; fi
as_alice "dbactl secret list --host db1" | tee /tmp/sec.out
for s in mongodb.keyfile mongodb.dba_admin mongodb.dba_backup mongodb.dba_exporter; do grep -q "$s" /tmp/sec.out; done
[ "$(as_alice 'dbactl secret get db1 mongodb.keyfile' | tr -d '\n')" = "$(tr -d '\n' < /etc/mongodb/keyfile)" ]
stat -c '%a %U:%G' /etc/mongodb-exporter/mongodb-exporter.env | grep '^640 root:mongodb_exporter'
curl -sf localhost:9216/metrics | grep -E '^mongodb_up(\{.*\})? 1$'

command -v mongosh mongodump mongorestore
wait_for "inventory with mongodb" "as_alice 'dbactl agent get db1' | grep -qE '^mongodb .*8.3.16-1.DBA .*running +yes +yes'"
as_alice "dbactl agent get db1" | sed -n '/^ENGINE/,$p'

step "a second install is refused"
as_alice "dbactl job create --host db1 --type install --params '{\"engine\":\"mongodb\",\"repo\":\"mongodb83\"}' --wait" 2>&1 | grep -E '^(state|message)' | tee /tmp/job.out || true
grep -q 'already installed and managed' /tmp/job.out

step "data survives the update"
msh app --eval 'db.t.insertMany([{_id: 1, v: "a"}, {_id: 2, v: "b"}]); db.t.countDocuments()' | grep -x 2

step "update to the latest 8.3 (8.3.17)"
job '{"engine":"mongodb"}' update
rpm -q mongodb | grep 8.3.17
[ "$(msh --eval 'db.version()')" = 8.3.17 ]
[ "$(msh app --eval 'db.t.countDocuments()')" = 2 ]
wait_for "inventory with 8.3.17" "as_alice 'dbactl agent get db1' | grep -q '8.3.17-1.DBA'"

step "a downgrade needs allow_downgrade"
as_alice "dbactl job create --host db1 --type update --params '{\"engine\":\"mongodb\",\"version\":\"8.3.16\"}' --wait" 2>&1 | grep -E '^(state|message)' | tee /tmp/job.out || true
grep -q 'allow_downgrade' /tmp/job.out

step "config history: the first copy of mongod.conf is the install job's (DESIGN 8.2)"
wait_for "first copy of mongod.conf" "as_alice 'dbactl conf history --host db1 --engine mongodb' | grep -qE ' initial +j-'"
as_alice "dbactl conf history --host db1 --engine mongodb"
as_alice "dbactl conf show --host db1 --engine mongodb" | grep -q 'replSetName: rs0'

step "PITR on (backup-redesign 7): oplog shipping is off until the server's settings turn it on"
as_alice "dbactl backup policy set --env dev --host db1 --engine mongodb --disabled --pitr"
for _ in $(seq 90); do grep -q '"pitr":true' /var/lib/dba-agent/backup-policy-mongodb.json 2>/dev/null && break; sleep 1; done
grep -q '"pitr":true' /var/lib/dba-agent/backup-policy-mongodb.json   # the agent fetches the settings every minute

step "backup (mongodump --archive --gzip --oplog → S3 parts, manifest last)"
msh app --eval 'db.t.insertOne({_id: 3, v: "c"})' >/dev/null
msh admin --eval 'db.createUser({user: "app", pwd: "app-pw-1", roles: [{role: "read", db: "app"}]})' >/dev/null
as_alice "dbactl backup run --host db1 --engine mongodb --note lab --wait" | tee /tmp/backup.out
id=$(awk '/^backup /{sub(":", "", $2); print $2}' /tmp/backup.out)
[ -n "$id" ]
wait_for "backup record" "as_alice 'dbactl backup list --host db1' | grep -q \"^$id .* mongodb .* ok \""
as_alice "dbactl backup list --host db1"
as_alice "dbactl backup get $id" > /tmp/b.json
grep -q '"oplog_ts": "[0-9]*\.[0-9]*"' /tmp/b.json
grep -q '"replica_set_id": "[0-9a-f]\{24\}"' /tmp/b.json
grep -q '"key": "backups/dev/db1/mongodb/full/'"$id"'/data/part-000000.archive.gz"' /tmp/b.json
sum=$(grep -o '"sha256": "[0-9a-f]*"' /tmp/b.json | head -1 | cut -d'"' -f4)
curl -sf -o /tmp/part0 "$FILER/backups/dev/db1/mongodb/full/$id/data/part-000000.archive.gz"
[ "$(sha256sum < /tmp/part0 | cut -d' ' -f1)" = "$sum" ]
curl -sf -o /dev/null "$FILER/backups/dev/db1/mongodb/full/$id/manifest.json"
grep -q '"config_key": "backups/dev/db1/mongodb/config/mongod.conf/history/' /tmp/b.json
curl -sf localhost:9900/metrics | grep '^dba_backup_last_success_timestamp_seconds{engine="mongodb"}'

step "oplog shipping: contiguous chunks under oplog/<replicaSetId>/"
rsid=$(grep -o '"replica_set_id": "[0-9a-f]*"' /tmp/b.json | cut -d'"' -f4)
chunks() { curl -sf "$FILER/backups/dev/db1/mongodb/oplog/$1/?limit=10000&pretty=y" | grep -o '[0-9]\{10\}\.[0-9]\{10\}-[0-9]\{10\}\.[0-9]\{10\}\.bson\.gz' | sort -u || true; }
shipped_until() { chunks "$1" | tail -1 | cut -c23-32; }   # seconds of the newest chunk's last entry
wait_shipped() { # wait_shipped <rsid> <epoch seconds>
  for _ in $(seq 120); do [ "$(shipped_until "$1")" -ge "$2" ] 2>/dev/null && return 0; sleep 1; done
  echo "oplog of $1 not shipped up to $2"; chunks "$1"; journalctl -u dba-agent -n 20 --no-pager; return 1
}
msh app --eval 'db.t.insertOne({_id: 4, v: "d"})' >/dev/null
wait_shipped "$rsid" "$(date +%s)"
chunks "$rsid" | tee /tmp/chunks
prev=""; while read -r c; do a=${c%%-*}; l=${c#*-}; l=${l%.bson.gz}; [ -z "$prev" ] || [ "$a" = "$prev" ]; prev=$l; done < /tmp/chunks
wait_for "dba_pitr_lag_seconds{engine=mongodb}" "curl -sf http://127.0.0.1:9900/metrics | grep -q '^dba_pitr_lag_seconds{engine=\"mongodb\"} '"

step "PITR target: _id 4 and 5 before it, 6 after"
msh app --eval 'db.t.insertOne({_id: 5, v: "e"})' >/dev/null
sleep 2; until=$(date -u +%Y-%m-%dT%H:%M:%SZ); sleep 2
msh app --eval 'db.t.insertOne({_id: 6, v: "f"})' >/dev/null
wait_shipped "$rsid" "$(( $(date +%s) + 1 ))"

step "new-host is refused on a server with application databases"
as_alice "dbactl restore run --host db1 --backup $id --mode new-host --wait" 2>&1 | tee /tmp/r.out || true
grep -q 'use in-place' /tmp/r.out

step "in-place needs --confirm"
as_alice "dbactl restore run --host db1 --backup $id --mode in-place --until $until" 2>&1 | tee /tmp/r.out || true
grep -q 'requires --confirm db1' /tmp/r.out

step "in-place restore of $id, PITR until $until"
as_alice "dbactl restore run --host db1 --backup $id --mode in-place --until $until --confirm db1 --wait" 2>&1 | tee /tmp/r.out || true
grep -q '^restored ' /tmp/r.out || { journalctl -u dba-agent -n 40 --no-pager; tail -20 /data/mongodb/logs/mongod.log; exit 1; }
grep -q 'replayed [1-9][0-9]* oplog chunk' /tmp/r.out
[ "$(msh app --eval 'db.t.find().sort({_id: 1}).toArray().map(d => d._id).join(",")')" = "1,2,3,4,5" ]
[ "$(msh admin --eval 'db.getUser("app") ? 1 : 0')" = 1 ]
msh admin --eval 'db.getUsers().users.map(u => u.user).sort().join(",")' | grep -x 'app,dba_admin,dba_backup,dba_exporter'
ls -d /data/mongodb/data.before-restore-*
rsid2=$(msh --eval 'rs.conf().settings.replicaSetId.toHexString()')
[ "$rsid2" != "$rsid" ]   # a new replica set: its oplog ships under a new prefix
msh --eval 'rs.status().members[0].stateStr' | grep -x PRIMARY
curl -sf localhost:9216/metrics | grep -E '^mongodb_up(\{.*\})? 1$'
wait_shipped "$rsid2" "$(date +%s)"

step "partial: one collection back from the backup (replaces it)"
msh app --eval 'db.t.drop(); db.u.insertOne({_id: 1})' >/dev/null
as_alice "dbactl restore run --host db1 --backup $id --mode partial --include app.t --wait"
[ "$(msh app --eval 'db.t.find().sort({_id: 1}).toArray().map(d => d._id).join(",")')" = "1,2,3" ]
[ "$(msh app --eval 'db.u.countDocuments()')" = 1 ]   # other collections are left alone

step "backup policy for mongodb: the agent's own schedule takes backups (D5): two, so retention has one to delete"
as_alice "dbactl backup policy set --env dev --host db1 --engine mongodb --cron '*/2 * * * *' --keep-daily 1 --keep-weekly 0 --keep-monthly 0 --pitr"
for _ in $(seq 90); do grep -q '\*/2' /var/lib/dba-agent/backup-policy-mongodb.json 2>/dev/null && break; sleep 1; done
grep '\*/2' /var/lib/dba-agent/backup-policy-mongodb.json   # the agent fetches the policy every minute
sched() { as_alice "dbactl backup list --host db1 --status ok" | awk '$5=="auto"' | wc -l; }
for _ in $(seq 480); do [ "$(sched)" -ge 2 ] && break; sleep 1; done
[ "$(sched)" -ge 2 ]
as_alice "dbactl backup policy set --env dev --host db1 --engine mongodb --disabled --pitr --keep-daily 1 --keep-weekly 0 --keep-monthly 0"

step "retention: keep-daily 1 keeps the newest automatic backup; manual backups stay; oplog chunks stay binlog_days (1+)"
as_alice "dbactl backup retention" | tee /tmp/ret.out
grep -qE '^deleted [1-9][0-9]* backup' /tmp/ret.out
[ "$(sched)" = 1 ]
curl -sf -o /dev/null "$FILER/backups/dev/db1/mongodb/full/$id/manifest.json"   # manual: no retention
[ -n "$(chunks "$rsid")" ] && [ -n "$(chunks "$rsid2")" ]

echo; echo "mongodb: OK"

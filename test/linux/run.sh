#!/usr/bin/env bash
# =============================================================================
# run.sh : 패키지 관련 통합 테스트를 AL2023 systemd 컨테이너에서 실행 (개발 PC 에서 실행)
#
#   sh test/linux/run.sh pkgmgr       DnfProvider: 서명 저장소, 설치·업데이트·다운그레이드, 계열 충돌
#   sh test/linux/run.sh agentupdate  rpm 으로 설치한 controller·agent 에서 dbactl 로 agent_update
#   sh test/linux/run.sh exporter     rpmbuilder node-exporter1 spec 으로 만든 rpm 을 exporter_install/update
#   sh test/linux/run.sh monitoring   controller http_sd·/metrics 를 실제 Prometheus·Alertmanager·Grafana 로 수집
#   sh test/linux/run.sh mysql        실제 MySQL 8.4 rpm 으로 install·update (공식 tarball 을 bin/linux-test/cache 에 받음)
#   sh test/linux/run.sh mongodb      실제 MongoDB 8.3 rpm 으로 install·update·백업·oplog·복구 (공식 tarball 을 같은 곳에 받음)
#   sh test/linux/run.sh ops          M5: 두 번째 컨테이너(db2)에 restore_test·RTO, controller 중단 중 백업, master key 복구 연습
#                                     (MySQL 메타DB 컨테이너 dbaagent-metadb, MySQL rpm 은 mysql 과 같음)
#
# docker 와 go 가 필요하다. 컨테이너 이름: dbaagent-linux-test (끝나면 지움, KEEP=1 이면 남김)
# =============================================================================
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi
set -euo pipefail
export MSYS_NO_PATHCONV=1
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
DROOT="$(cd "$ROOT" && (pwd -W 2>/dev/null || pwd))"   # path docker understands (Git Bash: D:/...)
NAME=dbaagent-linux-test
IMAGE=dbaagent-linux-test
OUT="$ROOT/bin/linux-test"
mkdir -p "$OUT"

docker build -q -t "$IMAGE" "$DROOT/test/linux" >/dev/null || { docker build -t "$IMAGE" "$DROOT/test/linux"; exit 1; }
NET=dbaagent-mon
MON="dbaagent-mon-prom dbaagent-mon-am dbaagent-mon-grafana dbaagent-minio dbaagent-metadb"
NAME2=dbaagent-linux-test2
cleanup() {
  docker rm -f "$NAME" "$NAME2" $MON >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
cleanup
netargs=()
if [ "${1:-}" = monitoring ] || [ "${1:-}" = mysql ] || [ "${1:-}" = mongodb ] || [ "${1:-}" = ops ]; then
  docker network create "$NET" >/dev/null
  netargs=(--network "$NET" --hostname dbatest --network-alias dbatest)
fi
if [ "${1:-}" = mysql ] || [ "${1:-}" = mongodb ] || [ "${1:-}" = ops ]; then
  # S3 for backups: SeaweedFS (S3 API on :9000) on the same network, bucket dba-backups
  # (agent.yaml backup.endpoint). MinIO no longer publishes public images.
  docker run -d --name dbaagent-minio --network "$NET" --network-alias minio --entrypoint sh     -e 'CFG={"identities":[{"name":"dbatest","credentials":[{"accessKey":"dbatest","secretKey":"dbatest-secret"}],"actions":["Admin","Read","Write","List","Tagging"]}]}'     chrislusf/seaweedfs:latest -c 'mkdir -p /data && printf %s "$CFG" > /s3.json && exec weed server -dir=/data -s3 -s3.port=9000 -s3.config=/s3.json' >/dev/null
  for _ in $(seq 60); do
    docker exec dbaagent-minio sh -c 'echo "s3.bucket.create -name dba-backups" | weed shell -master=localhost:9333 >/dev/null 2>&1; echo s3.bucket.list | weed shell -master=localhost:9333 2>/dev/null' | grep -q dba-backups && break
    sleep 1
  done
fi
docker run -d --name "$NAME" "${netargs[@]}" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
  --tmpfs /run --tmpfs /tmp "$IMAGE" >/dev/null
[ "${KEEP:-0}" = 1 ] || trap cleanup EXIT
for _ in $(seq 50); do docker exec "$NAME" systemctl is-system-running 2>/dev/null | grep -qE 'running|degraded' && break; sleep 0.2; done
if [ "${1:-}" = ops ]; then
  # the controller's metadata DB outlives controller restarts and the rebuild drill
  docker run -d --name dbaagent-metadb --network "$NET" --network-alias metadb -e MYSQL_ROOT_PASSWORD=metadb-root \
    -e MYSQL_DATABASE=dba_controller -e MYSQL_USER=dba_controller -e MYSQL_PASSWORD=metadb-pw mysql:8.4 >/dev/null
  # the test server for restore_test: its own agent and MySQL
  docker run -d --name "$NAME2" --network "$NET" --hostname db2 --network-alias db2 --privileged --cgroupns=host \
    -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run --tmpfs /tmp "$IMAGE" >/dev/null
  for _ in $(seq 50); do docker exec "$NAME2" systemctl is-system-running 2>/dev/null | grep -qE 'running|degraded' && break; sleep 0.2; done
  for _ in $(seq 300); do docker exec dbaagent-metadb mysql -h127.0.0.1 -udba_controller -pmetadb-pw -e 'SELECT 1' dba_controller >/dev/null 2>&1 && break; sleep 1; done
fi

# MySQL 시험 재료 (공식 배포본). 개발 PC 의 bin/linux-test/cache 에 한 번만 받는다.
MYSQL_VERS="8.4.13 8.4.13.1"
MYSQLSH_VER=26.10.0.1
MYSQLD_EXPORTER_VER=0.21.0
mysql_sources() {
  local cache="$OUT/cache" dcache u f urls=()
  mkdir -p "$cache"
  dcache="$(cd "$cache" && (pwd -W 2>/dev/null || pwd))"
  for v in $MYSQL_VERS; do
    urls+=("https://dev.mysql.com/get/Downloads/MySQL-8.4/mysql-$v-linux-glibc2.28-x86_64-minimal.tar.xz")
  done
  urls+=("https://dev.mysql.com/get/Downloads/MySQL-Shell/mysql-shell-$MYSQLSH_VER-linux-glibc2.28-x86-64bit.tar.gz")
  urls+=("https://github.com/prometheus/mysqld_exporter/releases/download/v$MYSQLD_EXPORTER_VER/mysqld_exporter-$MYSQLD_EXPORTER_VER.linux-amd64.tar.gz")
  docker exec "$NAME" mkdir -p /root/rpmbuild/SOURCES
  for u in "${urls[@]}"; do
    f="$(basename "$u")"
    if [ ! -s "$cache/$f" ]; then
      echo "downloading $f"
      curl -sfL -o "$dcache/$f.part" "$u"
      mv "$cache/$f.part" "$cache/$f"
    fi
    docker cp "$dcache/$f" "$NAME:/root/rpmbuild/SOURCES/"
  done
}

# MongoDB 시험 재료 (공식 배포본, AL2023 빌드). 같은 캐시를 쓴다.
MONGO_VERS="8.3.16 8.3.17"
MONGO_TOOLS_VER=100.20.1
MONGOSH_VER=2.14.3
MONGODB_EXPORTER_VER=0.55.0
mongo_sources() {
  local cache="$OUT/cache" dcache u f urls=()
  mkdir -p "$cache"
  dcache="$(cd "$cache" && (pwd -W 2>/dev/null || pwd))"
  for v in $MONGO_VERS; do urls+=("https://fastdl.mongodb.org/linux/mongodb-linux-x86_64-amazon2023-$v.tgz"); done
  urls+=("https://fastdl.mongodb.org/tools/db/mongodb-database-tools-amazon2023-x86_64-$MONGO_TOOLS_VER.tgz")
  urls+=("https://downloads.mongodb.com/compass/mongosh-$MONGOSH_VER-linux-x64-openssl3.tgz")
  urls+=("https://github.com/percona/mongodb_exporter/releases/download/v$MONGODB_EXPORTER_VER/mongodb_exporter-$MONGODB_EXPORTER_VER.linux-amd64.tar.gz")
  docker exec "$NAME" mkdir -p /root/rpmbuild/SOURCES
  for u in "${urls[@]}"; do
    f="$(basename "$u")"
    if [ ! -s "$cache/$f" ]; then
      echo "downloading $f"
      curl -sfL -o "$dcache/$f.part" "$u"
      mv "$cache/$f.part" "$cache/$f"
    fi
    docker cp "$dcache/$f" "$NAME:/root/rpmbuild/SOURCES/"
  done
}

put() { # put <local file> <container path>
  docker exec -i "$NAME" bash -c "cat > '$2' && chmod +x '$2'" < "$1"
}
put "$ROOT/test/linux/repo.sh" /usr/local/bin/repo.sh
docker exec "$NAME" repo.sh init

case "${1:-}" in
  pkgmgr)
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -o "$DROOT/bin/linux-test/pkgmgr.test" ./internal/agent/pkgmgr)
    put "$OUT/pkgmgr.test" /usr/local/bin/pkgmgr.test
    docker exec "$NAME" bash -c '
      set -e
      repo.sh fake mysql84 mysql 8.4.12 jq
      repo.sh fake mysql84 mysql 8.4.13 jq
      repo.sh fake mysql97 mysql 9.7.1
      repo.sh fake mysqlsh mysql-shell 9.7.1
      MODE=unsigned repo.sh fake unsigned0 unsigned-pkg 1.0'
    docker exec -e DBA_TEST_DNF_BASE=http://127.0.0.1:8080 "$NAME" \
      pkgmgr.test -test.run 'Integration' -test.v ;;
  agentupdate|exporter|monitoring|mysql|mongodb|ops)
    if [ "$1" = mysql ] || [ "$1" = ops ]; then mysql_sources; fi
    if [ "$1" = mongodb ]; then mongo_sources; fi
    # release tarballs, then rpms built in the container from packaging/rpm
    vers="0.1.0 0.1.1"
    for v in $vers; do (cd "$ROOT" && env -u MSYS_NO_PATHCONV VERSION=$v bash packaging/dist.sh >/dev/null); done
    docker exec "$NAME" mkdir -p /root/rpmbuild/SOURCES /root/specs
    for v in $vers; do put "$ROOT/dist/dba-agent-$v.linux-amd64.tar.gz" "/root/rpmbuild/SOURCES/dba-agent-$v.linux-amd64.tar.gz"; done
    put "$ROOT/dist/dba-controller-0.1.0.linux-amd64.tar.gz" /root/rpmbuild/SOURCES/dba-controller-0.1.0.linux-amd64.tar.gz
    put "$ROOT/packaging/rpm/dba-agent1/dba-agent1.spec" /root/specs/dba-agent1.spec
    put "$ROOT/packaging/rpm/dba-controller1/dba-controller1.spec" /root/specs/dba-controller1.spec
    put "$ROOT/test/linux/lib.sh" /usr/local/bin/lib.sh
    put "$ROOT/test/linux/$1.sh" "/usr/local/bin/$1.sh"
    envs=(-e MYSQL_VERS="$MYSQL_VERS" -e MYSQLSH_VER="$MYSQLSH_VER" -e MYSQLD_EXPORTER_VER="$MYSQLD_EXPORTER_VER"
      -e MONGO_VERS="$MONGO_VERS" -e MONGO_TOOLS_VER="$MONGO_TOOLS_VER" -e MONGOSH_VER="$MONGOSH_VER"
      -e MONGODB_EXPORTER_VER="$MONGODB_EXPORTER_VER")
    if [ "$1" != ops ]; then
      docker exec "${envs[@]}" "$NAME" "$1.sh"
    else
      # db1 (controller, source) and db2 (test server) take turns; db2 gets the signed repository
      # and its enrollment token from db1, and serves the repository on its own loopback
      docker exec "${envs[@]}" "$NAME" ops.sh source
      docker exec "$NAME" tar -C /srv -c repo | docker exec -i "$NAME2" tar -C /srv -x
      docker exec "$NAME" cat /tmp/db2-id.yaml | docker exec -i "$NAME2" bash -c "cat > /tmp/db2-id.yaml"
      for f in lib.sh ops.sh; do docker exec -i "$NAME2" bash -c "cat > /usr/local/bin/$f && chmod +x /usr/local/bin/$f" < "$ROOT/test/linux/$f"; done
      docker exec "$NAME2" ops.sh db2
      docker exec "${envs[@]}" "$NAME" ops.sh restoretest
      docker exec "$NAME2" ops.sh db2-check
      docker exec "${envs[@]}" "$NAME" ops.sh failure
      docker exec "${envs[@]}" "$NAME" ops.sh keys
    fi
    if [ "$1" = monitoring ]; then bash "$ROOT/test/linux/monitoring-host.sh" "$NAME" "$NET" "$OUT/mon"; fi ;;
  *) sed -n '3,16p' "$0"; exit 1 ;;
esac

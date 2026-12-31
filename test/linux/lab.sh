#!/usr/bin/env bash
# =============================================================================
# lab.sh : 웹 UI 로 버전 업그레이드를 직접 해 보는 실습 환경 (개발 PC 에서 실행, docker 와 go 필요)
#
#   sh test/linux/lab.sh up       만들기 (처음 20~30분: rpm 빌드와 엔진 설치). 끝나면 접속 방법을 출력
#   sh test/linux/lab.sh info     접속 주소와 웹 계정
#   sh test/linux/lab.sh status   서버 목록 (dbactl agent list)
#   sh test/linux/lab.sh stop     멈춤 (데이터 유지)    sh test/linux/lab.sh start   다시 켬
#   sh test/linux/lab.sh reset-login   alice 의 임시 비밀번호를 새로 받고 OTP 등록을 지움
#   sh test/linux/lab.sh deploy [ctl]   지금 소스로 controller·dbactl·agent 바이너리만 바꾸고 재시작 (rpm 버전은 그대로)
#                                 ctl: controller·dbactl 만 (agent 는 업데이트 실습용 버전 그대로)
#                                 바이너리 버전은 VERSION, 없으면 마지막 릴리즈 태그. 묶음은 .lab-dist/에 (dist/는 그대로)
#   sh test/linux/lab.sh agent-rpm [버전]   릴리즈 태그(기본 마지막 태그) 소스로 dba-agent rpm 을 빌드해 저장소에 넣고
#                                 agent 를 재시작(저장소 다시 조회): 웹 UI 의 agent 업데이트로 설치
#   sh test/linux/lab.sh aws      dba-repo 의 AWS CLI(aws-cli2)와 CloudWatch agent(cloudwatch-agent1) rpm 을 저장소에 넣음
#   sh test/linux/lab.sh datadog  rpmbuilder 의 datadog-agent7 rpm 을 저장소에 넣고 Datadog API 키(시험용)를 둠
#                                 (DD_RPMS, 기본 ../dba-repo/dist/al2023/datadog-agent7; DD_API_KEY)
#   sh test/linux/lab.sh majors   rpmbuilder 의 다음 메이저 rpm(mysql97, mysql2610, mongodb90 의 가장 새 빌드)을
#                                 저장소에 넣음: 메이저 업그레이드 실습 (MAJOR_RPMS, 기본 ../dba-repo/dist/al2023)
#   sh test/linux/lab.sh extra up    복제·replica set 실습용 서버 2대(db3 db-prod-02, db4 db-prod-03, 엔진 없음)를 더해 등록
#   sh test/linux/lab.sh extra stop|start   그 2대를 멈춤·다시 켬 (평소에는 멈춰 둔다)
#   sh test/linux/lab.sh extra down  그 2대의 컨테이너를 지움. 서버 목록에는 연결 끊김으로 남고, 다음 extra up 이 같은 이름으로 다시 등록
#   sh test/linux/lab.sh clickstack up|down   ClickHouse 를 HyperDX(ClickStack local 이미지, 로그인 없음)로 보기
#                                 http://localhost:18080 (LAB_CLICKSTACK_PORT). 처음 up 은 이미지를 받는다(압축 약 566MB).
#                                 실습 전용 읽기 계정 clickstack 으로 읽고, 소스는 test/linux/clickstack/sources.json
#   sh test/linux/lab.sh shell <ctl|db1|db2|db3|db4>   컨테이너 셸 (ctl 에서는 su - alice 후 dbactl)
#   sh test/linux/lab.sh down     모두 지움
#
# 구성 (docker 네트워크 dbaagent-lab, AL2023 systemd 컨테이너 3개, 2026-12-29부터):
#   ctl   controller (웹 UI https://localhost:8444) + 서명 yum 저장소 http://repo:8080
#         + 메타DB(MySQL 8.4.13 공식 tarball, 127.0.0.1:3306) + 백업 버킷 S3(SeaweedFS, http://minio:9100)
#         + 로그 저장 ClickHouse(rpmbuilder clickhouse268 rpm, 127.0.0.1:8123, controller 가 relay)
#   db1   db-prod-01  prod  MySQL 8.4.13 + MongoDB 8.3.16
#   db2   db-stg-01   stg   MySQL 8.4.13 + PostgreSQL 19 (rpmbuilder postgresql19 rpm)
#   엔진은 작은 메모리로 설치한다(MySQL 버퍼 풀·redo 256M, MongoDB 캐시 0.25GB, PostgreSQL shared_buffers 128MB).
#   컨테이너 메모리 상한: ctl 3g, DB 서버 2g (LAB_CTL_MEM, LAB_DB_MEM).
#   dba-repo(과거 이름 rpmbuilder) 결과(../dba-repo/dist/al2023, RB_DIST)에서 복사만 한다: clickhouse268, postgresql19,
#   postgres-exporter0, postgresqltop0, xtrabackup84, xtrabackup97, pt-binlog-backfill0 (없으면 그 부분만 빠진다). rpmbuilder 빌드는 돌리지 않는다.
#   SLACK_CHANNEL 을 주면 controller.yaml 에 slack.bot_channels.default 로 넣는다. 토큰은 만든 뒤 직접:
#     read -rs T && printf %s "$T" | dbactl log secret set slack.bot_token
#
# 처음에는 아래 "지금" 버전이 설치되고, 끝에 저장소에 새 버전을 넣는다. 웹 UI 서버 화면에 업데이트 칩이 뜬다.
#   MySQL 8.4.13 → 8.4.13.1      MongoDB 8.3.16 → 8.3.17      dba-agent 1.0.0 → 1.0.1
#   mongosh 2.14.0 → 2.14.3 (tool_update)    mysqld_exporter 0.17.2 → 0.21.0 (exporter_update, dbactl)
#   node_exporter 1.9.1, mysqltop, mongodbtop 은 저장소에만 있다: 서버 화면 "설치 가능" 열 (서버 수정으로 설치)
#
# 공식 배포본은 bin/linux-test/cache 에 한 번만 받는다 (run.sh mysql·mongodb 와 같은 캐시).
# =============================================================================
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi
set -euo pipefail
export MSYS_NO_PATHCONV=1
ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
DROOT="$(cd "$ROOT" && (pwd -W 2>/dev/null || pwd))"
IMAGE=dbaagent-linux-test
NET=dbaagent-lab
P=dbaagent-lab
CTL=$P-ctl
WEB_PORT="${WEB_PORT:-8444}"
DBS="db1:db-prod-01:prod db2:db-stg-01:stg"
EXTRA="db3:db-prod-02:prod db4:db-prod-03:prod"   # lab.sh extra up
CACHE="$ROOT/bin/linux-test/cache"
RB_DIST="${RB_DIST:-$ROOT/../dba-repo/dist/al2023}"
CTL_MEM="${LAB_CTL_MEM:-3g}" DB_MEM="${LAB_DB_MEM:-2g}"
S3_ENDPOINT="http://minio:9100"

alice() { docker exec "$CTL" su - alice -c "$*"; }
alice_in() { docker exec -i "$CTL" su - alice -c "$*"; } # standard input passed on
info() {
  echo
  echo "웹 UI:   https://localhost:$WEB_PORT   (내부 CA 인증서라 브라우저 경고가 나옵니다: 고급 → 계속)"
  echo "계정:    alice"
  if docker exec "$CTL" test -s /root/web-alice.txt 2>/dev/null; then
    echo "임시 비밀번호: $(docker exec "$CTL" sed -n 's/^temporary password: //p' /root/web-alice.txt)"
    echo "         처음 로그인하면 비밀번호를 바꾸고 OTP 앱(Google Authenticator 등)에 QR을 등록합니다."
  fi
  echo "CLI:     sh test/linux/lab.sh shell ctl  →  su - alice  →  dbactl agent list"
}
boot() { # boot <container> : systemd 가 뜰 때까지
  for _ in $(seq 100); do docker exec "$1" systemctl is-system-running 2>/dev/null | grep -qE 'running|degraded' && return 0; sleep 0.3; done
  echo "$1: systemd did not start" >&2; return 1
}
labs() { docker ps -a --format '{{.Names}}' | grep -E "^$P-(ctl|db[0-9]+)$" | sort || true; } # every lab container, extras too
systemd_run() { # systemd_run <name> <hostname> [docker args...]
  local name="$1" host="$2"; shift 2
  docker run -d --name "$name" --network "$NET" --hostname "$host" --network-alias "$host" "$@" \
    --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw --tmpfs /run --tmpfs /tmp "$IMAGE" >/dev/null
  boot "$name"
}
put() { # put <container> <local file> <container path>
  docker exec -i "$1" bash -c "cat > '$3' && chmod +x '$3'" < "$2"
}
fetch() { # fetch <url> : 캐시에 받아 ctl 의 SOURCES 에 넣음
  local f dcache
  f="$(basename "$1")"
  mkdir -p "$CACHE"
  dcache="$(cd "$CACHE" && (pwd -W 2>/dev/null || pwd))"
  if [ ! -s "$CACHE/$f" ]; then
    echo "downloading $f"
    curl -sfL -o "$dcache/$f.part" "$1"
    mv "$CACHE/$f.part" "$CACHE/$f"
  fi
  docker cp "$dcache/$f" "$CTL:/root/rpmbuild/SOURCES/"
}

datadog() { # rpm 이 크다(250MB): 공식 rpm 을 받아 다시 빌드하지 않고 rpmbuilder 가 만든 것을 쓴다
  local dir="${DD_RPMS:-$RB_DIST/datadog-agent7}" ddir f
  if ! ls "$dir"/datadog-agent-*.rpm >/dev/null 2>&1; then
    echo "no datadog-agent rpm in $dir (rpmbuilder: ./build-rpm.sh datadog-agent7)"; exit 1
  fi
  ddir="$(cd "$dir" && (pwd -W 2>/dev/null || pwd))"
  docker exec "$CTL" mkdir -p /root/dd
  for f in "$dir"/datadog-agent-*.rpm; do
    echo "copying $(basename "$f")"
    docker cp "$ddir/$(basename "$f")" "$CTL:/root/dd/"
  done
  docker exec "$CTL" bash -c 'repo.sh add datadog-agent7 /root/dd/*.rpm'
  printf '%s' "${DD_API_KEY:-0123456789abcdef0123456789abcdef}" | alice_in "dbactl datadog key set"
  alice "dbactl datadog status"
}

aws() { # AWS CLI v2 와 CloudWatch agent (docs/package-view.md 2.3)
  local id dbase; dbase="$(cd "$RB_DIST" && (pwd -W 2>/dev/null || pwd))"
  for id in aws-cli2 cloudwatch-agent1; do
    if ! ls "$RB_DIST/$id"/*.rpm >/dev/null 2>&1; then echo "no $id rpm in $RB_DIST/$id (dba-repo: ./build-rpm.sh $id)"; exit 1; fi
    docker exec "$CTL" rm -rf "/root/aws/$id"
    docker exec "$CTL" mkdir -p "/root/aws"
    docker cp "$dbase/$id" "$CTL:/root/aws/$id"
    docker exec "$CTL" bash -c "repo.sh add $id /root/aws/$id/*.rpm && rm -rf /root/aws/$id"
  done
}

majors() { # 메이저 업그레이드 실습 (docs/major-upgrade.md 8): 공식 배포본으로 다시 빌드하지 않고 rpmbuilder 결과를 쓴다
  local base="${MAJOR_RPMS:-$RB_DIST}" id pat f dbase
  dbase="$(cd "$base" && (pwd -W 2>/dev/null || pwd))"
  for id in mysql97 mysql2610 mongodb90; do
    case $id in mongodb*) pat='mongodb-[0-9]*.rpm' ;; *) pat='mysql-[0-9]*.rpm' ;; esac
    # 가장 새 빌드 하나 (버전·릴리즈 순)
    f="$(cd "$base/$id" 2>/dev/null && ls $pat 2>/dev/null | sort -V | tail -1)"
    if [ -z "$f" ]; then echo "no $id rpm in $base/$id (rpmbuilder: ./build-rpm.sh $id)"; exit 1; fi
    echo "copying $id/$f"
    docker exec "$CTL" mkdir -p "/root/majors/$id"
    docker cp "$dbase/$id/$f" "$CTL:/root/majors/$id/"
    docker exec "$CTL" bash -c "repo.sh add $id /root/majors/$id/*.rpm && rm -rf /root/majors/$id"
  done
}

up() {
  if docker ps -a --format '{{.Names}}' | grep -qx "$CTL"; then
    echo "실습 환경이 이미 있습니다. 지우고 다시 만들려면: sh test/linux/lab.sh down"; info; exit 1
  fi
  echo "=== containers"
  docker build -q -t "$IMAGE" "$DROOT/test/linux" >/dev/null
  docker network create "$NET" >/dev/null
  # ctl also answers as repo (yum), minio (S3) for the DB servers
  systemd_run "$CTL" ctl --network-alias repo --network-alias minio --memory "$CTL_MEM" -p "127.0.0.1:$WEB_PORT:8444"
  for d in $DBS; do IFS=: read -r c h _ <<<"$d"; systemd_run "$P-$c" "$h" --memory "$DB_MEM"; done
  docker exec "$CTL" bash -c "mkdir -p /root/rpmbuild/{SOURCES,SPECS} /root/specs /root/rb /root/ch /root/chschema"

  echo; echo "=== S3 (SeaweedFS weed from its image), ClickHouse and PostgreSQL rpms from rpmbuilder"
  local id dout; dout="$(cd "$(labdist)" && (pwd -W 2>/dev/null || pwd))"
  id=$(docker create chrislusf/seaweedfs:latest)
  docker cp "$id:/usr/bin/weed" "$dout/weed"; docker rm "$id" >/dev/null
  docker cp "$dout/weed" "$CTL:/usr/local/bin/weed"
  rbcopy clickhouse268 'clickhouse-[0-9]*.rpm' /root/ch
  for r in postgresql19:postgresql-[0-9]*.rpm postgres-exporter0:postgres-exporter-[0-9]*.rpm postgresqltop0:postgresqltop-[0-9]*.rpm xtrabackup84:percona-xtrabackup-*.rpm xtrabackup97:percona-xtrabackup-*.rpm pt-binlog-backfill0:pt-binlog-backfill-*.rpm; do
    rbcopy "${r%%:*}" "${r#*:}" "/root/rb/${r%%:*}"
  done
  local f; for f in "$ROOT"/deploy/clickhouse/*; do put "$CTL" "$f" "/root/chschema/$(basename "$f")"; done

  echo; echo "=== rpm build (official tarballs, cached in bin/linux-test/cache)"
  for v in 8.4.13 8.4.13.1; do fetch "https://dev.mysql.com/get/Downloads/MySQL-8.4/mysql-$v-linux-glibc2.28-x86_64-minimal.tar.xz"; done
  fetch https://dev.mysql.com/get/Downloads/MySQL-Shell/mysql-shell-26.10.0.1-linux-glibc2.28-x86-64bit.tar.gz
  for v in 0.17.2 0.21.0; do fetch "https://github.com/prometheus/mysqld_exporter/releases/download/v$v/mysqld_exporter-$v.linux-amd64.tar.gz"; done
  for v in 8.3.16 8.3.17; do fetch "https://fastdl.mongodb.org/linux/mongodb-linux-x86_64-amazon2023-$v.tgz"; done
  fetch https://fastdl.mongodb.org/tools/db/mongodb-database-tools-amazon2023-x86_64-100.20.1.tgz
  for v in 2.14.0 2.14.3; do fetch "https://downloads.mongodb.com/compass/mongosh-$v-linux-x64-openssl3.tgz"; done
  fetch https://github.com/percona/mongodb_exporter/releases/download/v0.55.0/mongodb_exporter-0.55.0.linux-amd64.tar.gz
  local out; out=$(labdist)
  for v in 1.0.0 1.0.1; do
    (cd "$ROOT" && env -u MSYS_NO_PATHCONV DIST_DIR="$out" VERSION=$v bash packaging/dist.sh >/dev/null)
    put "$CTL" "$out/dba-agent-$v.linux-amd64.tar.gz" "/root/rpmbuild/SOURCES/dba-agent-$v.linux-amd64.tar.gz"
  done
  put "$CTL" "$out/dba-controller-1.0.0.linux-amd64.tar.gz" /root/rpmbuild/SOURCES/dba-controller-1.0.0.linux-amd64.tar.gz
  put "$CTL" "$ROOT/packaging/rpm/dba-agent1/dba-agent1.spec" /root/specs/dba-agent1.spec
  put "$CTL" "$ROOT/packaging/rpm/dba-controller1/dba-controller1.spec" /root/specs/dba-controller1.spec
  for f in repo.sh lib.sh labctl.sh; do put "$CTL" "$ROOT/test/linux/$f" "/usr/local/bin/$f"; done

  docker exec "$CTL" labctl.sh old
  docker exec "$CTL" labctl.sh infra
  docker exec -e SLACK_CHANNEL="${SLACK_CHANNEL:-}" "$CTL" labctl.sh controller

  echo; echo "=== agents 1.0.0"
  for d in $DBS; do IFS=: read -r c h e <<<"$d"; enroll "$c" "$h" "$e"; done

  finish
}

# enroll <container> <host> <env> : repository proxy, dba-agent 1.0.0, token
enroll() {
  local c="$1" h="$2" e="$3"
  put "$P-$c" "$ROOT/test/linux/repo-proxy.py" /usr/local/bin/repo-proxy.py
  docker exec "$CTL" labctl.sh token "$h" "$e" | docker exec -i -e S3_ENDPOINT="$S3_ENDPOINT" "$P-$c" bash -c '
      set -e
      cat > /tmp/id.yaml
      # the agent takes plain http only on loopback: forward 127.0.0.1:8080 to the repository on ctl
      printf "[Unit]\nDescription=lab repository proxy\n[Service]\nExecStart=/usr/bin/python3 /usr/local/bin/repo-proxy.py\nRestart=always\n[Install]\nWantedBy=multi-user.target\n" > /etc/systemd/system/lab-repo-proxy.service
      systemctl daemon-reload && systemctl enable --now lab-repo-proxy
      for _ in $(seq 50); do curl -sf -o /dev/null http://127.0.0.1:8080/keys/RPM-GPG-KEY-DBA && break; sleep 0.2; done
      curl -sf -o /etc/yum.repos.d/dba-agent1.repo http://127.0.0.1:8080/repos/dba-agent1.repo
      dnf -y -q install "dba-agent-2:1.0.0-1.DBA"
      { cat /tmp/id.yaml
        printf "state_dir: /var/lib/dba-agent\nrepo_base_url: http://127.0.0.1:8080\ninventory_interval: 10s\n"
        echo "backup: {bucket: dba-backups, region: us-east-1, endpoint: \"$S3_ENDPOINT\"}"; } > /etc/dba-agent/agent.yaml
      mkdir -p /etc/systemd/system/dba-agent.service.d
      printf "[Service]\nEnvironment=AWS_ACCESS_KEY_ID=dbatest\nEnvironment=AWS_SECRET_ACCESS_KEY=dbatest-secret\n" > /etc/systemd/system/dba-agent.service.d/lab.conf
      systemctl daemon-reload && systemctl enable --now dba-agent'
  echo "$h ($e) enrolled"
}

# rbcopy <repo> <glob> <dir in ctl> : the newest rpmbuilder build of a package, copied only (never built here)
rbcopy() {
  local f dbase
  f="$(cd "$RB_DIST/$1" 2>/dev/null && ls $2 2>/dev/null | sort -V | tail -1)" || true
  if [ -z "$f" ]; then echo "  $1: no rpm in $RB_DIST/$1, skipped"; return 0; fi
  dbase="$(cd "$RB_DIST/$1" && (pwd -W 2>/dev/null || pwd))"
  docker exec "$CTL" mkdir -p "$3"
  docker cp "$dbase/$f" "$CTL:$3/"
  echo "  $1: $f"
}

# finish : 엔진 설치부터 끝까지 (중간에 멈췄으면 sh test/linux/lab.sh finish 로 이어서)
finish() {
  docker exec "$CTL" labctl.sh engines
  echo; echo "=== sample data"
  for c in db1 db2; do
    docker exec "$P-$c" mysql --defaults-extra-file=/etc/dba-agent/secrets/mysql.cnf -e "
      CREATE DATABASE IF NOT EXISTS shop; CREATE TABLE IF NOT EXISTS shop.orders (id INT PRIMARY KEY, total DECIMAL(10,2));
      INSERT IGNORE INTO shop.orders VALUES (1, 9.50), (2, 20.00), (3, 7.25)"
  done
  docker exec $P-db1 bash -c 'mongosh --quiet -u dba_admin -p "$(awk -F= "/^password=/{print \$2; exit}" /etc/dba-agent/secrets/mongodb.conf)" --authenticationDatabase admin shop --eval "db.orders.insertMany([{_id: 1, total: 9.5}, {_id: 2, total: 20}]).insertedIds"' >/dev/null
  docker exec "$CTL" labctl.sh backups

  docker exec "$CTL" labctl.sh new
  # the agents look the repositories up every 6h; a restart asks again now
  for d in $DBS; do IFS=: read -r c _ _ <<<"$d"; docker exec "$P-$c" systemctl restart dba-agent; done
  echo; echo "=== ready"
  alice "dbactl agent list"
  info
}

# extra up|stop|start|down : two more prod servers (no engines) for replicas and a replica set (docs/ha.md)
extra() {
  local d c h e
  case "${1:-}" in
    up)
      for d in $EXTRA; do
        IFS=: read -r c h e <<<"$d"
        if docker ps -a --format '{{.Names}}' | grep -qx "$P-$c"; then docker start "$P-$c" >/dev/null; boot "$P-$c"; echo "$h: started"; continue; fi
        systemd_run "$P-$c" "$h" --memory "$DB_MEM"
        enroll "$c" "$h" "$e"
      done
      sleep 5; alice "dbactl agent list" ;;
    stop) for d in $EXTRA; do IFS=: read -r c _ _ <<<"$d"; docker stop "$P-$c" >/dev/null 2>&1 && echo "$P-$c: stopped"; done; true ;;
    start) for d in $EXTRA; do IFS=: read -r c _ _ <<<"$d"; docker start "$P-$c" >/dev/null && boot "$P-$c" && echo "$P-$c: started"; done ;;
    down) for d in $EXTRA; do IFS=: read -r c _ _ <<<"$d"; docker rm -f "$P-$c" >/dev/null 2>&1 && echo "$P-$c: removed"; done; true ;;
    *) echo "lab.sh extra up|stop|start|down"; exit 1 ;;
  esac
}

# clickstack up|down : HyperDX of the ClickStack local image on the lab network, reading the lab
# ClickHouse (test/linux/clickstack/entry.sh: no own ClickHouse or collector). ClickHouse listens on
# ctl's lab address too (config.d/lab-listen.xml: a listen_host there replaces the vendor list, so
# the loopback addresses are listed again), for the lab-only read-only user clickstack.
CLICKSTACK_IMAGE=clickhouse/clickstack-local:latest
clickstack() {
  local c=$P-clickstack port="${LAB_CLICKSTACK_PORT:-18080}" ip d
  case "${1:-}" in
    up)
      ip=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "$CTL")
      [ -n "$ip" ] || { echo "$CTL is not on $NET: lab.sh up first"; exit 1; }
      docker exec "$CTL" bash -c "f=/etc/clickhouse-server/config.d/lab-listen.xml
        want='<clickhouse><listen_host>::1</listen_host><listen_host>127.0.0.1</listen_host><listen_host>$ip</listen_host></clickhouse>'
        if [ \"\$(cat \$f 2>/dev/null)\" != \"\$want\" ]; then echo \"\$want\" > \$f; systemctl restart clickhouse-server; sleep 5; fi
        clickhouse-client -n -q \"CREATE USER IF NOT EXISTS clickstack IDENTIFIED WITH sha256_password BY 'lab-ch-viz' HOST IP '${ip%.*.*}.0.0/16' SETTINGS readonly = 2;
          GRANT SELECT ON dba_logs_all.* TO clickstack; GRANT SELECT ON dba_logs_prod.* TO clickstack; GRANT SELECT ON dba_logs_stg.* TO clickstack;
          GRANT SELECT ON dba_logs_dev.* TO clickstack; GRANT SELECT ON dba_logs_global.* TO clickstack; GRANT SELECT ON system.* TO clickstack;\""
      docker image inspect "$CLICKSTACK_IMAGE" >/dev/null 2>&1 || docker pull "$CLICKSTACK_IMAGE"
      docker rm -f "$c" >/dev/null 2>&1 || true
      d="$(cd "$ROOT/test/linux/clickstack" && (pwd -W 2>/dev/null || pwd))"
      docker run -d --name "$c" --network "$NET" --memory 1500m -p "127.0.0.1:$port:8080" \
        -e "FRONTEND_URL=http://localhost:$port" -v "$d:/lab:ro" \
        -e 'DEFAULT_CONNECTIONS=[{"name":"dba-agent lab","host":"http://ctl:8123","username":"clickstack","password":"lab-ch-viz"}]' \
        --entrypoint bash "$CLICKSTACK_IMAGE" /lab/entry.sh >/dev/null
      echo "HyperDX: http://localhost:$port (no login; sources: DB 로그, 슬로우 쿼리, 감사 쿼리, 변경 요약, controller 이벤트)" ;;
    down) docker rm -f "$c" >/dev/null 2>&1 && echo "$c: removed"; true ;;
    *) echo "lab.sh clickstack up|down"; exit 1 ;;
  esac
}

# labdist: a folder for the lab's tarballs, so the release files in dist/ stay as they are
labdist() { local d="$ROOT/.lab-dist"; mkdir -p "$d"; echo "$d"; }

deploy() { # the working tree's binaries in place of the installed ones (same rpm version)
  local out v; out=$(labdist)
  # the version the binaries report: VERSION, else the latest release tag
  v="${VERSION:-$(cd "$ROOT" && git describe --tags --abbrev=0 2>/dev/null | sed 's/^v//')}"; v="${v:-1.0.0}"
  (cd "$ROOT" && env -u MSYS_NO_PATHCONV DIST_DIR="$out" VERSION="$v" bash packaging/dist.sh >/dev/null)
  # copied next to the running binary and renamed over it: a running file cannot be written
  docker exec -i "$CTL" bash -c 'set -e; d=$(mktemp -d); tar xzf - -C "$d" --strip-components=1
    for b in dba-controller dbactl; do install -m 0755 "$d/$b" /opt/dba-controller/$b.new; mv -f /opt/dba-controller/$b.new /opt/dba-controller/$b; done
    systemctl restart dba-controller' < "$out/dba-controller-$v.linux-amd64.tar.gz"
  echo "controller: restarted"
  if [ "${1:-}" = ctl ]; then for _ in $(seq 60); do alice "dbactl agent list" >/dev/null 2>&1 && break; sleep 1; done; return; fi
  # every running DB container, also the ones added after up (db4 and on)
  for c in $(docker ps --format '{{.Names}}' --filter "name=^$P-db[0-9]+$"); do
    docker exec -i "$c" bash -c 'set -e; d=$(mktemp -d); tar xzf - -C "$d" --strip-components=1
      install -m 0755 "$d/dba-agent" /opt/dba-agent/dba-agent.new; mv -f /opt/dba-agent/dba-agent.new /opt/dba-agent/dba-agent
      systemctl restart dba-agent' < "$out/dba-agent-$v.linux-amd64.tar.gz"
    echo "$c: agent restarted"
  done
  for _ in $(seq 60); do alice "dbactl agent list" >/dev/null 2>&1 && break; sleep 1; done
  sleep 3; alice "dbactl agent list"
}

agentrpm() { # agentrpm [version]: the release tag's dba-agent rpm into the lab repository
  local g; g() { (cd "$ROOT" && git "$@"); }
  local v="${1:-$(g describe --tags --abbrev=0 | sed 's/^v//')}" wt out rpm
  g rev-parse -q --verify "refs/tags/v$v" >/dev/null || { echo "no tag v$v"; exit 1; }
  rpm="dba-agent-$v-1.DBA.x86_64.rpm"
  if docker exec "$CTL" test -f "/srv/repo/yum/al2023/x86_64/dba-agent1/$rpm"; then echo "$rpm: already in the repository"; return; fi
  out=$(labdist); wt="$out/src-$v"
  rm -rf "$wt"; g worktree prune
  g worktree add -q --detach ".lab-dist/src-$v" "v$v"
  (cd "$wt" && env -u MSYS_NO_PATHCONV DIST_DIR="$out" VERSION="$v" bash packaging/dist.sh >/dev/null) || { g worktree remove --force ".lab-dist/src-$v"; exit 1; }
  put "$CTL" "$out/dba-agent-$v.linux-amd64.tar.gz" "/root/rpmbuild/SOURCES/dba-agent-$v.linux-amd64.tar.gz"
  put "$CTL" "$wt/packaging/rpm/dba-agent1/dba-agent1.spec" /root/specs/dba-agent1.spec
  g worktree remove --force ".lab-dist/src-$v"
  docker exec "$CTL" bash -c "rpmbuild -bb --define 'dist .DBA' --define 'app_ver $v' /root/specs/dba-agent1.spec >/tmp/rb.log 2>&1 || { tail -20 /tmp/rb.log; exit 1; }
    repo.sh add dba-agent1 /root/rpmbuild/RPMS/x86_64/$rpm >/dev/null 2>&1" || exit 1
  echo "$rpm: in the repository"
  for c in $(docker ps --format '{{.Names}}' --filter "name=^$P-db[0-9]+$"); do
    docker exec "$c" systemctl restart dba-agent && echo "$c: agent restarted (checks the repository now)"
  done
}

case "${1:-}" in
  up) up ;;
  agent-rpm) agentrpm "${2:-}" ;;
  deploy) deploy "${2:-}" ;;
  datadog) datadog ;;
  aws) aws ;;
  majors) majors ;;
  finish) finish ;;
  info) info ;;
  status) alice "dbactl agent list"; alice "dbactl job list --limit 10" ;;
  extra) extra "${2:-}" ;;
  clickstack) clickstack "${2:-}" ;;
  stop) docker rm -f $P-clickstack >/dev/null 2>&1 || true
    for c in $(labs | grep -v -- -ctl); do docker stop "$c" >/dev/null; done; docker stop "$CTL" >/dev/null; echo stopped ;;
  start)
    # ctl first: the metadata DB, S3 and ClickHouse start with it (systemd), then the controller
    docker start "$CTL" >/dev/null; boot "$CTL"
    for c in $DBS; do IFS=: read -r c _ _ <<<"$c"; docker start "$P-$c" >/dev/null; boot "$P-$c"; done
    sleep 3; alice "dbactl agent list"; info ;;
  reset-login)
    alice "dbactl web user reset alice --totp" | tee /dev/stderr | docker exec -i "$CTL" bash -c 'cat > /root/web-alice.txt'
    info ;;
  shell) docker exec -it "$P-${2:?ctl|db1|db2|db3|db4}" bash ;;
  down)
    for c in $(labs) $P-clickstack; do docker rm -f "$c" >/dev/null 2>&1 || true; done
    # containers of the old layout (before 2026-12-29), and others joined to the network, are let go
    docker rm -f $P-metadb $P-s3 >/dev/null 2>&1 || true
    for c in $(docker network inspect "$NET" --format '{{range .Containers}}{{.Name}} {{end}}' 2>/dev/null); do docker network disconnect -f "$NET" "$c" >/dev/null 2>&1 || true; done
    docker network rm "$NET" >/dev/null 2>&1 || true; echo removed ;;
  *) sed -n '3,45p' "$0"; exit 1 ;;
esac

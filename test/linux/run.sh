#!/usr/bin/env bash
# =============================================================================
# run.sh : 패키지 관련 통합 테스트를 AL2023 systemd 컨테이너에서 실행 (개발 PC 에서 실행)
#
#   sh test/linux/run.sh pkgmgr       DnfProvider: 서명 저장소, 설치·업데이트·다운그레이드, 계열 충돌
#   sh test/linux/run.sh agentupdate  rpm 으로 설치한 controller·agent 에서 dbactl 로 agent_update
#   sh test/linux/run.sh exporter     rpmbuilder node-exporter1 spec 으로 만든 rpm 을 exporter_install/update
#   sh test/linux/run.sh monitoring   controller http_sd·/metrics 를 실제 Prometheus·Alertmanager·Grafana 로 수집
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
MON="dbaagent-mon-prom dbaagent-mon-am dbaagent-mon-grafana"
cleanup() {
  docker rm -f "$NAME" $MON >/dev/null 2>&1 || true
  docker network rm "$NET" >/dev/null 2>&1 || true
}
cleanup
netargs=()
if [ "${1:-}" = monitoring ]; then
  docker network create "$NET" >/dev/null
  netargs=(--network "$NET" --hostname dbatest --network-alias dbatest)
fi
docker run -d --name "$NAME" "${netargs[@]}" --privileged --cgroupns=host -v /sys/fs/cgroup:/sys/fs/cgroup:rw \
  --tmpfs /run --tmpfs /tmp "$IMAGE" >/dev/null
[ "${KEEP:-0}" = 1 ] || trap cleanup EXIT
for _ in $(seq 50); do docker exec "$NAME" systemctl is-system-running 2>/dev/null | grep -qE 'running|degraded' && break; sleep 0.2; done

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
  agentupdate|exporter|monitoring)
    # release tarballs, then rpms built in the container from packaging/rpm
    vers="0.1.0 0.1.1"
    for v in $vers; do (cd "$ROOT" && env -u MSYS_NO_PATHCONV VERSION=$v bash packaging/dist.sh >/dev/null); done
    docker exec "$NAME" mkdir -p /root/rpmbuild/SOURCES /root/specs
    for v in $vers; do put "$ROOT/dist/dba-agent-$v.linux-amd64.tar.gz" "/root/rpmbuild/SOURCES/dba-agent-$v.linux-amd64.tar.gz"; done
    put "$ROOT/dist/dba-controller-0.1.0.linux-amd64.tar.gz" /root/rpmbuild/SOURCES/dba-controller-0.1.0.linux-amd64.tar.gz
    put "$ROOT/packaging/rpm/dba-agent0/dba-agent0.spec" /root/specs/dba-agent0.spec
    put "$ROOT/packaging/rpm/dba-controller0/dba-controller0.spec" /root/specs/dba-controller0.spec
    put "$ROOT/test/linux/lib.sh" /usr/local/bin/lib.sh
    put "$ROOT/test/linux/$1.sh" "/usr/local/bin/$1.sh"
    docker exec "$NAME" "$1.sh"
    if [ "$1" = monitoring ]; then bash "$ROOT/test/linux/monitoring-host.sh" "$NAME" "$NET" "$OUT/mon"; fi ;;
  *) sed -n '3,12p' "$0"; exit 1 ;;
esac

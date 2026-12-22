#!/usr/bin/env bash
# =============================================================================
# dist.sh : 릴리스 tarball을 만든다 (rpmbuilder go-bin spec의 Source0).
#
# 사용법:
#   VERSION=1.2.0 sh packaging/dist.sh
#
# 결과 (dist/):
#   dba-agent-<버전>.linux-amd64.tar.gz       dba-agent, dba-agent.service, agent.yaml.example
#   dba-controller-<버전>.linux-amd64.tar.gz  dba-controller, dbactl, dba-controller.service,
#                                              controller.yaml.example
#   SHA256SUMS                                 두 tarball의 sha256 (sha256sum -c)
#   <tarball>.sha256                           tarball마다 하나: spec의 source_checksum sha256 검증용
#
# rpmbuilder 저장소에서는 이 tarball을 sources/ 에 두고
#   sh build-rpm.sh packages/dba/dba-agent1/dba-agent1.spec al2023 --define "app_ver <버전>"
# 로 빌드한다. spec은 packaging/rpm/ 에 있다.
# =============================================================================
if [ -z "${BASH_VERSION:-}" ]; then exec bash "$0" "$@"; fi
set -euo pipefail

VERSION="${VERSION:?VERSION=x.y.z 를 지정하세요}"
ARCH="${ARCH:-amd64}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
OUT="$ROOT/dist"
LDFLAGS="-s -w -X github.com/bylee5/dbaagent/internal/buildinfo.Version=$VERSION"

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$OUT"

build() { # <tarball name> <binaries...> -- <extra files...>
  local name="$1"; shift
  local dir="$work/$name"
  mkdir -p "$dir"
  while [ "$1" != "--" ]; do
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" go build -trimpath -ldflags "$LDFLAGS" -o "$dir/$1" "./cmd/$1")
    shift
  done
  shift
  for f in "$@"; do cp "$ROOT/$f" "$dir/"; done
  tar -C "$work" --owner=0 --group=0 -czf "$OUT/$name.tar.gz" "$name"
  echo "built $OUT/$name.tar.gz"
}

build "dba-agent-$VERSION.linux-$ARCH" dba-agent -- \
  deploy/dba-agent.service deploy/agent.yaml.example
build "dba-controller-$VERSION.linux-$ARCH" dba-controller dbactl -- \
  deploy/dba-controller.service deploy/controller.yaml.example

tars=(dba-agent-"$VERSION".linux-"$ARCH".tar.gz dba-controller-"$VERSION".linux-"$ARCH".tar.gz)
(cd "$OUT" && sha256sum "${tars[@]}" | sed 's/ \*/  /' > SHA256SUMS)
echo "wrote $OUT/SHA256SUMS"
# rpmbuilder 의 source_checksum sha256: tarball 마다 <파일>.sha256 ("<해시>  <파일>")
for t in "${tars[@]}"; do
  (cd "$OUT" && sha256sum "$t" | sed 's/ \*/  /' > "$t.sha256")
  echo "wrote $OUT/$t.sha256"
done

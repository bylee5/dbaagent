#!/usr/bin/env bash
# =============================================================================
# repo.sh : rpmbuilder 와 같은 구조의 테스트 yum 저장소 (컨테이너 안에서 실행)
#
#   repo.sh init                         서명 키 생성, http://127.0.0.1:8080 으로 /srv/repo 제공
#   repo.sh fake <id> <name> <ver> [requires]   가짜 패키지를 만들어 저장소 <id> 에 넣음 (Epoch 2, 1.DBA)
#   repo.sh add <id> <rpm>...            rpm 을 서명해서 저장소 <id> 에 넣음
#   repo.sh unsigned <id> <rpm>...       서명하지 않고 넣음 (gpgcheck 확인용)
#   MODE=unsigned repo.sh fake ...       가짜 패키지를 서명하지 않고 넣음
#
# 구조 (auto/publish-s3.sh 와 같음):
#   /srv/repo/repos/<id>.repo  /srv/repo/keys/RPM-GPG-KEY-DBA  /srv/repo/yum/al2023/x86_64/<id>/
# =============================================================================
set -euo pipefail
ROOT=/srv/repo
BASE="${REPO_BASE:-http://127.0.0.1:8080}"   # lab.sh: http://repo:8080 (다른 컨테이너에서 받음)
GPG_NAME="DBA Test Signing"
export GNUPGHOME=/root/.gnupg-test

publish() { # publish <id>
  local dir="$ROOT/yum/al2023/x86_64/$1"
  createrepo_c --update -q "$dir"
  rm -f "$dir/repodata/repomd.xml.asc"
  gpg --batch --yes --local-user "$GPG_NAME" --detach-sign --armor "$dir/repodata/repomd.xml"
  mkdir -p "$ROOT/repos"
  cat > "$ROOT/repos/$1.repo" <<REPO
# $1 : 사내 DBA 패키지 저장소 (al2023/x86_64)
#   설치: curl -o /etc/yum.repos.d/$1.repo $BASE/repos/$1.repo
[$1]
name=DBA $1 (al2023 x86_64)
baseurl=$BASE/yum/al2023/x86_64/$1/
enabled=1
gpgcheck=1
gpgkey=$BASE/keys/RPM-GPG-KEY-DBA
metadata_expire=1h
REPO
}

case "${1:-}" in
  init)
    mkdir -p "$GNUPGHOME" "$ROOT/keys"; chmod 700 "$GNUPGHOME"
    gpg --batch --quiet --gen-key 2>/dev/null <<KEY
Key-Type: RSA
Key-Length: 2048
Key-Usage: sign
Name-Real: $GPG_NAME
Expire-Date: 0
%no-protection
%commit
KEY
    gpg --export --armor "$GPG_NAME" > "$ROOT/keys/RPM-GPG-KEY-DBA"
    [ "${REPO_SERVE:-1}" = 1 ] || exit 0   # lab.sh: systemd 서비스가 제공
    nohup python3 -m http.server 8080 -b 127.0.0.1 -d "$ROOT" >/var/log/repo-http.log 2>&1 &
    for _ in $(seq 150); do curl -sf "$BASE/keys/RPM-GPG-KEY-DBA" >/dev/null && exit 0; sleep 0.2; done
    echo "http server did not start" >&2; cat /var/log/repo-http.log >&2; exit 1 ;;
  fake)
    id="$2" name="$3" ver="$4" req="${5:-}"
    top=$(mktemp -d)
    cat > "$top/fake.spec" <<SPEC
Name: $name
Epoch: 2
Version: $ver
Release: 1.DBA
Summary: fake $name for tests
License: none
BuildArch: x86_64
${req:+Requires: $req}
%description
fake
%install
mkdir -p %{buildroot}/opt/$name
echo $ver > %{buildroot}/opt/$name/VERSION
%files
/opt/$name
SPEC
    rpmbuild -bb -D "_topdir $top" -D "debug_package %{nil}" "$top/fake.spec" >"$top/build.log" 2>&1 ||
      { cat "$top/build.log" >&2; exit 1; }
    "$0" "${MODE:-add}" "$id" "$top"/RPMS/x86_64/*.rpm
    rm -rf "$top" ;;
  add|unsigned)
    cmd="$1" id="$2"; shift 2
    dir="$ROOT/yum/al2023/x86_64/$id"; mkdir -p "$dir"
    cp "$@" "$dir/"
    if [ "$cmd" = add ]; then
      for f in "$@"; do rpmsign --addsign --define "_gpg_name $GPG_NAME" "$dir/$(basename "$f")" >/dev/null; done
    fi
    publish "$id" ;;
  *) sed -n '3,12p' "$0"; exit 1 ;;
esac

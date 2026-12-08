# dba-controller: 관리 서버(controller EC2)의 API·scheduler·CA·vault + dbactl → 사내 RPM
#
#   이름     : dba-controller
#   Epoch    : 2      → 사내 패키지 규칙
#   Release  : N.DBA  → build-rpm.sh 가 --define "dist .DBA" 로 지정
#   저장소   : dba-controller0
#
# 구성
#   바이너리 : /opt/dba-controller/{dba-controller,dbactl}
#   명령어   : /usr/local/bin/dba-controller, /usr/local/bin/dbactl
#   설정     : /etc/dba-controller/controller.yaml        (root:dba-controller 0640, 업데이트 시 보존)
#   비밀     : /etc/dba-controller/secrets/               (dba-controller 0700: mysql.cnf, slack-webhooks.yaml)
#   master key: /etc/dba-controller/keys/master.key       (첫 기동 시 생성, dba-controller 0400)
#   CA·상태  : /var/lib/dba-controller                    (systemd StateDirectory)
#   운영자   : /run/dba-controller/api.sock               (root:dba-operators 0660, DESIGN 3.3)
#   계정     : dba-controller (서비스), dba-operators (dbactl 을 쓸 운영자 그룹)
#
# 설치 후 사용 순서: docs/deploy-controller.md
#
# 업데이트: 실행 중이면 재시작 (agent 는 재시도하므로 영향 없음, 메타DB 마이그레이션은 기동 시 자동)
#
# 빌드 (Source0 은 dbaagent 저장소의 packaging/dist.sh 결과):
#   sh build-rpm.sh packages/dba/dba-controller0/dba-controller0.spec al2023 --define "app_ver 0.1.0"

%{!?app_ver:%global app_ver 0.1.0}
%{!?rel:%global rel 1}
%global gh_repo    bylee5/dbaagent
%global upstream   dba-controller
%global prefix_dir /opt/dba-controller
%global conf_dir   %{_sysconfdir}/dba-controller
%global svc        dba-controller
%global svc_user   dba-controller
%global op_group   dba-operators

%ifarch x86_64
%global go_arch    amd64
%endif
%ifarch aarch64
%global go_arch    arm64
%endif
%global tarname    %{upstream}-%{app_ver}.linux-%{go_arch}

%global debug_package     %{nil}
%global __os_install_post %{nil}
%global _binary_payload   w3.zstdio
%global _build_id_links   none

Name:           dba-controller
Epoch:          2
Version:        %{app_ver}
Release:        %{rel}%{?dist}
Summary:        DBA controller (API, scheduler, CA, vault) and the dbactl CLI
License:        Proprietary
URL:            https://github.com/%{gh_repo}
Source0:        https://github.com/%{gh_repo}/releases/download/v%{app_ver}/%{tarname}.tar.gz
ExclusiveArch:  x86_64 aarch64
Requires(pre):  shadow-utils

%description
dba-controller %{app_ver}: agent API (mTLS), job queue and scheduler, internal CA,
secret escrow vault and Slack notifications; dbactl talks to it over a local
unix socket. Config: %{conf_dir}/controller.yaml, service: %{svc}.service

%prep
%setup -q -n %{tarname}

%build

%install
install -D -m 0755 dba-controller %{buildroot}%{prefix_dir}/dba-controller
install -D -m 0755 dbactl %{buildroot}%{prefix_dir}/dbactl
install -d %{buildroot}/usr/local/bin
ln -s ../../..%{prefix_dir}/dba-controller %{buildroot}/usr/local/bin/dba-controller
ln -s ../../..%{prefix_dir}/dbactl %{buildroot}/usr/local/bin/dbactl
install -D -m 0644 dba-controller.service %{buildroot}%{_unitdir}/%{svc}.service
install -D -m 0640 controller.yaml.example %{buildroot}%{conf_dir}/controller.yaml
install -d -m 0700 %{buildroot}%{conf_dir}/secrets
install -d -m 0700 %{buildroot}%{conf_dir}/keys

%pre
getent group  %{op_group} >/dev/null || groupadd -r %{op_group}
getent group  %{svc_user} >/dev/null || groupadd -r %{svc_user}
getent passwd %{svc_user} >/dev/null || \
  useradd -r -g %{svc_user} -d /var/lib/dba-controller -M -s /sbin/nologin -c "dba-controller" %{svc_user}
exit 0

%post
systemctl daemon-reload >/dev/null 2>&1 || :

%preun
if [ $1 -eq 0 ]; then
  systemctl disable --now %{svc}.service >/dev/null 2>&1 || :
fi

%postun
systemctl daemon-reload >/dev/null 2>&1 || :
if [ $1 -ge 1 ]; then
  systemctl try-restart %{svc}.service >/dev/null 2>&1 || :
fi

%files
%{prefix_dir}
/usr/local/bin/dba-controller
/usr/local/bin/dbactl
%{_unitdir}/%{svc}.service
%dir %attr(0755,root,root) %{conf_dir}
%config(noreplace) %attr(0640,root,%{svc_user}) %{conf_dir}/controller.yaml
%dir %attr(0700,%{svc_user},%{svc_user}) %{conf_dir}/secrets
# keys/ (vault master key) is never removed by rpm -e: the escrow cannot be read without it
%dir %attr(0700,%{svc_user},%{svc_user}) %{conf_dir}/keys

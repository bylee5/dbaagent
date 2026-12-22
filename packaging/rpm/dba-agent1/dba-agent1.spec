# dba-agent: DB 서버 에이전트 (DESIGN 2) → 사내 RPM
#
#   이름     : dba-agent
#   Epoch    : 2      → 사내 패키지 규칙 (mysql, mongodb 와 동일)
#   Release  : N.DBA  → build-rpm.sh 가 --define "dist .DBA" 로 지정
#   저장소   : dba-agent1
#
# 구성
#   바이너리 : /opt/dba-agent/dba-agent    (경로에 버전 없음, 업그레이드 시 제자리 교체)
#   명령어   : /usr/local/bin/dba-agent
#   설정     : /etc/dba-agent/agent.yaml   (root 0600, 업데이트 시 보존)
#   비밀     : /etc/dba-agent/secrets/     (root 0700, DB 계정 파일. DESIGN 3.5.2)
#   상태     : /var/lib/dba-agent          (systemd StateDirectory, 인증서와 Job 상태)
#   서비스   : dba-agent.service (root). 사람이 고쳐야 하는 실패는 종료 코드 78 → 재시작 안 함
#
# 설치 후 사용 순서:
#   yum install dba-agent
#   (관리 서버) dbactl agent token --host <hostname> --env <prod|stg|dev>
#   출력된 5줄을 /etc/dba-agent/agent.yaml 에 붙여 넣기
#   systemctl enable --now dba-agent
#   (관리 서버) dbactl agent list
#
# 업데이트: 실행 중이면 재시작 (진행 중이던 Job은 FAILED로 보고됨. 업데이트는 Job이 없을 때)
#
# 빌드 (Source0 은 dbaagent 저장소의 packaging/dist.sh 결과):
#   sh build-rpm.sh packages/dba/dba-agent1/dba-agent1.spec al2023 --define "app_ver 1.2.0"
#
# Release 규칙: 새 버전은 1부터, 같은 버전에서 패키지 내용이 바뀌면 1씩 증가

%{!?app_ver:%global app_ver 1.2.0}
%{!?rel:%global rel 1}
%global major      1
# build-rpm.sh 가 Source0 옆의 <URL>.sha256 (packaging/dist.sh 가 만들어 릴리즈에 올림)을 받아 비교
%global source_checksum sha256
%global gh_repo    bylee5/dbaagent
%global upstream   dba-agent
%global prefix_dir /opt/dba-agent
%global conf_dir   %{_sysconfdir}/dba-agent
%global svc        dba-agent

%ifarch x86_64
%global go_arch    amd64
%endif
%ifarch aarch64
%global go_arch    arm64
%endif
%global tarname    %{upstream}-%{app_ver}.linux-%{go_arch}

# 저장소 ID 끝 숫자(메이저)와 버전이 맞아야 한다: %{upstream}%{major} 에는 %{major}.x 만.
# spec 을 읽을 때 검사하므로 소스를 받기 전에 멈춘다. 새 메이저는 새 저장소와 spec 으로.
%{lua:
local v, m = rpm.expand("%{app_ver}"), rpm.expand("%{major}")
if v:sub(1, #m + 1) ~= m .. "." then
  error("app_ver " .. v .. ": " .. rpm.expand("%{upstream}") .. m .. " 저장소에는 " .. m .. ".x 만 넣습니다", 0)
end
}

# --- 미리 빌드된 바이너리 처리 ---
%global debug_package     %{nil}
%global __os_install_post %{nil}
%global _binary_payload   w3.zstdio
%global _build_id_links   none

Name:           dba-agent
Epoch:          2
Version:        %{app_ver}
Release:        %{rel}%{?dist}
Summary:        DBA agent: installs, updates and backs up databases on this server
License:        Proprietary
URL:            https://github.com/%{gh_repo}
Source0:        https://github.com/%{gh_repo}/releases/download/v%{app_ver}/%{tarname}.tar.gz
ExclusiveArch:  x86_64 aarch64

%description
dba-agent %{app_ver}. Enrolls with dba-controller (mTLS), runs install, update,
backup and restore jobs, and escrows the DB credentials it creates.
Config: %{conf_dir}/agent.yaml, service: %{svc}.service

%prep
%setup -q -n %{tarname}

%build
# 미리 빌드된 바이너리이므로 빌드 단계 없음

%install
install -D -m 0755 %{upstream} %{buildroot}%{prefix_dir}/%{upstream}
install -d %{buildroot}/usr/local/bin
ln -s ../../..%{prefix_dir}/%{upstream} %{buildroot}/usr/local/bin/%{upstream}
install -D -m 0644 dba-agent.service %{buildroot}%{_unitdir}/%{svc}.service
install -D -m 0600 agent.yaml.example %{buildroot}%{conf_dir}/agent.yaml
install -d -m 0700 %{buildroot}%{conf_dir}/secrets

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
/usr/local/bin/%{upstream}
%{_unitdir}/%{svc}.service
%dir %attr(0755,root,root) %{conf_dir}
%config(noreplace) %attr(0600,root,root) %{conf_dir}/agent.yaml
%dir %attr(0700,root,root) %{conf_dir}/secrets

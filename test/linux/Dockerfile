# AL2023 with systemd and the tools to build, sign and serve a test yum repository.
# Used by test/linux/run.sh; not shipped.
FROM amazonlinux:2023
RUN dnf -y -q --allowerasing install systemd procps-ng shadow-utils util-linux sudo findutils \
      rpm-build rpm-sign createrepo_c gnupg2 python3 tar gzip && dnf clean all
RUN systemctl mask systemd-logind.service getty.target console-getty.service systemd-udevd.service \
      systemd-networkd-wait-online.service
STOPSIGNAL SIGRTMIN+3
CMD ["/usr/lib/systemd/systemd"]

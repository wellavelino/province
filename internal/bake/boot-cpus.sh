# province bake: boot-cpus
# A VM with more than one vCPU boots about twice as slowly to its incus
# agent on a nested-KVM host as one with a single vCPU, and stays slow
# for the rest of the boot. The image boots on CPU 0 alone (maxcpus=1)
# and province-cpus-online brings the other vCPUs online once the agent
# is up, so the bootstrap gets them all. With one vCPU it has nothing to
# do. province checks, after the bootstrap, that every vCPU is online.
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
if ! command -v update-grub >/dev/null; then
  printf 'province-bake: no update-grub: the image boots with every vCPU online\n' >&2
  exit 0
fi
cat >/usr/local/sbin/province-cpus-online <<'EOF'
#!/bin/sh
# Brings online the vCPUs that maxcpus=1 kept offline at boot.
for f in /sys/devices/system/cpu/cpu[0-9]*/online; do
  [ "$(cat "$f")" = 1 ] || echo 1 >"$f"
done
EOF
chmod 755 /usr/local/sbin/province-cpus-online
# Wanted by the agent alone: pulled in by the default target as well, it
# ran before the agent was up, and the boot was as slow as with every
# vCPU online.
cat >/etc/systemd/system/province-cpus-online.service <<'EOF'
[Unit]
Description=Bring online the vCPUs kept offline at boot (maxcpus=1)
DefaultDependencies=no
After=incus-agent.service

[Service]
Type=oneshot
ExecStart=/usr/local/sbin/province-cpus-online

[Install]
WantedBy=incus-agent.service
EOF
systemctl enable province-cpus-online.service
cat >/etc/default/grub.d/90-province-boot-cpus.cfg <<'EOF'
GRUB_TIMEOUT=0
GRUB_TIMEOUT_STYLE=hidden
GRUB_CMDLINE_LINUX_DEFAULT="$GRUB_CMDLINE_LINUX_DEFAULT maxcpus=1"
EOF
update-grub

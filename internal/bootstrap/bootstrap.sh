#!/usr/bin/env bash
# province bootstrap. Runs as root inside a new guest (container or VM) through
# `pct exec <vmid> -- bash -s` or `incus exec`; province prepends shell-quoted P_* and
# TS_AUTHKEY assignments on stdin. Safe to re-run. TS_AUTHKEY is empty when
# province found the guest already on the tailnet: a joined node never gets
# the key again. The key is unset right after `tailscale up`, before Docker
# or anything else is installed.
# Everything goes to stderr except the final PROVINCE_TS_IP=<ip> line.
# The operator's ssh may forward a locale the fresh guest lacks; use one
# that always exists so no tool warns about setlocale.
export LC_ALL=C.UTF-8 LANG=C.UTF-8
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export HOME=/root
export DEBIAN_FRONTEND=noninteractive
KEYFILE=/run/province.authkey
LOCALE_GEN=/etc/locale.gen
SSH_HOST_KEY=/etc/ssh/ssh_host_ed25519_key
# The unit a baked image makes its SSH host keys with at boot
# (internal/bake, scripts/incus-bake-image.sh).
SSH_KEYGEN_UNIT=province-ssh-hostkeys.service
# One file of each base package (openssh-server, curl, sudo,
# ca-certificates): all there, bootstrap skips dpkg.
BASE_FILES=(/usr/sbin/sshd /usr/bin/curl /usr/bin/sudo /etc/ssl/certs/ca-certificates.crt)
LOCALE_GEN_BIN=/usr/sbin/locale-gen
TAILSCALED_DEFAULTS=/etc/default/tailscaled
TUN_DEV=/dev/net/tun
APT_UPDATED=0
# Seconds a joined guest (no key sent) waits for tailscaled, just
# restarted, to report its address.
TS_IP_WAIT=30
# Docker's own init (tini), a static binary: the --docker check runs it
# as a one-file image, so it needs no registry.
DOCKER_INIT=/usr/libexec/docker/docker-init
CHECK_IMAGE=province-docker-check:latest

log() { printf 'province-bootstrap: %s\n' "$*" >&2; }

check_inputs() {
  : "${P_USER:?}" "${P_KEYS:?}" "${P_HOSTNAME:?}" "${P_TAG:?}" "${P_TUN:?}" "${P_DOCKER:?}" "${P_TS_SSH:?}"
  : "${P_LOCALES?}" # may be empty
  : "${TS_AUTHKEY?}" # empty when the guest is already on the tailnet
}

wait_network() {
  # On a baked image with base packages, Tailscale (and Docker, if needed)
  # already installed, skip probing deb.debian.org: tailscale up handles
  # waiting for network connectivity itself.
  if have_files "${BASE_FILES[@]}" && command -v tailscale >/dev/null 2>&1; then
    if [ "${P_DOCKER:-0}" != 1 ] || command -v docker >/dev/null 2>&1; then
      return 0
    fi
  fi
  local tries=0
  while [ "$tries" -lt 600 ]; do
    if getent hosts deb.debian.org >/dev/null 2>&1; then
      return 0
    fi
    tries=$((tries + 1))
    sleep 0.2
  done
  log "no DNS after 120 s (getent hosts deb.debian.org failed)"
  return 1
}

# apt_install installs the packages (one per argument) not installed yet,
# so a guest from a pre-baked image skips apt entirely.
apt_install() {
  local -a missing=()
  local p
  for p in "$@"; do
    if ! grep -q 'install ok installed' <<<"$(dpkg-query -W -f='${Status}' "$p" 2>/dev/null)"; then
      missing+=("$p")
    fi
  done
  if [ "${#missing[@]}" -eq 0 ]; then
    return 0
  fi
  log "installing packages: ${missing[*]}"
  if [ "$APT_UPDATED" = 0 ]; then
    apt-get update -q
    APT_UPDATED=1
  fi
  apt-get install -y -q "${missing[@]}"
}

# have_files reports whether every path given exists: a cheap check
# before dpkg-query, which costs up to half a second each on a booting
# guest.
have_files() {
  local f
  for f in "$@"; do
    if [ ! -e "$f" ]; then
      return 1
    fi
  done
}

install_base() {
  if ! have_files "${BASE_FILES[@]}"; then
    apt_install curl ca-certificates sudo openssh-server
  fi
  # A baked image ships without host keys, so every clone gets its own:
  # its keygen unit makes them at boot, before ssh starts.
  local baked=0
  if systemctl is-enabled --quiet "$SSH_KEYGEN_UNIT" 2>/dev/null; then
    baked=1
  fi
  if [ ! -e "$SSH_HOST_KEY" ]; then
    if [ "$baked" = 1 ]; then
      # Still booting: join the boot's job (or run the unit) instead of
      # racing it with a second ssh-keygen.
      systemctl start "$SSH_KEYGEN_UNIT"
    else
      log "generating SSH host key"
      ssh-keygen -t ed25519 -f "$SSH_HOST_KEY" -N ""
      # Without keys, ssh failed at boot until systemd's start limit
      # stopped it; clear that so it can start now.
      systemctl reset-failed ssh.service 2>/dev/null || true
      if systemctl is-active --quiet ssh; then
        systemctl restart ssh
      fi
    fi
  fi
  if systemctl is-active --quiet ssh || systemctl is-active --quiet ssh.socket; then
    return 0
  fi
  # A booting guest from a baked image has ssh's start queued: the boot
  # starts it, with keys, without bootstrap waiting for it.
  if [ "$baked" = 1 ] && [ -n "$(systemctl list-jobs --no-legend ssh.service 2>/dev/null)" ]; then
    return 0
  fi
  systemctl enable --now ssh
}

# setup_locales generates the locales operators' ssh clients forward
# (P_LOCALES, one per line), so interactive logins have them. Idempotent.
setup_locales() {
  local loc need=0
  if [ -z "$P_LOCALES" ]; then
    return 0
  fi
  if ! have_files "$LOCALE_GEN_BIN"; then
    apt_install locales
  fi
  touch "$LOCALE_GEN"
  while IFS= read -r loc; do
    if [ -z "$loc" ]; then
      continue
    fi
    if ! grep -qx "$loc UTF-8" "$LOCALE_GEN"; then
      if grep -qx "# *$loc UTF-8" "$LOCALE_GEN"; then
        sed -i "s|^# *$loc UTF-8\$|$loc UTF-8|" "$LOCALE_GEN"
      else
        printf '%s UTF-8\n' "$loc" >>"$LOCALE_GEN"
      fi
    fi
    # locale -a lists en_US.UTF-8 as en_US.utf8.
    if ! grep -qix "${loc%%.*}.utf8" < <(locale -a 2>/dev/null); then
      need=1
    fi
  done <<<"$P_LOCALES"
  if [ "$need" = 1 ]; then
    log "generating locales"
    locale-gen
  fi
}

setup_user() {
  local home sudoers
  if ! id -u "$P_USER" >/dev/null 2>&1; then
    log "creating user $P_USER"
    useradd -m -s /bin/bash "$P_USER"
  fi
  sudoers="/etc/sudoers.d/90-province-$P_USER"
  printf '%s ALL=(ALL) NOPASSWD:ALL\n' "$P_USER" >"$sudoers.tmp"
  chmod 0440 "$sudoers.tmp"
  visudo -cf "$sudoers.tmp" >/dev/null
  mv -f "$sudoers.tmp" "$sudoers"
  home=$(getent passwd "$P_USER" | cut -d: -f6)
  install -d -m 0700 -o "$P_USER" -g "$P_USER" "$home/.ssh"
  printf '%s\n' "$P_KEYS" >"$home/.ssh/authorized_keys"
  chown "$P_USER:$P_USER" "$home/.ssh/authorized_keys"
  chmod 0600 "$home/.ssh/authorized_keys"
}

docker_package() {
  if ! command -v docker >/dev/null 2>&1; then
    log "installing Docker"
    curl -fsSL https://get.docker.com | sh
  fi
}

install_docker() {
  if [ "$P_DOCKER" != 1 ]; then
    return 0
  fi
  docker_package
  # A pre-baked image may carry Docker disabled, so guests without
  # --docker do not run it.
  if ! systemctl is-active --quiet docker.service; then
    systemctl enable --now docker.socket docker.service
  fi
  usermod -aG docker "$P_USER"
  if [ "${P_VM:-0}" != 1 ]; then
    check_docker
  fi
}

# check_docker runs one container, so an env whose Docker cannot run any
# fails its bootstrap instead of reporting success. Without docker-init
# (not Docker's own packages) there is nothing to run offline: it skips.
check_docker() {
  if [ ! -x "$DOCKER_INIT" ]; then
    log "skipping the Docker check: no $DOCKER_INIT to run"
    return 0
  fi
  local out rc=0
  tar -C "$(dirname "$DOCKER_INIT")" -ch "$(basename "$DOCKER_INIT")" | docker import - "$CHECK_IMAGE" >/dev/null
  out=$(docker run --rm "$CHECK_IMAGE" "/$(basename "$DOCKER_INIT")" --version 2>&1) || rc=$?
  docker rmi "$CHECK_IMAGE" >/dev/null 2>&1 || true
  if [ "$rc" = 0 ]; then
    return 0
  fi
  log "Docker is installed but cannot run a container: $out"
  if grep -q ip_unprivileged_port_start <<<"$out"; then
    log "on Incus, this is its AppArmor profile for nested containers (lxc/incus#2623; Ubuntu 24.04's own incus 6.0.0 has it): upgrade Incus to 6.0.6 or later (6.19 or later outside the 6.0 LTS), stop and start the env's instance so it gets the new profile, then re-run \`province env create $P_HOSTNAME --apply\`; or destroy the env and create it as a VM (--kind vm), which has its own kernel"
  fi
  return 1
}

install_tailscale() {
  if ! command -v tailscale >/dev/null 2>&1; then
    log "installing Tailscale"
    curl -fsSL https://tailscale.com/install.sh | sh
  fi
  local flags='FLAGS="--tun=userspace-networking"'
  if [ "$P_TUN" = userspace ]; then
    if grep -qx "$flags" "$TAILSCALED_DEFAULTS" 2>/dev/null; then
      # Set up already (a pre-baked image): never restart it. On a booting
      # guest its start is queued; start joins that job instead of killing
      # the daemon the boot is starting.
      if ! systemctl is-active --quiet tailscaled; then
        if ! systemctl is-enabled --quiet tailscaled 2>/dev/null; then
          systemctl enable tailscaled
        fi
        systemctl start tailscaled
      fi
      return 0
    elif grep -q '^FLAGS=' "$TAILSCALED_DEFAULTS" 2>/dev/null; then
      sed -i "s|^FLAGS=.*|$flags|" "$TAILSCALED_DEFAULTS"
    else
      printf '%s\n' "$flags" >>"$TAILSCALED_DEFAULTS"
    fi
  elif [ ! -c "$TUN_DEV" ]; then
    log "tailscale.tun is device but /dev/net/tun is missing in the container"
    return 1
  else
    # Kernel /dev/net/tun: if userspace-networking is not configured (e.g. a
    # fresh install or a baked VM image), never restart a starting tailscaled.
    if ! grep -q 'userspace-networking' "$TAILSCALED_DEFAULTS" 2>/dev/null; then
      if ! systemctl is-active --quiet tailscaled; then
        if ! systemctl is-enabled --quiet tailscaled 2>/dev/null; then
          systemctl enable tailscaled
        fi
        systemctl start tailscaled
      fi
      return 0
    fi
    sed -i 's|^FLAGS=.*|FLAGS=""|' "$TAILSCALED_DEFAULTS"
  fi
  systemctl enable tailscaled
  systemctl restart tailscaled
}

join_tailnet() {
  local ssh=false
  local -a up_flags=()
  if [ "$P_TS_SSH" = 1 ]; then
    ssh=true
    up_flags+=(--ssh)
  fi
  # province sent no key because it saw the guest joined: give the
  # restarted daemon time to report the address. Never with a key, so a
  # guest that is not joined goes straight to `tailscale up`.
  local waited=0
  if [ -z "$TS_AUTHKEY" ]; then
    while [ "$waited" -lt "$TS_IP_WAIT" ] && ! tailscale ip -4 >/dev/null 2>&1; do
      waited=$((waited + 1))
      sleep 1
    done
  fi
  if tailscale ip -4 >/dev/null 2>&1; then
    log "already on the tailnet; setting Tailscale SSH to $ssh"
    # Bootstrap runs over `pct exec`, not the guest's SSH, so toggling
    # Tailscale SSH cannot cut this session.
    tailscale set --ssh="$ssh" --accept-risk=lose-ssh
    unset TS_AUTHKEY
    return 0
  fi
  if [ -z "$TS_AUTHKEY" ]; then
    log "not on the tailnet after $TS_IP_WAIT s and province sent no auth key (it saw the guest joined); re-run the bootstrap"
    return 1
  fi
  trap 'rm -f "$KEYFILE"' EXIT
  (umask 077 && printf '%s' "$TS_AUTHKEY" >"$KEYFILE")
  log "joining the tailnet as $P_HOSTNAME (Tailscale SSH: $ssh)"
  tailscale up --auth-key "file:$KEYFILE" --hostname "$P_HOSTNAME" --advertise-tags "$P_TAG" --timeout 120s --accept-risk=lose-ssh "${up_flags[@]}"
  rm -f "$KEYFILE"
  unset TS_AUTHKEY
}

report() {
  local ip dns=""
  ip=$(tailscale ip -4 | head -n 1)
  dns=$(tailscale status --json --peers=false 2>/dev/null | sed -n 's/.*"DNSName"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1 || true)
  printf 'PROVINCE_TS_IP=%s\n' "$ip" >&3
  if [ -n "$dns" ]; then
    printf 'PROVINCE_TS_DNS=%s\n' "$dns" >&3
  fi
}

main() {
  exec 3>&1 1>&2
  check_inputs
  wait_network
  install_base
  setup_locales
  setup_user
  install_tailscale
  # Join, and drop the key, before Docker's installer or any later step runs.
  join_tailnet
  install_docker
  report
}

main "$@" </dev/null

#!/usr/bin/env bash
# province identity reset. Runs as root, on stdin of `bash -s`, inside a copy
# of a running env before the copy may reach the network. The copy woke up
# with the original's Tailscale login, SSH host keys and machine ID; this
# removes them. The bootstrap that follows starts both services again and
# joins the tailnet with a new login.
# province opens the network only after the line PROVINCE_IDENTITY_RESET=1.
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export LC_ALL=C.UTF-8 HOME=/root
umask 022

log() { printf 'province-identity: %s\n' "$*" >&2; }

# online reports whether anything on the internet answers.
online() {
  curl -sk -o /dev/null --connect-timeout 3 --max-time 5 https://controlplane.tailscale.com/key?v=100 ||
    timeout 3 bash -c ': </dev/tcp/1.1.1.1/443' 2>/dev/null
}

# ended reports whether no thread of process $1 is left. The first one can have
# ended while others run.
ended() {
  local f stat
  for f in /proc/"$1"/task/[0-9]*/stat; do
    { read -r stat <"$f"; } 2>/dev/null || continue
    case ${stat##*) } in
      [ZX]*) ;;
      *) return 1 ;;
    esac
  done
}

# pids prints the processes named $1. The image may have no pgrep. One that has
# ended, and that its parent has not collected yet, does not count: no signal
# removes it.
pids() {
  local f stat name
  for f in /proc/[0-9]*/stat; do
    { read -r stat <"$f"; } 2>/dev/null || continue
    name=${stat#*(}
    name=${name%)*} # the name itself can hold a )
    if [ "$name" = "$1" ] && ! ended "${stat%% *}"; then echo "${stat%% *}"; fi
  done
}

# stop_all ends every process named $1 and fails if one is left.
stop_all() {
  local p i sig=TERM
  for i in $(seq 60); do
    p=$(pids "$1")
    if [ -z "$p" ]; then return 0; fi
    # Several pids, one word each.
    # shellcheck disable=SC2086
    kill -s "$sig" $p 2>/dev/null || true
    sleep 0.1
    if [ "$i" -ge 30 ]; then sig=KILL; fi
  done
  log "$1 does not stop"
  return 1
}

main() {
  if online; then
    log "this machine is online, so it may be using the original's login: not touching it"
    return 1
  fi
  # province-init starts neither service again until the bootstrap asks.
  rm -f /etc/province/ssh.on /etc/province/tailscaled.on
  sleep 0.6 # longer than province-init's pause between looking and starting
  stop_all tailscale
  stop_all tailscaled
  stop_all sshd
  stop_all sshd-session # newer OpenSSH: one per open connection
  rm -rf /var/lib/tailscale
  mkdir -m 0700 /var/lib/tailscale
  rm -f /etc/ssh/ssh_host_* /run/province.authkey
  ssh-keygen -A >&2
  tr -d - </proc/sys/kernel/random/uuid >/etc/machine-id
  rm -f /var/lib/dbus/machine-id
  echo PROVINCE_IDENTITY_RESET=1
}

main "$@" </dev/null

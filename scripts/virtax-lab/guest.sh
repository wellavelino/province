#!/bin/bash
# Runs as root inside a virtax oci machine (Debian), sent on stdin through
# `vx machine exec M --input -- bash -s -- <command>`. virtax's own init runs
# there, not systemd, so /usr/local/sbin/province-init keeps tailscaled and
# sshd running.
#   setup          install Tailscale and sshd; the public key is $P_KEY
#   counter        start the in-memory counter (task 2's proof)
#   show           print the identity and the counter, one KEY=value a line
#   join NAME      start `tailscale up`; prints JOINED=1 or LOGIN=<url>
#   reset          in a blocked copy: new SSH host keys, machine ID and an
#                  empty Tailscale state; the daemons stay held; prints RESET=1
#   release        let the daemons start again
#   probe ADDR     print PEER=1|0 (ADDR's port 22 answers) and ONLINE=1|0
#                  (anything on the internet answers)
# $P_LOGIN_SERVER and $P_AUTHKEY, both optional, are a control server other
# than Tailscale's and an auth key to join with instead of a login link.
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export HOME=/root LC_ALL=C.UTF-8 DEBIAN_FRONTEND=noninteractive
SOCK=/run/tailscale/tailscaled.sock
P_LOGIN_SERVER=${P_LOGIN_SERVER:-}
P_AUTHKEY=${P_AUTHKEY:-}
CONTROL=${P_LOGIN_SERVER:-https://controlplane.tailscale.com}
COUNTER_RE='^/bin/bash /usr/local/bin/province-counter'

log() { printf 'guest: %s\n' "$*" >&2; }

write_init() {
  cat >/usr/local/sbin/province-init.tmp <<'INIT'
#!/bin/bash
# Keeps tailscaled and sshd running without systemd. While the hold file
# exists neither is started.
mkdir -p /run/province /run/tailscale /var/lib/tailscale
install -d -m 0755 /run/sshd # sshd refuses a group-writable one
rm -f /run/province/hold
keep() {
  while :; do
    if [ -e /run/province/hold ]; then
      sleep 0.2
    else
      "$@" >>"/var/log/${1##*/}.log" 2>&1
      sleep 1
    fi
  done
}
keep /usr/sbin/tailscaled --tun=userspace-networking --state=/var/lib/tailscale/tailscaled.state --socket=/run/tailscale/tailscaled.sock &
keep /usr/sbin/sshd -D &
wait
INIT
  chmod 0755 /usr/local/sbin/province-init.tmp
  mv /usr/local/sbin/province-init.tmp /usr/local/sbin/province-init
}

new_machine_id() {
  tr -d - </proc/sys/kernel/random/uuid >/etc/machine-id
  rm -f /var/lib/dbus/machine-id
}

setup() {
  : "${P_KEY:?}"
  apt-get update -q
  apt-get install -y -q curl ca-certificates openssh-server procps jq
  if ! command -v tailscale >/dev/null; then
    curl -fsSL https://tailscale.com/install.sh | sh
  fi
  ssh-keygen -A >&2
  [ -s /etc/machine-id ] || new_machine_id
  install -d -m 0700 /root/.ssh
  printf '%s\n' "$P_KEY" >/root/.ssh/authorized_keys
  chmod 0600 /root/.ssh/authorized_keys
  # The machine's main command waits for this file, then becomes it.
  write_init
  wait_socket
}

wait_socket() {
  local i
  for i in $(seq 60); do
    if tailscale --socket="$SOCK" status --json >/dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  log "tailscaled does not answer after $((i / 2)) s; see /var/log/tailscaled.log"
  return 1
}

# counter holds a random token and a count in its memory only, and writes
# them out when asked with USR1.
counter() {
  cat >/usr/local/bin/province-counter <<'COUNTER'
#!/bin/bash
token=$(tr -d - </proc/sys/kernel/random/uuid)
n=0
trap 'printf "TOKEN=%s\nCOUNT=%s\n" "$token" "$n" >/run/province/counter.tmp; mv /run/province/counter.tmp /run/province/counter' USR1
while :; do n=$((n + 1)); sleep 0.2; done
COUNTER
  chmod 0755 /usr/local/bin/province-counter
  if pgrep -f "$COUNTER_RE" >/dev/null; then
    log "the counter already runs"
    return 0
  fi
  setsid /usr/local/bin/province-counter </dev/null >/dev/null 2>&1 &
}

show() {
  local pid
  printf 'HOSTNAME=%s\n' "$(cat /proc/sys/kernel/hostname)"
  printf 'MACHINE_ID=%s\n' "$(cat /etc/machine-id)"
  printf 'SSH_KEY=%s\n' "$(ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub | cut -d' ' -f2)"
  printf 'ADDR=%s\n' "$(hostname -I | cut -d' ' -f1)"
  printf 'TS_IP=%s\n' "$(tailscale --socket="$SOCK" ip -4 2>/dev/null | head -n 1 || true)"
  tailscale --socket="$SOCK" status --json --peers=false |
    jq -r '"TS_STATE=\(.BackendState)", "TS_ID=\(.Self.ID // "")", "TS_ONLINE=\(.BackendState == "Running" and .Self.Online == true)"'
  if pid=$(pgrep -o -f "$COUNTER_RE"); then
    rm -f /run/province/counter
    kill -USR1 "$pid"
    for _ in $(seq 50); do
      if [ -e /run/province/counter ]; then break; fi
      sleep 0.1
    done
    cat /run/province/counter
  fi
}

join() {
  local url out=/run/province/up.log
  local -a args=(--hostname "$1")
  if [ -n "$P_LOGIN_SERVER" ]; then args+=(--login-server "$P_LOGIN_SERVER"); fi
  if [ -n "$P_AUTHKEY" ]; then
    (umask 077 && printf '%s' "$P_AUTHKEY" >/run/province/authkey)
    args+=(--auth-key file:/run/province/authkey)
  fi
  wait_socket
  if tailscale --socket="$SOCK" ip -4 >/dev/null 2>&1; then rm -f /run/province/authkey; echo JOINED=1; return 0; fi
  pkill -x tailscale || true
  : >"$out"
  setsid tailscale --socket="$SOCK" up "${args[@]}" </dev/null >"$out" 2>&1 &
  for _ in $(seq 120); do
    if tailscale --socket="$SOCK" ip -4 >/dev/null 2>&1; then rm -f /run/province/authkey; echo JOINED=1; return 0; fi
    url=$(grep -o 'https://login\.tailscale\.com/[A-Za-z0-9/]*' "$out" | head -n 1 || true)
    if [ -n "$url" ]; then printf 'LOGIN=%s\n' "$url"; return 0; fi
    sleep 0.5
  done
  rm -f /run/province/authkey
  log "neither joined nor got a login link after 60 s"
  cat "$out" >&2
  return 1
}

stop_all() {
  pkill -x "$1" || true
  for _ in $(seq 50); do
    if ! pgrep -x "$1" >/dev/null; then return 0; fi
    sleep 0.1
  done
  pkill -KILL -x "$1" || true
  sleep 0.2
  ! pgrep -x "$1" >/dev/null
}

reset() {
  # A copy is reset only while blocked. An online machine is the original,
  # or a copy that may already be using the original's login.
  if online; then
    log "this machine is online: refusing to reset it"
    return 1
  fi
  mkdir -p /run/province
  touch /run/province/hold
  stop_all tailscale
  stop_all tailscaled
  stop_all sshd
  rm -rf /var/lib/tailscale
  mkdir -m 0700 /var/lib/tailscale
  rm -f /etc/ssh/ssh_host_*
  ssh-keygen -A >&2
  new_machine_id
  # The caller opens the network only on this line, not on an exit status.
  echo RESET=1
}

release() {
  rm -f /run/province/hold
  wait_socket
}

# online reports whether anything on the internet answers. Certificates are
# not checked and an address is tried too: a TLS or DNS fault is not "offline".
online() {
  curl -sk -o /dev/null --connect-timeout 3 --max-time 5 "$CONTROL/key?v=100" ||
    timeout 3 bash -c ': </dev/tcp/1.1.1.1/443' 2>/dev/null
}

probe() {
  if timeout 5 bash -c ": </dev/tcp/$1/22" 2>/dev/null; then echo PEER=1; else echo PEER=0; fi
  if online; then echo ONLINE=1; else echo ONLINE=0; fi
}

case "${1:-}" in
  setup | counter | show | reset | release) "$1" ;;
  join) join "${2:?name}" ;;
  probe) probe "${2:?address}" ;;
  *) log "unknown command: ${1:-}"; exit 2 ;;
esac

# Runs before bootstrap.sh in a virtax machine, which has virtax's own init
# and no systemd. It installs province-init, which keeps sshd and tailscaled
# running, and defines a systemctl function that bootstrap.sh then uses.
# The machine's main command waits for province-init and becomes it, so both
# services come back when the machine is started again.
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
umask 022 # else the service files may be writable by any user

# A run that was cut off can leave dpkg half done, and apt then refuses to
# work. apt looks for the same files. The script itself is on stdin.
if compgen -G '/var/lib/dpkg/updates/[0-9]*' >/dev/null; then
  echo "province-bootstrap: finishing an interrupted package installation" >&2
  DEBIAN_FRONTEND=noninteractive dpkg --configure -a </dev/null >&2 || exit 1
fi

# A service runs once /etc/province/<name>.on exists.
mkdir -p /etc/province /run/province || exit 1
cat >/usr/local/sbin/province-init.new <<'INIT' || exit 1
#!/bin/bash
# Written by province. Keeps this machine's services running.
umask 022
mkdir -p /run/province /run/tailscale /var/lib/tailscale
# sshd refuses a privilege separation directory others can write to.
install -d -m 0755 /run/sshd
rm -f /run/province/*.pid

run_ssh() { exec /usr/sbin/sshd -D; }
run_tailscaled() {
  PORT=0 FLAGS=
  if [ -r /etc/default/tailscaled ]; then . /etc/default/tailscaled; fi
  # FLAGS holds several words, as in tailscaled's systemd unit.
  # shellcheck disable=SC2086
  exec /usr/sbin/tailscaled --state=/var/lib/tailscale/tailscaled.state \
    --socket=/run/tailscale/tailscaled.sock --port="$PORT" $FLAGS
}
keep() {
  while :; do
    if [ -e "/etc/province/$1.on" ]; then
      "run_$1" >>"/var/log/$1.log" 2>&1 &
      echo "$!" >"/run/province/$1.pid"
      wait "$!"
      rm -f "/run/province/$1.pid"
    fi
    sleep 0.5
  done
}
keep ssh &
keep tailscaled &
wait
INIT
chmod 0755 /usr/local/sbin/province-init.new || exit 1
mv -f /usr/local/sbin/province-init.new /usr/local/sbin/province-init || exit 1

svc_pid() {
  local pid
  pid=$(cat "/run/province/$1.pid" 2>/dev/null) && [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null && echo "$pid"
}

# svc_start enables service $1 and waits until it runs with a pid other than
# $2 and keeps that pid (a service that fails at once gets a new one), and, for tailscaled, until it answers (its systemd unit does the same).
svc_start() {
  local pid last=''
  touch "/etc/province/$1.on"
  for _ in $(seq 150); do
    if pid=$(svc_pid "$1") && [ "$pid" != "${2:-}" ]; then
      if [ "$pid" = "$last" ] && { [ "$1" != tailscaled ] || tailscale status --json >/dev/null 2>&1; }; then
        return 0
      fi
      last=$pid
    fi
    sleep 0.2
  done
  echo "province-bootstrap: $1 did not start; the end of its log:" >&2
  tail -n 15 "/var/log/$1.log" >&2 || true
  return 1
}

# systemctl covers the calls bootstrap.sh makes, for ssh and tailscaled. Any
# other unit is reported as not there.
systemctl() {
  local arg verb='' unit='' old
  for arg in "$@"; do
    case "$arg" in
      -*) ;;
      *) if [ -z "$verb" ]; then verb=$arg; else unit=${arg%.service}; fi ;;
    esac
  done
  case "$unit" in
    ssh | tailscaled) ;;
    *) return 1 ;;
  esac
  case "$verb" in
    is-active) svc_pid "$unit" >/dev/null ;;
    is-enabled) [ -e "/etc/province/$unit.on" ] ;;
    enable | start) svc_start "$unit" ;;
    restart)
      old=$(svc_pid "$unit" || true)
      if [ -n "$old" ]; then kill "$old" || true; fi
      svc_start "$unit" "$old"
      ;;
    *) return 1 ;;
  esac
}

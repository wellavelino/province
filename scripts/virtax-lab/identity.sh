#!/bin/bash
# Tasks 1 to 3 of the hackathon plan, by hand, on a test virtax cluster. Run
# it where `vx` works. Needs jq, and guest.sh beside it.
#   identity.sh original <ssh public key file>   task 1: canary, then join
#   identity.sh join                             get a new login link for it
#   identity.sh copy                             task 2: copy it, blocked
#   identity.sh identity                         task 3: new identity, join
#   identity.sh compare                          task 3: check both machines
#   identity.sh down                             remove everything it made
# A machine joins with a login link that a person opens. For an unattended run
# against a test control server, set LAB_LOGIN_SERVER (a URL the machines reach
# only through the internet side) and LAB_AUTHKEY_FILE.
set -euo pipefail
HERE=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
S=$HERE/.state
A=province-lab-a
B=province-lab-b
C=province-lab-canary
umask 077
mkdir -p "$S"

log() { printf 'lab: %s\n' "$*" >&2; }
die() { log "$*"; exit 1; }
# An id file that is missing or empty means the thing does not exist.
has() { [ -s "$S/$1" ]; }
id_of() { has "$1" || die "no $1 yet: run the earlier step"; cat "$S/$1"; }
forget() { : >"$S/$1"; }
fresh() {
  local f
  for f in "$@"; do
    if has "$f"; then die "$f exists already: run 'identity.sh down' first"; fi
  done
}
val() { sed -n "s/^$2=//p" "$S/$1.show"; }

# guest M COMMAND... runs guest.sh in machine M. Settings travel on stdin.
guest() {
  local m=$1 authkey=
  shift
  if [ "$1" = join ] && [ -n "${LAB_AUTHKEY_FILE:-}" ]; then authkey=$(cat "$LAB_AUTHKEY_FILE"); fi
  {
    printf 'P_KEY=%q\nP_LOGIN_SERVER=%q\nP_AUTHKEY=%q\n' "${KEY:-}" "${LAB_LOGIN_SERVER:-}" "$authkey"
    cat "$HERE/guest.sh"
  } | vx machine exec "$m" --input -- bash -s -- "$@"
}
snap() { local m; m=$(id_of "$1"); guest "$m" show >"$S/$1.show"; }

# answers waits until machine M runs commands, or fails after 60 tries.
answers() {
  for _ in $(seq 60); do
    if vx machine exec "$1" --timeout 10s -- true >/dev/null 2>&1; then return 0; fi
    sleep 1
  done
  log "machine $1 does not run commands"
  return 1
}

# halt M WHY stops a machine that may be online with the wrong login, then dies.
halt() {
  if vx machine stop "$1" --force --wait; then die "FAIL: $2; it is stopped"; fi
  die "FAIL: $2; it could NOT be stopped: stop machine $1 by hand"
}

# capture NAME records the point as NAME and waits until it can be copied.
capture() {
  local m p out rc
  m=$(id_of machine-a)
  # 4: refused for the moment, nothing was made. Any other failure is final.
  for _ in 1 2 3 4 5; do
    rc=0
    out=$(vx machine capture "$m" --name "province-lab-$1" --json) || rc=$?
    [ "$rc" = 4 ] || break
    sleep 3
  done
  [ "$rc" = 0 ] || die "capture failed (exit $rc)"
  p=$(jq -er .id <<<"$out")
  echo "$p" >"$S/$1"
  vx point wait "$p"
}

# start_blocked POINT NAME SUFFIX starts a copy of POINT with no internet and
# records its disk and machine as disk-SUFFIX and machine-SUFFIX.
start_blocked() {
  local point boot disk m
  point=$(id_of "$1")
  boot=$(vx point get "$point" --json | jq -er '.disks[] | select(.name == "boot") | .disk')
  disk=$(vx disk copy "$boot" --name "$2-boot" --json | jq -er .id)
  echo "$disk" >"$S/disk-$3"
  vx disk wait "$disk"
  # Without --wait, so that the id is recorded before anything can fail.
  m=$(vx machine create "$disk" --point "$point" --name "$2" --net "eth0=$(id_of net)" --egress eth0=none --json | jq -er .id)
  echo "$m" >"$S/machine-$3"
}

# blocked SUFFIX passes only if the machine's network works (it reaches the
# original's sshd on the private network) while the internet never answers, in
# five tries. Any doubt stops the machine.
blocked() {
  local m addr out up=0
  m=$(id_of "machine-$1")
  addr=$(val machine-a ADDR)
  [ -n "$addr" ] || halt "$m" "the original's private address is unknown"
  answers "$m" || halt "$m" "machine $1 never ran a command"
  for _ in $(seq 5); do
    out=$(guest "$m" probe "$addr" || true)
    case "$out" in
      $'PEER=1\nONLINE=0') up=$((up + 1)) ;;
      # The network may still be coming up; that proves nothing yet.
      $'PEER=0\nONLINE=0') ;;
      *) halt "$m" "machine $1 is online, or the probe failed ($out)" ;;
    esac
    sleep 3
  done
  if [ "$up" -lt 3 ]; then
    halt "$m" "machine $1 hardly reached the original either, so the block is unproven"
  fi
  out=$(guest "$(id_of machine-a)" probe "$addr" || true)
  [ "$out" = $'PEER=1\nONLINE=1' ] ||
    halt "$m" "the original is offline too, so the check proves nothing ($out)"
}

# drop SUFFIX removes a machine with its disks, whatever state it is in.
drop() {
  local m rc=0
  if has "machine-$1"; then
    m=$(cat "$S/machine-$1")
    vx machine stop "$m" --force --wait || true
    vx machine remove "$m" --disks all || rc=$?
    # 3: not found, so it is gone already; its disk may not be.
    case "$rc" in
      0) forget "machine-$1"; forget "disk-$1" ;;
      3) forget "machine-$1" ;;
      *) log "machine $1 ($m) was not removed"; return 1 ;;
    esac
  fi
  gone "disk-$1" vx disk remove
}

# gone FILE COMMAND... removes the thing whose id FILE holds.
gone() {
  local f=$1 rc=0
  shift
  has "$f" || return 0
  "$@" "$(cat "$S/$f")" || rc=$?
  case "$rc" in
    0 | 3) forget "$f" ;;
    *) log "$f ($(cat "$S/$f")) was not removed"; return 1 ;;
  esac
}

original() {
  local net disk m
  fresh net disk-a machine-a point-canary disk-canary machine-canary
  forget canary-passed
  net=$(vx network create --name province-lab --json | jq -er .id)
  echo "$net" >"$S/net"
  disk=$(vx disk from-image docker.io/library/debian:13 --name "$A-boot" --json | jq -er .id)
  echo "$disk" >"$S/disk-a"
  vx disk wait "$disk"
  # The main command waits for guest.sh to install the supervisor.
  m=$(vx machine create "$disk" --name "$A" --memory 768M --net "eth0=$net" --json -- \
    /bin/bash -c 'until [ -x /usr/local/sbin/province-init ]; do sleep 0.5; done; exec /usr/local/sbin/province-init' | jq -er .id)
  echo "$m" >"$S/machine-a"
  answers "$m" || die "the original did not start"
  guest "$m" setup
  guest "$m" counter
  snap machine-a
  [ -n "$(val machine-a TOKEN)" ] || die "the counter did not outlive the exec that started it"
  # Prove that a copy starts blocked while there is no login to leak.
  log "canary: copying the machine before it has a login"
  capture point-canary
  start_blocked point-canary "$C" canary
  blocked canary
  echo ok >"$S/canary-passed"
  echo "PASS canary: a copy starts with its internet blocked"
  # 'down' tries again whatever is left here.
  drop canary || true
  gone point-canary vx point remove || true
  join
}

join() {
  has canary-passed || die "the canary has not passed: run 'original' first"
  guest "$(id_of machine-a)" join "$A"
}

copy() {
  has canary-passed || die "the canary has not passed: run 'original' first"
  fresh point disk-b machine-b
  snap machine-a
  [ "$(val machine-a TS_ONLINE)" = true ] || die "$A is not online in the tailnet: open its login link first"
  [ -n "$(val machine-a TOKEN)" ] || die "the original's counter does not run"
  cp "$S/machine-a.show" "$S/base.show"
  capture point
  forget reset-b
  # The copy wakes with the original's login, so it must start blocked.
  start_blocked point "$B" b
  blocked b
  snap machine-b
  [ "$(val base TOKEN)" = "$(val machine-b TOKEN)" ] || die "FAIL task 2: the copy lost its memory"
  [ "$(val machine-b COUNT)" -gt "$(val base COUNT)" ] || die "FAIL task 2: the copy's counter did not go on"
  echo "PASS task 2: the copy kept its memory and is offline"
}

identity() {
  local b
  b=$(id_of machine-b)
  # Once reset, a rerun goes on from there: the copy may be online by then.
  if ! has reset-b; then
    [ "$(guest "$b" reset)" = RESET=1 ] ||
      halt "$b" "the reset of the copy is not confirmed"
    echo ok >"$S/reset-b"
  fi
  vx machine egress "$b" eth0 --all
  guest "$b" release
  guest "$b" join "$B"
}

compare() {
  local k a b bad=0
  has base.show || die "no baseline: run 'copy' first"
  snap machine-a
  snap machine-b
  for k in HOSTNAME MACHINE_ID SSH_KEY TS_IP TS_ID; do
    a=$(val machine-a "$k")
    b=$(val machine-b "$k")
    printf '%-11s %s | %s\n' "$k" "$a" "$b"
    if [ -z "$a" ] || [ -z "$b" ] || [ "$a" = "$b" ]; then log "$k is missing or the same"; bad=1; fi
    if [ "$a" != "$(val base "$k")" ]; then log "the original's $k changed"; bad=1; fi
  done
  for k in machine-a machine-b; do
    if [ "$(val "$k" TS_ONLINE)" != true ]; then log "$k is not online in the tailnet"; bad=1; fi
    if [ -z "$(val base TOKEN)" ] || [ "$(val "$k" TOKEN)" != "$(val base TOKEN)" ]; then log "$k's counter is not the original one"; bad=1; fi
    if [ "$(val "$k" COUNT)" -le "$(val base COUNT)" ]; then log "$k's counter stopped"; bad=1; fi
  done
  [ "$bad" = 0 ] || die "FAIL task 3"
  echo "PASS task 3 inside the machines; now SSH to both addresses"
}

down() {
  local f bad=0
  # The copy logs out only once it has a login of its own: before that it
  # holds the original's.
  for f in b a; do
    if has "machine-$f" && { [ "$f" = a ] || has reset-b; }; then
      vx machine exec "$(cat "$S/machine-$f")" --timeout 20s -- tailscale --socket=/run/tailscale/tailscaled.sock logout ||
        log "machine $f: logout failed"
    fi
  done
  for f in canary b a; do drop "$f" || bad=1; done
  gone point-canary vx point remove || bad=1
  gone point vx point remove || bad=1
  gone net vx network remove || bad=1
  for f in canary-passed reset-b base.show; do forget "$f"; done
  log "delete $A and $B in the Tailscale admin console if they are still listed"
  [ "$bad" = 0 ] || die "some things were not removed: run down again"
}

KEY=
case "${1:-}" in
  original)
    [ -n "${2:-}" ] || die "usage: identity.sh original <ssh public key file>"
    KEY=$(cat "$2")
    original
    ;;
  join | copy | identity | compare | down) "$1" ;;
  *) sed -n '2,13p' "${BASH_SOURCE[0]}" >&2; exit 2 ;;
esac

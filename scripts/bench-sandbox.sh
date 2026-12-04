#!/usr/bin/env bash
# A throwaway Incus server inside a privileged Docker container, for
# scripts/bench-incus.sh. Run it on a Linux machine with Docker and KVM
# (nested KVM is fine). Nothing is installed on that machine; `down`
# removes the container and everything in it (VMs, images, ACLs).
#
#   bench-sandbox.sh up [--memory 10g] [--secrets-stdin]
#       Start the container, install Incus, QEMU and nftables, start
#       incusd and `incus admin init --minimal`. With --secrets-stdin,
#       read TS_AUTHKEY=... and TS_API_KEY=... lines (TS_TAG=... too) from
#       stdin into a 0600 file in the container; keys never go on a
#       command line.
#   bench-sandbox.sh push FILE [NAME]
#       Copy a static binary (province, tofu) into /usr/local/bin, as NAME.
#       Push two province builds under different names to compare them.
#   bench-sandbox.sh run [bench-incus.sh args...]
#       Run bench-incus.sh in the container with the keys; output goes to
#       /root/out there (use --out /root/out/NAME.jsonl).
#   bench-sandbox.sh exec CMD...
#       Run a command in the container (PATH includes Incus' tools).
#   bench-sandbox.sh fetch DIR
#       Copy /root/out from the container to DIR.
#   bench-sandbox.sh down
#       Delete leftover tailnet nodes of this sandbox's runs (the names
#       in /root/out/*.names; needs TS_API_KEY), then
#       remove the container.
#
# BENCH_SANDBOX names the container (default province-bench). The machine
# needs the vhost_vsock module for the Incus VM agent; `up` loads it with
# sudo -n when it is missing. --memory caps the container so a bench
# cannot starve other workloads on the machine. Env names are unique
# within one sandbox only: run one sandbox per tailnet at a time.
set -euo pipefail

name=${BENCH_SANDBOX:-province-bench}
here=$(cd "$(dirname "$0")" && pwd)

die() {
  echo "bench-sandbox: $*" >&2
  exit 2
}

sbx() { docker exec -i "$name" env PATH=/usr/libexec/incus:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin "$@"; }

up() {
  local memory=10g secrets=0
  while [ $# -gt 0 ]; do
    case "$1" in
    --memory) memory=$2; shift 2 ;;
    --secrets-stdin) secrets=1; shift ;;
    *) die "up: unknown argument $1" ;;
    esac
  done
  [ -e /dev/kvm ] || die "/dev/kvm is missing: VMs cannot run here"
  if ! grep -q '^vhost_vsock ' /proc/modules; then
    sudo -n modprobe vhost_vsock || die "load vhost_vsock first: sudo modprobe vhost_vsock"
  fi
  if docker container inspect "$name" >/dev/null 2>&1; then
    die "container $name exists: run down first, or set BENCH_SANDBOX"
  fi
  docker run -d --name "$name" --privileged --cgroupns=host --memory "$memory" \
    -v /lib/modules:/lib/modules:ro debian:trixie sleep infinity >/dev/null
  if [ "$secrets" = 1 ]; then
    # Only the known lines, so a stray line cannot become shell code.
    { grep -E '^(TS_AUTHKEY|TS_API_KEY|TS_TAG)=[A-Za-z0-9:_-]*$' || true; } |
      sbx sh -c 'umask 077; cat >/root/ts.env'
    if ! sbx grep -q '^TS_AUTHKEY=.' /root/ts.env; then
      docker rm -f "$name" >/dev/null
      die "no TS_AUTHKEY=... line on stdin (keys may hold letters, digits, : _ -)"
    fi
  fi
  echo "bench-sandbox: installing Incus and QEMU in $name" >&2
  # netbase: nft resolves ipv6-icmp through /etc/protocols.
  sbx sh -c 'apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends \
    incus qemu-system-x86 qemu-system-modules-spice qemu-utils ovmf nftables dnsmasq-base \
    jq curl ca-certificates procps openssh-client netbase >/dev/null'
  sbx sh -c 'nohup incusd --group root >/var/log/incusd.log 2>&1 &'
  sbx incus admin waitready --timeout 60
  sbx incus admin init --minimal
  sbx sh -c 'mkdir -p /root/out'
  docker cp "$here/bench-incus.sh" "$name:/root/bench-incus.sh"
  echo "bench-sandbox: $name is up (Incus $(sbx incus version | awk '/Server/ { print $3 }'))" >&2
}

push() {
  [ $# -ge 1 ] || die "push FILE [NAME]"
  docker cp "$1" "$name:/usr/local/bin/${2:-$(basename "$1")}"
}

run() {
  docker cp "$here/bench-incus.sh" "$name:/root/bench-incus.sh"
  sbx bash -c 'set -a; [ -f /root/ts.env ] && . /root/ts.env; set +a; export BENCH_NAMES=/root/out/bench.names; cd /root && exec bash bench-incus.sh "$@"' bench "$@"
}

fetch() {
  [ $# -eq 1 ] || die "fetch DIR"
  mkdir -p "$1"
  docker cp "$name:/root/out/." "$1"
}

down() {
  if docker container inspect "$name" >/dev/null 2>&1; then
    # shellcheck disable=SC2016 # expanded by the shell in the container
    sbx bash -c '
      set -a; [ -f /root/ts.env ] && . /root/ts.env; set +a
      [ -n "${TS_API_KEY:-}" ] || exit 0
      api() { printf "header = \"Authorization: Bearer %s\"\n" "$TS_API_KEY" | curl -sS --max-time 20 -K - -X "$1" "https://api.tailscale.com/api/v2/$2"; }
      names=$(cat /root/out/*.names 2>/dev/null | jq -Rsc "split(\"\n\") | map(select(. != \"\"))")
      [ "$names" != "[]" ] || exit 0
      for id in $(api GET tailnet/-/devices | jq -r --argjson names "$names" ".devices[]? | select((.hostname // .name) as \$h | \$names | index(\$h)) | .id"); do
        echo "bench-sandbox: deleting leftover tailnet node $id" >&2
        api DELETE "device/$id" >/dev/null
      done' || echo "bench-sandbox: could not check the tailnet for leftover nodes" >&2
    docker rm -f "$name" >/dev/null
  fi
  echo "bench-sandbox: $name removed" >&2
}

cmd=${1:-}
[ -n "$cmd" ] || die "usage: bench-sandbox.sh up|push|run|exec|fetch|down"
shift
case "$cmd" in
up) up "$@" ;;
push) push "$@" ;;
run) run "$@" ;;
exec) sbx "$@" ;;
fetch) fetch "$@" ;;
down) down ;;
*) die "unknown command $cmd" ;;
esac

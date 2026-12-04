#!/usr/bin/env bash
# Does the host get a VM's freed memory back? Launches a plain Incus VM
# (no province, no tailnet), lets it settle, fills --spike-mib of tmpfs in
# the guest, deletes it, and samples the host RSS of the VM's QEMU process
# for --watch seconds; then fills the page cache with a file the same size,
# drops the guest's caches and samples again. One JSON line per run:
#
#   variant, run, ram_mib, spike_mib, rss_idle, rss_spike,
#   rss_after_free{s10,s30,s60,...}, rss_cache, rss_after_drop{s10,s30},
#   guest_free_after_mib, page_reporting
#
# Variants:
#   stock   Incus' defaults.
#   fpr     virtio-balloon free page reporting, through raw.qemu.conf on
#           Incus' own balloon device: the guest reports freed pages and
#           QEMU drops them from the host.
#
#   bench-incus-mem.sh [--variant stock|fpr] [--runs N] [--ram MiB]
#                      [--spike-mib MiB] [--watch S] [--image IMG] [--out FILE]
set -euo pipefail

variant=stock runs=1 ram=2048 spike=1536 watch=120 image=images:debian/13 out=mem.jsonl
die() {
  echo "bench-incus-mem: $*" >&2
  exit 2
}
while [ $# -gt 0 ]; do
  case "$1" in
  --variant) variant=$2; shift 2 ;;
  --runs) runs=$2; shift 2 ;;
  --ram) ram=$2; shift 2 ;;
  --spike-mib) spike=$2; shift 2 ;;
  --watch) watch=$2; shift 2 ;;
  --image) image=$2; shift 2 ;;
  --out) out=$2; shift 2 ;;
  -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
  *) die "unknown argument: $1" ;;
  esac
done

cfg=(-c "limits.memory=${ram}MiB" -c limits.cpu=1)
case "$variant" in
stock) ;;
fpr) cfg+=(-c "raw.qemu.conf=[device \"qemu_balloon\"]
free-page-reporting = \"on\"") ;;
*) die "unknown variant $variant" ;;
esac

vm=""
# shellcheck disable=SC2317,SC2329 # run by the EXIT trap
cleanup() { [ -z "$vm" ] || incus delete --force "local:$vm" >/dev/null 2>&1 || true; }
trap cleanup EXIT

rss() {
  ps -eo rss=,args= | awk -v n="$vm" '
    /qemu/ { for (i = 2; i < NF; i++) if ($i == "-name") { split($(i + 1), a, ","); if (a[1] == n && !done) { print int($1 / 1024); done = 1 } } }'
}
g() { incus exec "local:$vm" -- "$@"; }

# sample S...: {"s10": rss at 10 s, ...}, the S given in ascending order.
sample() {
  local t=0 s json="{"
  for s in "$@"; do
    sleep $((s - t))
    t=$s
    json+="\"s$s\":$(rss),"
  done
  echo "${json%,}}"
}

marks=()
for m in 10 30 60; do [ "$m" -lt "$watch" ] && marks+=("$m"); done
marks+=("$watch")

for ((i = 1; i <= runs; i++)); do
  vm="memb-$$-$i"
  incus launch "$image" "local:$vm" --vm "${cfg[@]}" -q
  for j in $(seq 120); do
    g true >/dev/null 2>&1 && break
    [ "$j" = 120 ] && die "the agent in $vm did not answer"
    sleep 1
  done
  sleep 30 # boot settles
  idle=$(rss)
  pr=$(g sh -c 'cat /sys/module/page_reporting/parameters/page_reporting_order 2>/dev/null || echo none')
  g mount -o remount,size=95% /dev/shm
  g dd if=/dev/zero of=/dev/shm/spike bs=1M count="$spike" status=none
  spiked=$(rss)
  g rm -f /dev/shm/spike
  freed=$(sample "${marks[@]}")
  g dd if=/dev/zero of=/var/tmp/cache bs=1M count="$spike" status=none
  g sync
  cache=$(rss)
  g sh -c 'echo 3 >/proc/sys/vm/drop_caches'
  dropped=$(sample 10 30)
  g rm -f /var/tmp/cache
  gfree=$(g free -m | awk '/^Mem:/ { print $4 }')
  jq -nc --arg variant "$variant" --argjson run "$i" --argjson ram "$ram" --argjson spike "$spike" \
    --argjson idle "${idle:-null}" --argjson spiked "${spiked:-null}" --argjson freed "$freed" \
    --argjson cache "${cache:-null}" --argjson dropped "$dropped" --argjson gfree "${gfree:-null}" --arg pr "$pr" \
    '{variant: $variant, run: $run, ram_mib: $ram, spike_mib: $spike, rss_idle: $idle, rss_spike: $spiked,
      rss_after_free: $freed, rss_cache: $cache, rss_after_drop: $dropped, guest_free_after_mib: $gfree,
      page_reporting: $pr}' | tee -a "$out"
  incus delete --force "local:$vm"
  vm=""
done

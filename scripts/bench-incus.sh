#!/usr/bin/env bash
# Benchmark of untrusted Incus VM creates through the `local` remote, run on
# the Incus host itself (see scripts/bench-sandbox.sh for the throwaway one).
# Each run creates an env with `province env create --apply`, measures it,
# destroys it, and appends one line of JSON to --out:
#
#   label, run, started_at, province_sha, case{kind,ram_mib,cpu,disk_gib,
#   docker,image,cold}, cached_images_before, ok, error, wall_ms,
#   timings_ms{...}, host_qemu_rss_mib, guest{total_mib,used_mib,
#   buffcache_mib}, guest_disk_used_mib, guest_boot{firmware_ms,...},
#   destroy_ms
#
# Usage:
#   bench-incus.sh [--runs N] [--ram MiB[,MiB...]] [--cpu N] [--disk GiB]
#                  [--docker] [--image ALIAS] [--cold] [--label L]
#                  [--province PATH] [--out FILE]
#   bench-incus.sh --summary FILE...   markdown table, median (min-max)
#
# Runs of several --ram values are interleaved (run 1 of each, then run 2
# of each) so drift on the host hits every case alike. --cold deletes the
# server's cached images (never aliased ones) before each run, so the
# image is downloaded again. Without --cold the first run downloads it if
# it is not cached yet: cached_images_before says so.
#
# Needs TS_AUTHKEY (a tagged, ideally ephemeral auth key; TS_TAG names its
# tag, default tag:dev) and incus, jq, ssh-keygen, curl. With TS_API_KEY,
# destroy removes the tailnet nodes and the exit trap deletes any bench
# node a failed run left behind. Keys are read from the environment and
# never put on a command line. Each env name is appended to $BENCH_NAMES,
# default FILE.names next to --out. Province's stderr, one timestamped line per
# line, goes to FILE.log next to --out: it may name tailnet addresses, so
# keep it out of the repo.
set -euo pipefail

runs=3 rams=2048 cpu=1 disk=8 docker=0 image="" cold=0 label=run
province=province out=bench.jsonl summary=0
settle=${BENCH_SETTLE:-5} # seconds between create and the measurements

die() {
  echo "bench-incus: $*" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
  --runs) runs=$2; shift 2 ;;
  --ram) rams=$2; shift 2 ;;
  --cpu) cpu=$2; shift 2 ;;
  --disk) disk=$2; shift 2 ;;
  --docker) docker=1; shift ;;
  --image) image=$2; shift 2 ;;
  --cold) cold=1; shift ;;
  --label) label=$2; shift 2 ;;
  --province) province=$2; shift 2 ;;
  --out) out=$2; shift 2 ;;
  --summary) summary=1; shift; break ;;
  -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
  *) die "unknown argument: $1" ;;
  esac
done

if [ "$summary" = 1 ]; then
  [ $# -gt 0 ] || die "--summary needs at least one JSONL file"
  jq -rs '
    def med: sort | if length == 0 then null
      elif length % 2 == 1 then .[length / 2 | floor]
      else (.[length / 2 - 1] + .[length / 2]) / 2 end;
    def sec: . / 100 | round / 10;
    def cell(f; fmt): [.[] | f | select(. != null)]
      | if length == 0 then "-"
        else "\(med | fmt) (\(min | fmt)-\(max | fmt))" end;
    def name: "\(.kind) \(.ram_mib) MiB \(if .cold then "cold" else "warm" end)"
      + (if .docker then " docker" else "" end)
      + (if .image != "" then " img:\(.image)" else "" end);
    "| label | case | ok | total s | tofu_init s | tofu_apply s | prepare s | bootstrap s | host QEMU RSS MiB | guest used MiB | guest cache MiB | disk MiB |",
    "|---|---|---|---|---|---|---|---|---|---|---|---|",
    (group_by([.label, (.case | name)])[] as $g
      | ($g | map(select(.ok))) as $ok
      | "| \($g[0].label) | \($g[0].case | name) | \($ok | length)/\($g | length) | "
        + ([
            ($ok | cell(.timings_ms.total; sec)),
            ($ok | cell(.timings_ms.tofu_init; sec)),
            ($ok | cell(.timings_ms.tofu_apply; sec)),
            ($ok | cell(.timings_ms.prepare; sec)),
            ($ok | cell(.timings_ms.bootstrap; sec)),
            ($ok | cell(.host_qemu_rss_mib; round)),
            ($ok | cell(.guest.used_mib; round)),
            ($ok | cell(.guest.buffcache_mib; round)),
            ($ok | cell(.guest_disk_used_mib; round))
          ] | join(" | ")) + " |")
  ' "$@"
  exit 0
fi

[ -n "${TS_AUTHKEY:-}" ] || die "TS_AUTHKEY is not set: a run creates real envs on the tailnet"
province=$(command -v "$province") || die "province not found"
IFS=, read -r -a ramlist <<<"$rams"

work=$(mktemp -d)
log="${out%.jsonl}.log"
prefix="bench-$$"
created=() # env names, for the exit trap
failed=0

# shellcheck disable=SC2317,SC2329 # called from cleanup, which the EXIT trap runs
api() { # METHOD PATH: Tailscale API call, the key on curl's stdin
  printf 'header = "Authorization: Bearer %s"\n' "$TS_API_KEY" |
    curl -sS --max-time 20 -K - -X "$1" "https://api.tailscale.com/api/v2/$2"
}

# shellcheck disable=SC2317,SC2329 # run by the EXIT trap
cleanup() {
  set +e
  local n id
  for n in "${created[@]}"; do
    if [ -d "$work/state/$n" ]; then
      "$province" env destroy "$n" --yes --json >/dev/null 2>>"$log"
    fi
    if incus info "local:$n" >/dev/null 2>&1; then
      echo "bench-incus: cleanup: $n still exists, deleting it with incus" >&2
      incus delete --force "local:$n"
    fi
    if incus network acl show "local:province-$n" >/dev/null 2>&1; then
      incus network acl delete "local:province-$n"
    fi
  done
  if [ -n "${TS_API_KEY:-}" ] && [ "${#created[@]}" -gt 0 ]; then
    for id in $(api GET "tailnet/-/devices" |
      jq -r --arg p "$prefix-" '.devices[]? | select((.hostname // .name) | startswith($p)) | .id'); do
      echo "bench-incus: cleanup: deleting leftover tailnet node $id" >&2
      api DELETE "device/$id" >/dev/null
    done
  fi
  rm -rf "$work"
}
trap cleanup EXIT

ssh-keygen -q -t ed25519 -N '' -f "$work/id"
{
  echo "state_dir: $work/state"
  echo "user: dev"
  echo "ssh_public_keys: [$work/id.pub]"
  echo "tailscale: { tag: \"${TS_TAG:-tag:dev}\", tun: userspace }"
  echo "defaults: { cpu: $cpu, ram: 1024, disk: $disk }"
  echo "hosts:"
  printf '  - { name: agent, backend: incus, remote: local, network: incusbr0, isolated: true, untrusted: true%s }\n' \
    "${image:+, image: \"$image\"}"
} >"$work/province.yaml"
export PROVINCE_CONFIG="$work/province.yaml"
sha=$(sha256sum "$province" | cut -c1-12)

now_ms() { echo $(($(date +%s%N) / 1000000)); }

# stamp prefixes each line of stdin with the time, for per-step timings.
stamp() { while IFS= read -r l; do printf '%s %s\n' "$(date +%s.%N)" "$l"; done; }

# boot_json: systemd-analyze's "Startup finished in 1.2s (firmware) + ...
# = 16.6s" as {firmware_ms, ..., total_ms}; null when boot is unfinished.
boot_json() {
  awk '
    function ms(s,   t, n, i, v) {
      t = 0; n = split(s, p, " ")
      for (i = 1; i <= n; i++) {
        v = p[i]
        if (v ~ /min$/) t += substr(v, 1, length(v) - 3) * 60000
        else if (v ~ /ms$/) t += substr(v, 1, length(v) - 2)
        else if (v ~ /s$/) t += substr(v, 1, length(v) - 1) * 1000
      }
      return int(t + 0.5)
    }
    /^Startup finished in/ {
      sub(/^Startup finished in /, ""); split($0, ends, " = ")
      n = split(ends[1], seg, / \+ /); out = ""
      for (i = 1; i <= n; i++) {
        match(seg[i], /\(([a-z]+)\)/); k = substr(seg[i], RSTART + 1, RLENGTH - 2)
        out = out sprintf("\"%s_ms\":%d,", k, ms(substr(seg[i], 1, RSTART - 1)))
      }
      printf "{%s\"total_ms\":%d}", out, ms(ends[2]); found = 1
    }
    END { if (!found) printf "null" }'
}

# qemu_rss NAME: host RSS in MiB of the QEMU process running instance NAME.
qemu_rss() {
  ps -eo rss=,args= | awk -v n="$1" '
    /qemu/ { for (i = 2; i < NF; i++) if ($i == "-name") { split($(i + 1), a, ","); if (a[1] == n && !done) { print int($1 / 1024); done = 1 } } }'
}

bench_one() { # RUN RAM
  local i=$1 ram=$2 n="$prefix-$1-$2" t0 t1 d0 d1 rc=0 res cached
  local rss=null guest=null diskused=null boot=null
  local -a args=(env create "$n" --apply --json --ram "$ram" --cpu "$cpu" --disk "$disk")
  [ "$docker" = 1 ] && args+=(--docker)
  if [ "$cold" = 1 ]; then
    for f in $(incus image list local: --format json | jq -r '.[] | select(.cached) | .fingerprint'); do
      incus image delete "local:$f"
    done
  fi
  cached=$(incus image list local: --format json | jq '[.[] | select(.cached)] | length')
  created+=("$n")
  echo "$n" >>"${BENCH_NAMES:-${out%.jsonl}.names}" # for bench-sandbox.sh down
  echo "bench-incus: $label run $i ram $ram: creating $n" >&2
  local started
  started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  t0=$(now_ms)
  res=$("$province" "${args[@]}" 2> >(stamp >>"$log")) || rc=$?
  t1=$(now_ms)
  # Keep only what the bench needs: never the tailnet address.
  res=$(jq -c '{status, error, timings_ms}' <<<"${res:-null}" 2>/dev/null) || res='{}'
  if [ "$rc" = 0 ] && [ "$(jq -r .status <<<"$res")" = bootstrapped ]; then
    sleep "$settle"
    rss=$(qemu_rss "$n")
    guest=$(timeout 30 incus exec "local:$n" -- free -m |
      awk '/^Mem:/ { printf "{\"total_mib\":%d,\"used_mib\":%d,\"buffcache_mib\":%d}", $2, $3, $6 }') || guest=null
    diskused=$(timeout 30 incus exec "local:$n" -- df -m / | awk 'NR == 2 { print $3 }') || diskused=null
    boot=$(timeout 30 incus exec "local:$n" -- systemd-analyze time 2>/dev/null | boot_json) || boot=null
  else
    failed=1
  fi
  d0=$(now_ms)
  "$province" env destroy "$n" --yes --json >/dev/null 2> >(stamp >>"$log") ||
    echo "bench-incus: destroy of $n failed; the exit trap retries" >&2
  d1=$(now_ms)
  jq -nc \
    --arg label "$label" --argjson run "$i" --arg started "$started" --arg sha "$sha" \
    --argjson ram "$ram" --argjson cpu "$cpu" --argjson disk "$disk" \
    --argjson docker "$([ "$docker" = 1 ] && echo true || echo false)" --arg image "$image" \
    --argjson cold "$([ "$cold" = 1 ] && echo true || echo false)" --argjson cached "${cached:-null}" \
    --argjson rc "$rc" --argjson res "$res" --argjson wall $((t1 - t0)) \
    --argjson rss "${rss:-null}" --argjson guest "${guest:-null}" --argjson du "${diskused:-null}" \
    --argjson boot "${boot:-null}" --argjson dms $((d1 - d0)) '
    {label: $label, run: $run, started_at: $started, province_sha: $sha,
     case: {kind: "vm", ram_mib: $ram, cpu: $cpu, disk_gib: $disk, docker: $docker, image: $image, cold: $cold},
     cached_images_before: $cached,
     ok: ($rc == 0 and $res.status == "bootstrapped"),
     error: (if $rc == 0 and $res.status == "bootstrapped" then null else ($res.error // "exit \($rc)") end),
     wall_ms: $wall, timings_ms: ($res.timings_ms // {}),
     host_qemu_rss_mib: $rss, guest: $guest, guest_disk_used_mib: $du, guest_boot: $boot,
     destroy_ms: $dms}' | tee -a "$out"
}

for ((i = 1; i <= runs; i++)); do
  for ram in "${ramlist[@]}"; do
    bench_one "$i" "$ram"
  done
done
exit "$failed"

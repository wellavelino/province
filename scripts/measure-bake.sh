#!/usr/bin/env bash
# Measures what a per-project image saves on a real Incus agent host: the
# owner runs it there, by hand. It creates and destroys real envs; an agent
# session never runs it.
#
#   bash scripts/measure-bake.sh --base-config FILE --web-config FILE --project DIR
#                                [--runs 5] [--out DIR] [--ttl 1h]
#                                [--bake --remote R --recipe NAME --script FILE
#                                 [--input FILE] [--disk 8]
#                                 [--base-alias province/debian-13] [--web-alias province/web]]
#
# The two site configs differ only in the host's `image:` (the base image
# and the project image), both with `defaults.recipe` set to the project's
# recipe. --project is the project checkout to copy in; it must have a
# pnpm-lock.yaml.
#
# With --bake it first rebakes both images, in this order:
#   1. the base: incus-bake-image.sh --remote R --alias BASE --packages "rsync git"
#   2. the project: incus-bake-image.sh --remote R --alias WEB --recipe NAME
#      --config <web-config> --disk 8 --script FILE --input FILE
#      (--input defaults to <project>/pnpm-lock.yaml).
# Without --bake both images must exist already.
#
# Then --runs rounds (default 5), each a base run then a web run, and one
# extra web run that installs with --offline. Per run: env create --apply
# --json, rsync the project in, time the install, destroy the env. Every
# env this script creates is destroyed on the way out, also on failure or
# Ctrl-C.
#
# Output in --out (default ./measure-bake-<time>): each create's JSON,
# each install's log, results.tsv (one line per run) and summary.txt (the
# medians, and the image sizes with --remote).
#
# It worked if the --offline install succeeds (the store is complete),
# the median `recipe` is a few seconds, the median install is well below
# base's, and `total` and `tofu_apply` are no worse than base by more than
# a few seconds.
set -euo pipefail

base_cfg="" web_cfg="" project="" runs=5 out="" ttl=1h
bake=0 remote="" recipe="" hook="" input="" disk=8
base_alias=province/debian-13 web_alias=province/web
here=$(cd "$(dirname "$0")" && pwd)
province=${PROVINCE:-province}
ssh_opts=(-o BatchMode=yes -o StrictHostKeyChecking=accept-new)

die() {
  echo "measure-bake: $*" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
  --base-config) base_cfg=$2; shift 2 ;;
  --web-config) web_cfg=$2; shift 2 ;;
  --project) project=$2; shift 2 ;;
  --runs) runs=$2; shift 2 ;;
  --out) out=$2; shift 2 ;;
  --ttl) ttl=$2; shift 2 ;;
  --bake) bake=1; shift ;;
  --remote) remote=$2; shift 2 ;;
  --recipe) recipe=$2; shift 2 ;;
  --script) hook=$2; shift 2 ;;
  --input) input=$2; shift 2 ;;
  --disk) disk=$2; shift 2 ;;
  --base-alias) base_alias=$2; shift 2 ;;
  --web-alias) web_alias=$2; shift 2 ;;
  -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; exit 0 ;;
  *) die "unknown argument: $1" ;;
  esac
done

[ -f "$base_cfg" ] || die "--base-config: not a file: $base_cfg"
[ -f "$web_cfg" ] || die "--web-config: not a file: $web_cfg"
[ -f "$project/pnpm-lock.yaml" ] || die "--project: no pnpm-lock.yaml in $project"
[[ $runs =~ ^[1-9][0-9]*$ ]] || die "--runs: not a positive number: $runs"
for c in "$province" jq rsync ssh; do
  command -v "$c" >/dev/null || die "$c is not on PATH"
done
if [ "$bake" = 1 ]; then
  if [ -z "$remote" ] || [ -z "$recipe" ] || [ -z "$hook" ]; then
    die "--bake needs --remote, --recipe and --script"
  fi
  [ -n "$input" ] || input="$project/pnpm-lock.yaml"
fi
out=${out:-./measure-bake-$(date +%Y%m%d-%H%M%S)}
mkdir -p "$out"
results="$out/results.tsv"
printf 'run\timage\tstatus\ttotal_ms\ttofu_apply_ms\tprepare_ms\tbootstrap_ms\trecipe_ms\tinstall_ms\tinstall_exit\n' >"$results"

# live_cfg and live are the config and name of the env being measured,
# destroyed on exit.
live_cfg="" live=""
destroy() {
  "$province" --config "$1" env destroy "$2" --yes --json >"$out/$2.destroy.json" ||
    echo "measure-bake: destroy $2 failed; see $out/$2.destroy.json" >&2
}
on_exit() {
  if [ -n "$live" ]; then
    destroy "$live_cfg" "$live"
  fi
}
trap on_exit EXIT
trap 'exit 130' INT TERM

if [ "$bake" = 1 ]; then
  echo "measure-bake: baking $remote:$base_alias" >&2
  bash "$here/incus-bake-image.sh" --remote "$remote" --alias "$base_alias" --packages "rsync git"
  echo "measure-bake: baking $remote:$web_alias" >&2
  bash "$here/incus-bake-image.sh" --remote "$remote" --alias "$web_alias" --recipe "$recipe" \
    --config "$web_cfg" --disk "$disk" --script "$hook" --input "$input"
fi

# measure runs one env: create, copy, install, destroy, and one TSV line.
measure() {
  local run=$1 image=$2 cfg=$3 flags=$4 name json target status t0 t1 rc
  name="task-m$(head -c4 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  json="$out/$name.create.json"
  live_cfg=$cfg live=$name
  echo "measure-bake: run $run, $image: env create $name" >&2
  "$province" --config "$cfg" env create "$name" --apply --json --ttl "$ttl" >"$json" || true
  status=$(jq -r '.status // .code // "unknown"' "$json")
  rc=-
  t0=0 t1=0
  if [ "$status" = bootstrapped ]; then
    target=$(jq -r '.ssh' "$json" | awk '{print $NF}')
    if timeout 60 ssh "${ssh_opts[@]}" "$target" true; then
      rsync -a -e "ssh ${ssh_opts[*]}" --exclude node_modules --exclude .git --exclude '.env*' \
        "$project/" "$target:work/"
      t0=$(date +%s%N)
      rc=0
      # shellcheck disable=SC2029 # $flags is meant to expand here
      ssh "${ssh_opts[@]}" "$target" "cd work && pnpm install --frozen-lockfile $flags" \
        >"$out/$name.install.log" 2>&1 || rc=$?
      t1=$(date +%s%N)
    else
      status=ssh-failed
    fi
  fi
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$run" "$image" "$status" \
    "$(jq -r '.timings_ms.total // "-"' "$json")" "$(jq -r '.timings_ms.tofu_apply // "-"' "$json")" \
    "$(jq -r '.timings_ms.prepare // "-"' "$json")" "$(jq -r '.timings_ms.bootstrap // "-"' "$json")" \
    "$(jq -r '.timings_ms.recipe // "-"' "$json")" "$(((t1 - t0) / 1000000))" "$rc" >>"$results"
  destroy "$cfg" "$name"
  live=""
}

for i in $(seq "$runs"); do
  measure "$i" base "$base_cfg" --prefer-offline
  measure "$i" web "$web_cfg" --prefer-offline
done
measure offline web "$web_cfg" --offline

# median of column $1 for image $2, over the numbered runs that bootstrapped.
median() {
  awk -F'\t' -v c="$1" -v img="$2" 'NR > 1 && $1 ~ /^[0-9]+$/ && $2 == img && $3 == "bootstrapped" && $c != "-" {print $c}' "$results" |
    sort -n | awk '{a[NR] = $1} END {if (NR == 0) print "-"; else if (NR % 2) print a[(NR + 1) / 2]; else print (a[NR / 2] + a[NR / 2 + 1]) / 2}'
}
{
  printf 'median (ms)\tbase\tweb\n'
  for col in 4:total 5:tofu_apply 6:prepare 7:bootstrap 8:recipe 9:install; do
    printf '%s\t%s\t%s\n' "${col#*:}" "$(median "${col%%:*}" base)" "$(median "${col%%:*}" web)"
  done
  echo
  awk -F'\t' '$1 == "offline" {printf "offline web install: status %s, exit %s, %s ms\n", $3, $10, $9}' "$results"
  if [ -n "$remote" ]; then
    for a in "$base_alias" "$web_alias"; do
      printf '%s: %s\n' "$a" "$(incus image info "$remote:$a" | awk '/^Size/ {print $2, $3}')"
    done
  fi
} | tee "$out/summary.txt"

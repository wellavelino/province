#!/usr/bin/env bash
# Measures what a per-project image saves on a real Incus agent host: the
# owner runs it there, by hand. It creates and destroys real envs; an agent
# session never runs it.
#
#   bash scripts/measure-bake.sh --base-config FILE --web-config FILE --checkout DIR
#                                [--runs 5] [--out DIR] [--ttl 1h]
#                                [--bake --remote R --recipe NAME --script FILE
#                                 [--input FILE] [--disk 8] [--project P]
#                                 [--base-alias province/measure-base]
#                                 [--web-alias province/measure-web]]
#
# The two site configs differ only in the host's `image:` (the base image
# and the project image), both with `defaults.recipe` set to the project's
# recipe. --checkout is the project checkout to copy in; it must have a
# pnpm-lock.yaml.
#
# With --bake it first bakes both images, under aliases of their own so
# the images your envs use now are not replaced (point the two configs'
# `image:` at them):
#   1. the base: incus-bake-image.sh --remote R --alias BASE --packages "rsync git"
#   2. the project: incus-bake-image.sh --remote R --alias WEB --recipe NAME
#      --config <web-config> --disk 8 --script FILE --input FILE
#      (--input defaults to <checkout>/pnpm-lock.yaml).
# --project P is the Incus project, passed to both bakes and to
# `incus image info`. Without --bake both images must exist already.
#
# Then --runs rounds (default 5), each a base run then a web run, and one
# extra web run that installs with --offline. Per run: env create --apply
# --json, rsync the checkout in, time the install, destroy the env. A
# failed destroy stops the measurement: every env not destroyed is tried
# again on the way out, and the script exits non-zero, naming any env
# still left over (destroy it by hand). A create refused with exit 2
# created nothing and is not destroyed.
#
# Output in --out (default ./measure-bake-<time>): each create's JSON,
# each install's log, results.tsv (one line per run) and summary.txt (the
# medians over the runs that bootstrapped, the install median over the
# installs that exited 0, how many runs each counts, and the image sizes
# with --remote).
#
# It exits 1, saying why in summary.txt and on stderr, if any create
# failed or was refused, any install failed (the --offline one included)
# or an image has no counted runs: the medians then do not count.
#
# It worked if the --offline install succeeds (the store is complete),
# the median `recipe` is a few seconds, the median install is well below
# base's, and `total` and `tofu_apply` are no worse than base by more than
# a few seconds.
set -euo pipefail

base_cfg="" web_cfg="" checkout="" runs=5 out="" ttl=1h
bake=0 remote="" recipe="" hook="" input="" disk=8 project=""
base_alias=province/measure-base web_alias=province/measure-web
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
  --checkout) checkout=$2; shift 2 ;;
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
[ -f "$checkout/pnpm-lock.yaml" ] || die "--checkout: no pnpm-lock.yaml in $checkout"
[[ $runs =~ ^[1-9][0-9]*$ ]] || die "--runs: not a positive number: $runs"
for c in "$province" jq rsync ssh; do
  command -v "$c" >/dev/null || die "$c is not on PATH"
done
if [ "$bake" = 1 ]; then
  if [ -z "$remote" ] || [ -z "$recipe" ] || [ -z "$hook" ]; then
    die "--bake needs --remote, --recipe and --script"
  fi
  [ -n "$input" ] || input="$checkout/pnpm-lock.yaml"
fi
out=${out:-./measure-bake-$(date +%Y%m%d-%H%M%S)}
mkdir -p "$out"
results="$out/results.tsv"
printf 'run\timage\tstatus\ttotal_ms\ttofu_apply_ms\tprepare_ms\tbootstrap_ms\trecipe_ms\tinstall_ms\tinstall_exit\n' >"$results"

# live_cfg and live are the config and name of the env being measured;
# left_cfg and left hold each env whose destroy failed. on_exit destroys
# all of them, once more.
live_cfg="" live="" left_cfg=() left=()
p=()
[ -n "$project" ] && p=(--project "$project")
destroy() {
  "$province" --config "$1" env destroy "$2" --yes --json >"$out/$2.destroy.json"
}
on_exit() {
  local rc=$? i still=()
  trap - EXIT INT TERM
  if [ -n "$live" ]; then
    left_cfg+=("$live_cfg") left+=("$live")
  fi
  for i in "${!left[@]}"; do
    echo "measure-bake: destroying ${left[$i]} again" >&2
    destroy "${left_cfg[$i]}" "${left[$i]}" || still+=("${left[$i]}")
  done
  if [ "${#still[@]}" -gt 0 ]; then
    echo "measure-bake: left over: ${still[*]} (destroy by hand; see $out)" >&2
    exit 1
  fi
  exit "$rc"
}
trap on_exit EXIT
trap 'exit 130' INT TERM

if [ "$bake" = 1 ]; then
  echo "measure-bake: baking $remote:$base_alias" >&2
  bash "$here/incus-bake-image.sh" --remote "$remote" ${p[@]+"${p[@]}"} --alias "$base_alias" --packages "rsync git"
  echo "measure-bake: baking $remote:$web_alias" >&2
  bash "$here/incus-bake-image.sh" --remote "$remote" ${p[@]+"${p[@]}"} --alias "$web_alias" --recipe "$recipe" \
    --config "$web_cfg" --disk "$disk" --script "$hook" --input "$input"
fi

# measure runs one env: create, copy, install, destroy, and one TSV line.
measure() {
  local run=$1 image=$2 cfg=$3 flags=$4 name json target status t0 t1 rc crc
  name="task-m$(head -c4 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  json="$out/$name.create.json"
  live_cfg=$cfg live=$name
  echo "measure-bake: run $run, $image: env create $name" >&2
  crc=0
  "$province" --config "$cfg" env create "$name" --apply --json --ttl "$ttl" >"$json" || crc=$?
  status=$(jq -r '.status // .code // "unknown"' "$json")
  rc=-
  t0=0 t1=0
  if [ "$status" = bootstrapped ]; then
    target=$(jq -r '.ssh' "$json" | awk '{print $NF}')
    if timeout 60 ssh "${ssh_opts[@]}" "$target" true; then
      rsync -a -e "ssh ${ssh_opts[*]}" --exclude node_modules --exclude .git --exclude '.env*' \
        "$checkout/" "$target:work/"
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
  if [ "$crc" = 2 ]; then
    live="" # refused: nothing was created
    return 0
  fi
  if ! destroy "$cfg" "$name"; then
    left_cfg+=("$cfg") left+=("$name") live=""
    echo "measure-bake: destroy $name failed; stopping (see $out/$name.destroy.json)" >&2
    exit 1
  fi
  live=""
}

for i in $(seq "$runs"); do
  measure "$i" base "$base_cfg" --prefer-offline
  measure "$i" web "$web_cfg" --prefer-offline
done
measure offline web "$web_cfg" --offline

# counted prints column $1 for image $2 from the numbered runs that
# bootstrapped; the install column (9) only from installs that exited 0.
counted() {
  awk -F'\t' -v c="$1" -v img="$2" 'NR > 1 && $1 ~ /^[0-9]+$/ && $2 == img && $3 == "bootstrapped" && $c != "-" && (c != 9 || $10 == "0") {print $c}' "$results"
}
median() {
  counted "$1" "$2" |
    sort -n | awk '{a[NR] = $1} END {if (NR == 0) print "-"; else if (NR % 2) print a[(NR + 1) / 2]; else print (a[NR / 2] + a[NR / 2 + 1]) / 2}'
}
{
  printf 'median (ms)\tbase\tweb\n'
  for col in 4:total 5:tofu_apply 6:prepare 7:bootstrap 8:recipe 9:install; do
    printf '%s\t%s\t%s\n' "${col#*:}" "$(median "${col%%:*}" base)" "$(median "${col%%:*}" web)"
  done
  printf 'runs counted\t%s\t%s\n' "$(counted 4 base | wc -l)" "$(counted 4 web | wc -l)"
  printf 'installs counted (exit 0)\t%s\t%s\n' "$(counted 9 base | wc -l)" "$(counted 9 web | wc -l)"
  echo
  awk -F'\t' '$1 == "offline" {printf "offline web install: status %s, exit %s, %s ms\n", $3, $10, $9}' "$results"
  if [ -n "$remote" ]; then
    for a in "$base_alias" "$web_alias"; do
      printf '%s: %s\n' "$a" "$(incus image info "$remote:$a" ${p[@]+"${p[@]}"} | awk '/^Size/ {print $2, $3}')"
    done
  fi
} | tee "$out/summary.txt"

# The measurement counts only if every run bootstrapped and installed, the
# offline install worked and each image has runs: otherwise say why, in
# summary.txt and on stderr, and exit non-zero.
problems=$(awk -F'\t' 'NR > 1 {
  r = "run " $1 ", " $2 ": "
  if ($3 == "refused" || $3 == "preflight" || $3 == "failed" || $3 == "unknown") print r "create " $3
  else if ($3 != "bootstrapped") print r $3
  else if ($10 != "0") print r "install exited " $10
}' "$results")
for img in base web; do
  if [ "$(counted 4 "$img" | wc -l)" -eq 0 ]; then
    problems+=$'\n'"no counted runs for $img"
  fi
done
if ! awk -F'\t' '$1 == "offline" && $3 == "bootstrapped" && $10 == "0" {ok = 1} END {exit !ok}' "$results"; then
  problems+=$'\n'"the offline install did not succeed: the store is incomplete, or the run failed"
fi
problems=$(sed '/^$/d' <<<"$problems")
if [ -n "$problems" ]; then
  mapfile -t lines <<<"$problems"
  {
    echo
    echo "FAILED: the measurement is not valid:"
    printf '  %s\n' "${lines[@]}"
  } | tee -a "$out/summary.txt" >&2
  exit 1
fi

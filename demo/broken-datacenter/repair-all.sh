#!/usr/bin/env bash
# Runs one repair in each copy, all at once, and prints the verdicts in one table.
# `province group on-alert` starts it, and says which copies and which moment.
set -euo pipefail
: "${PROVINCE_COPIES:?the copies, split by spaces}" "${PROVINCE_TAKEN_AT:?the moment of the copy}"
read -ra copies <<<"$PROVINCE_COPIES"
if [ $# -ne ${#copies[@]} ]; then
  echo "usage: $0 <brief.md|script.sh>...   (one for each of the ${#copies[@]} copies)" >&2
  exit 2
fi
here=$(cd "$(dirname "$0")" && pwd)
port=${PORT:-18000} # and up: each repair uses two

pids=()
trap '[ ${#pids[@]} -eq 0 ] || kill "${pids[@]}" 2>/dev/null || true' EXIT
# A second signal must not cut this short.
trap 'trap "" INT TERM; exit 130' INT
trap 'trap "" INT TERM; exit 143' TERM
for copy in "${copies[@]}"; do
  BEFORE=$PROVINCE_TAKEN_AT "$here/repair.sh" "$copy" "$1" "$port" &
  pids+=($!)
  shift
  port=$((port + 10))
done
unjudged=0
for pid in "${pids[@]}"; do
  status=0
  wait "$pid" || status=$?
  [ "$status" -le 1 ] || unjudged=1 # 1 is a rejected repair
done
pids=()
"$here/summary.sh" "${copies[@]}"
exit "$unjudged"

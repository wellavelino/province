#!/usr/bin/env bash
# Prints the verdicts of the given copies as one table, from what repair.sh left.
set -euo pipefail
[ $# -gt 0 ] || { echo "usage: $0 <copy>..." >&2; exit 2; }
out=${OUT:-results}

row='%-6s %-22s %8s %13s  %s\n'
# shellcheck disable=SC2059 # the format is the constant above
{
  printf "$row" COPY REPAIR TIME "ORDERS LOST" VERDICT
  for copy; do
    if [ ! -f "$out/$copy/summary.json" ]; then
      printf "$row" "$copy" - - - "no verdict"
      continue
    fi
    IFS=$'\t' read -r repair seconds lost verdict < <(jq -r \
      '[.repair, "\(.seconds) s", .lost // "?", if .accepted then "ACCEPTED" else "REJECTED" end] | @tsv' \
      "$out/$copy/summary.json")
    printf "$row" "$copy" "$repair" "$seconds" "$lost" "$verdict"
  done
}

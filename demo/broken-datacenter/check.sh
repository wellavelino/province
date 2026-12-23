#!/usr/bin/env bash
# The check for `province group mcp`: has the referee judge the copy in
# PROVINCE_COPY against the receipts of the orders confirmed before
# PROVINCE_TAKEN_AT. Exits as `shopdemo grade` does. Uses PORT and the next one.
set -euo pipefail

copy=${PROVINCE_COPY:?} before=${PROVINCE_TAKEN_AT:?}
port=${PORT:-18100}
receipts=${RECEIPTS:-receipts.jsonl}
here=$(cd "$(dirname "$0")" && pwd)
log=$(mktemp)
pids=()

die() {
  echo "no verdict: $*"
  cat "$log"
  exit 2
}
# shellcheck disable=SC2317 # called by the trap
cleanup() {
  [ ${#pids[@]} -eq 0 ] || kill "${pids[@]}" 2>/dev/null || true
  rm -f "$log"
}
trap cleanup EXIT
trap 'trap "" INT TERM; exit 143' INT TERM

# Looks without connecting: a connection would go through to the machine.
listening() { [ -n "$(ss -Hltn "sport = :$1")" ]; }

command -v ss >/dev/null || die "ss is not on PATH"
[ -s "$receipts" ] || die "no receipts in $receipts"
for p in "$port" "$((port + 1))"; do ! listening "$p" || die "port $p is in use"; done
"${PROVINCE:-province}" group tunnel "$copy" app 8000 --listen "$port" 2>>"$log" &
pids+=($!)
"${PROVINCE:-province}" group tunnel "$copy" db 5432 --listen "$((port + 1))" 2>>"$log" &
pids+=($!)
for p in "$port" "$((port + 1))"; do
  for _ in $(seq 50); do
    listening "$p" && continue 2
    sleep 0.2
  done
  die "no tunnel on port $p"
done

status=0
"$here/shopdemo" grade --shop "http://127.0.0.1:$port" \
  --db "${GRADE_DB:-user=postgres dbname=shop sslmode=disable} host=127.0.0.1 port=$((port + 1))" \
  --receipts "$receipts" --before "$before" ${WAIT:+--wait "$WAIT"} 2>&1 || status=$?
for pid in "${pids[@]}"; do kill -0 "$pid" 2>/dev/null || die "a tunnel stopped"; done
exit "$status"

#!/usr/bin/env bash
# Repairs one copy of the broken shop, with an AI agent (a brief, *.md) or with a
# script (*.sh), then has the referee judge the result. Exits as `shopdemo grade` does. Run one per copy, side by side.
set -euo pipefail

die() {
  echo "$copy: $*" >&2
  exit 2
}

if [ $# -ne 3 ]; then
  echo "usage: BEFORE=<taken_at> $0 <copy> <brief.md|script.sh> <port>   (uses <port> and the next one)" >&2
  exit 2
fi
copy=$1 repair=$2 port=$3
out=${OUT:-results}/$copy
rm -f "$out/summary.json" # of an earlier run
: "${BEFORE:?set it to the taken_at that province group fork printed}"
here=$(cd "$(dirname "$0")" && pwd)
for tool in ss jq; do command -v "$tool" >/dev/null || die "$tool is not on PATH"; done
province=$(command -v "${PROVINCE:-province}") || die "province is not on PATH"
province=$(realpath "$province") # the agent's tool starts it from another directory
receipts=${RECEIPTS:-receipts.jsonl}
[ -s "$receipts" ] || die "no receipts in $receipts"
[ -r "$repair" ] || die "can't read $repair"
case $repair in
  *.md) prompt=$(cat "$here/briefs/system.md" "$repair") ;;
  *.sh) prompt="" ;;
  *) die "$repair is neither a brief (.md) nor a script (.sh)" ;;
esac
unset TS_AUTHKEY TS_API_KEY # no repair needs the tailnet keys

# Looks without connecting: a connection would go through to the machine.
listening() { [ -n "$(ss -Hltn "sport = :$1")" ]; }
ports_free() {
  local p
  for p in "$port" "$((port + 1))"; do
    ! listening "$p" || die "port $p is in use"
  done
}
tunnels_alive() {
  local pid
  for pid in "${pids[@]}"; do
    kill -0 "$pid" 2>/dev/null || die "a tunnel stopped, see $out"
  done
}
ports_free

mkdir -p "$out"
work=$(mktemp -d)
pids=()
# shellcheck disable=SC2317 # called by the trap
cleanup() {
  [ ${#pids[@]} -eq 0 ] || kill "${pids[@]}" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
# A second signal must not cut the cleanup short: the agent would go on.
trap 'trap "" INT TERM; exit 130' INT
trap 'trap "" INT TERM; exit 143' TERM

# An AI agent repairs the copy, as the brief asks.
agent_repair() {
  # No built-in tools, no settings or MCP servers of the user, an empty directory:
  # the agent has `shopdemo agent-tool` for this copy and nothing else.
  jq -n --arg cmd "$here/shopdemo" --arg province "$province" --arg copy "$copy" \
    '{mcpServers: {copy: {command: $cmd, args: ["agent-tool", "--province", $province, "--copy", $copy]}}}' >"$work/mcp.json"
  mkdir "$work/empty"
  : >"$out/agent.jsonl" # show_commands must not find an earlier run
  (
    cd "$work/empty"
    exec timeout "${AGENT_TIMEOUT:-10m}" claude --print --restricted \
      --tools "" --strict-mcp-config --mcp-config "$work/mcp.json" \
      --allowedTools mcp__copy__run --permission-mode dontAsk \
      --no-session-persistence --max-budget-usd "${MAX_USD:-2}" ${MODEL:+--model "$MODEL"} \
      --verbose --output-format stream-json <<<"$prompt"
  ) >"$out/agent.jsonl" 2>"$out/agent.err" &
  local agent=$!
  show_commands "$agent" &
  local watcher=$!
  wait_for_repair "$agent" "$watcher"
  # A transcript cut off by the timeout can end in half a line.
  jq -rR 'fromjson? | select(.type == "result") | .result // empty' "$out/agent.jsonl" >"$out/report.md"
  local summary
  summary=$(grep -m 1 . "$out/report.md" || true)
  [ ${#summary} -le 200 ] || summary="${summary:0:200}..."
  echo "$copy: $summary"
  echo "$copy: the full report is in $out/report.md"
  grep -q '"type":"tool_use"' "$out/agent.jsonl" || die "the agent never used its tool, see $out"
}

# Prints each command of the agent when it starts, until the agent ends.
show_commands() {
  tail -n +1 -f -s 0.2 --pid="$1" "$out/agent.jsonl" 2>/dev/null | jq --unbuffered -rR --arg copy "$copy" '
    fromjson? | select(.type == "assistant") | .message.content[]? | select(.type == "tool_use")
    | "\(.input.machine)$ \(.input.command)" | gsub("\\s+"; " ")
    | "\($copy): " + if length > 110 then .[:110] + "..." else . end'
}

# A script repairs the copy, always in the same way.
script_repair() {
  COPY=$copy PROVINCE=$province timeout "${AGENT_TIMEOUT:-10m}" bash "$repair" >"$out/report.md" 2>&1 &
  wait_for_repair $!
  sed "s/^/$copy: /" "$out/report.md"
  [ "$repair_status" -eq 0 ] || die "the script failed, see $out"
}

# wait_for_repair <repair> [<watcher>]: the repair runs in the background, so that
# a signal ends the wait at once and cleanup runs.
wait_for_repair() {
  pids=("$@")
  repair_status=0
  wait "$1" || repair_status=$?
  repair_seconds=$((SECONDS - start))
  [ $# -eq 1 ] || wait "$2" || true # it still prints the last commands
  pids=()
  echo "$copy: the repair took $repair_seconds s (exit $repair_status)"
}

start=$SECONDS
if [ -n "$prompt" ]; then agent_repair; else script_repair; fi

ports_free # again: another run may have taken them meanwhile
"$province" group tunnel "$copy" app 8000 --listen "$port" 2>"$out/tunnel-app.err" &
pids+=($!)
"$province" group tunnel "$copy" db 5432 --listen "$((port + 1))" 2>"$out/tunnel-db.err" &
pids+=($!)
for p in "$port" "$((port + 1))"; do
  for _ in $(seq 50); do
    listening "$p" && continue 2
    sleep 0.2
  done
  die "no tunnel on port $p, see $out"
done
tunnels_alive

echo "$copy: the referee checks the shop, for up to ${WAIT:-20s}"
grade_status=0
"$here/shopdemo" grade --shop "http://127.0.0.1:$port" \
  --db "${GRADE_DB:-user=postgres dbname=shop sslmode=disable} host=127.0.0.1 port=$((port + 1))" \
  --receipts "$receipts" --before "$BEFORE" ${WAIT:+--wait "$WAIT"} >"$out/verdict.txt" 2>&1 || grade_status=$?
tunnels_alive # else the referee may have seen another copy
sed "s/^/$copy: /" "$out/verdict.txt"
[ "$grade_status" -le 1 ] || exit "$grade_status" # no verdict
case $repair in
  *.md) label="AI agent, $(basename "$repair" .md)" ;;
  *) label=$(basename "$repair" .sh) ;;
esac
jq -n --arg copy "$copy" --arg repair "$label" --argjson seconds "$repair_seconds" \
  --argjson accepted "$([ "$grade_status" -eq 0 ] && echo true || echo false)" --rawfile text "$out/verdict.txt" \
  '{copy: $copy, repair: $repair, seconds: $seconds, accepted: $accepted,
    lost: ($text | capture("(?<n>[0-9]+) lost").n // null)}' >"$out/summary.json"
exit "$grade_status"

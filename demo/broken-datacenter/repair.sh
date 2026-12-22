#!/usr/bin/env bash
# Lets an AI agent repair one copy of the broken shop, then has the referee
# judge the result. Exits as `shopdemo grade` does. Run one per copy, side by side.
set -euo pipefail

die() {
  echo "$copy: $*" >&2
  exit 2
}

if [ $# -ne 3 ]; then
  echo "usage: BEFORE=<taken_at> $0 <copy> <brief> <port>   (uses <port> and the next one)" >&2
  exit 2
fi
copy=$1 brief=$2 port=$3
: "${BEFORE:?set it to the taken_at that province group fork printed}"
here=$(cd "$(dirname "$0")" && pwd)
province=$(command -v "${PROVINCE:-province}") || die "province is not on PATH"
province=$(realpath "$province") # the agent's tool starts it from another directory
receipts=${RECEIPTS:-receipts.jsonl}
[ -s "$receipts" ] || die "no receipts in $receipts"
out=${OUT:-results}/$copy
prompt=$(cat "$here/briefs/system.md" "$brief") || die "can't read the brief"

listening() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }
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
trap 'exit 130' INT
trap 'exit 143' TERM

# No built-in tools, no settings or MCP servers of the user, an empty directory:
# the agent has `shopdemo agent-tool` for this copy and nothing else. It doesn't
# need the tailnet keys, so it doesn't get them.
jq -n --arg cmd "$here/shopdemo" --arg province "$province" --arg copy "$copy" \
  '{mcpServers: {copy: {command: $cmd, args: ["agent-tool", "--province", $province, "--copy", $copy]}}}' >"$work/mcp.json"
mkdir "$work/empty"
start=$SECONDS
(
  cd "$work/empty"
  unset TS_AUTHKEY TS_API_KEY
  exec timeout "${AGENT_TIMEOUT:-10m}" claude --print --restricted \
    --tools "" --strict-mcp-config --mcp-config "$work/mcp.json" \
    --allowedTools mcp__copy__run --permission-mode dontAsk \
    --no-session-persistence --max-budget-usd "${MAX_USD:-2}" ${MODEL:+--model "$MODEL"} \
    --verbose --output-format stream-json <<<"$prompt"
) >"$out/agent.jsonl" 2>"$out/agent.err" &
agent=$!
pids+=("$agent")
agent_status=0
# In the background, so that a signal ends the wait at once and cleanup runs.
wait "$agent" || agent_status=$?
pids=()
echo "$copy: the agent stopped after $((SECONDS - start)) s (exit $agent_status)"
# A transcript cut off by the timeout can end in half a line.
jq -rR 'fromjson? | select(.type == "result") | .result // empty' "$out/agent.jsonl" >"$out/report.md"
sed "s/^/$copy: /" "$out/report.md"
grep -q '"type":"tool_use"' "$out/agent.jsonl" || die "the agent never used its tool, see $out"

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

grade_status=0
"$here/shopdemo" grade --shop "http://127.0.0.1:$port" \
  --db "${GRADE_DB:-user=postgres dbname=shop} host=127.0.0.1 port=$((port + 1))" \
  --receipts "$receipts" --before "$BEFORE" ${WAIT:+--wait "$WAIT"} >"$out/verdict.txt" 2>&1 || grade_status=$?
tunnels_alive # else the referee may have seen another copy
sed "s/^/$copy: /" "$out/verdict.txt"
exit "$grade_status"

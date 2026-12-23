#!/usr/bin/env bash
# Gives an AI agent the stuck shop's problem and `province group mcp`, and
# nothing else. It makes the copies it needs by itself, tries repairs in them and
# has them checked. Prints what it does and its report.
set -euo pipefail

if [ $# -ne 0 ]; then
  echo "usage: $0   (MCP_COMMAND, OUT, MODEL, MAX_USD, AGENT_TIMEOUT)" >&2
  exit 2
fi
here=$(cd "$(dirname "$0")" && pwd)
out=${OUT:-results}/ask
# May run on another computer: MCP_COMMAND='ssh server "cd demo && province ..."'
: "${MCP_COMMAND:=cd $(printf %q "$here") && exec province group mcp --env app --env db --max 3 --name ask -- ./check.sh}"
for tool in claude jq; do
  command -v "$tool" >/dev/null || {
    echo "$tool is not on PATH" >&2
    exit 2
  }
done
unset TS_AUTHKEY TS_API_KEY # no repair needs the tailnet keys

mkdir -p "$out"
work=$(mktemp -d)
agent=
# shellcheck disable=SC2317 # called by the trap
cleanup() {
  [ -z "$agent" ] || kill "$agent" 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
trap 'trap "" INT TERM; exit 143' INT TERM

jq -n --arg cmd "$MCP_COMMAND" '{mcpServers: {province: {command: "bash", args: ["-c", $cmd]}}}' >"$work/mcp.json"
mkdir "$work/empty"
: >"$out/agent.jsonl"
(
  cd "$work/empty"
  # No built-in tools, no settings or MCP servers of the user.
  exec timeout "${AGENT_TIMEOUT:-10m}" claude --print --restricted \
    --tools "" --strict-mcp-config --mcp-config "$work/mcp.json" \
    --allowedTools "mcp__province__make_copies,mcp__province__list_copies,mcp__province__run,mcp__province__check,mcp__province__throw_away" \
    --permission-mode dontAsk --no-session-persistence --max-budget-usd "${MAX_USD:-2}" ${MODEL:+--model "$MODEL"} \
    --verbose --output-format stream-json <"$here/briefs/ask.md"
) >"$out/agent.jsonl" 2>"$out/agent.err" &
agent=$!
tail -n +1 -f -s 0.2 --pid="$agent" "$out/agent.jsonl" 2>/dev/null | jq --unbuffered -rR '
  fromjson? | select(.type == "assistant") | .message.content[]? | select(.type == "tool_use")
  | (.name | ltrimstr("mcp__province__")) as $tool
  | if $tool == "run" then "\(.input.copy) \(.input.machine)$ \(.input.command)"
    else "\($tool) \(.input | [.[] | if type == "array" then join(" ") else tostring end] | join(" "))" end
  | gsub("\\s+"; " ") | if length > 130 then .[:130] + "..." else . end' &
watcher=$!
status=0
wait "$agent" || status=$?
agent=
wait "$watcher" || true
jq -rR 'fromjson? | select(.type == "result") | .result // empty' "$out/agent.jsonl" >"$out/report.md"
echo
cat "$out/report.md"
grep -q '"name":"mcp__province__make_copies"' "$out/agent.jsonl" || {
  echo "the agent never asked for a copy, see $out" >&2
  exit 1
}
[ "$status" -eq 0 ] || echo "the agent ended with exit code $status, see $out" >&2
exit "$status"

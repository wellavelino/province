#!/usr/bin/env bash
# province reconnect. Runs as root, on stdin of `bash -s`, in the machine that
# takes over from a stopped one on env rollback. It holds the env's own
# Tailscale login, with connections that were open at the snapshot. This
# starts tailscaled again so that it connects at once, waits until it is
# online and prints its address.
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
export LC_ALL=C.UTF-8 HOME=/root

main() {
  local pid status='' ip
  pid=$(cat /run/province/tailscaled.pid 2>/dev/null || true)
  # province-init starts it again. Until the old one has exited, it can still
  # answer as online.
  if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; fi
  for _ in $(seq 10); do
    if [ -z "$pid" ] || ! kill -0 "$pid" 2>/dev/null; then break; fi
    sleep 1
  done
  for _ in $(seq 60); do
    sleep 1
    # With --peers=false, Online is this machine's own.
    status=$(tailscale status --json --peers=false 2>/dev/null || true)
    if grep -q '"BackendState": *"Running"' <<<"$status" && grep -q '"Online": *true' <<<"$status"; then
      ip=$(tailscale ip -4 | head -n 1)
      printf 'PROVINCE_TS_IP=%s\n' "$ip"
      return 0
    fi
  done
  echo "province-reconnect: not online in the tailnet after 60 s" >&2
  return 1
}

main "$@" </dev/null

#!/usr/bin/env bash
# The usual first try: turn it off and on again. repair.sh sets COPY and PROVINCE.
set -euo pipefail
"$PROVINCE" group exec "$COPY" app -- sh -c 'pkill -x shopdemo; sleep 1; start-shop' </dev/null
echo "Restarted the shop."

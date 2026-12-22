#!/usr/bin/env bash
# Restarts Postgres and leaves the shop alone. repair.sh sets COPY and PROVINCE.
set -euo pipefail
# shellcheck disable=SC2016 # the variables belong to the shell in the machine
"$PROVINCE" group exec "$COPY" db -- bash -euo pipefail -c '
  read -r version cluster _ < <(pg_lsclusters -h)
  setsid pg_ctlcluster -m fast "$version" "$cluster" restart </dev/null >/dev/null 2>&1
  pg_isready -q
' </dev/null
echo "Restarted the database."

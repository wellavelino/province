#!/usr/bin/env bash
# Shows that connections stay open in a copy. The app machine opens a transaction
# in the database and stops halfway. Then both machines are copied, twice, and the
# same transaction ends in a different way in each copy.
#
#   ./transaction.sh [app-env] [db-env] [copy] [copy]        (default: app db t1 t2)
#
# Run setup.sh first. Needs province, vx and jq here. The transaction in the
# originals is rolled back at the end. Remove the copies yourself. It installs a
# Postgres client and two small helper commands on the app machine.
set -euo pipefail

die() {
  echo "$0: $*" >&2
  exit 1
}

app=${1:-app} db=${2:-db} first=${3:-t1} second=${4:-t2}
province=${PROVINCE:-province}
id=probe-half-$RANDOM # the referee needs no receipt for orders that begin with probe-

app_id=$("$province" env show "$app" --json | jq -er .instance)
db_id=$("$province" env show "$db" --json | jq -er .instance)

# in_app and in_db <copy> <command>...: runs it there, or in the original if copy is "".
in_app() {
  if [ -n "$1" ]; then "$province" group exec "$1" "$app" -- "${@:2}"; else vx machine exec "$app_id" --no-terminal -- "${@:2}"; fi </dev/null
}
in_db() {
  if [ -n "$1" ]; then "$province" group exec "$1" "$db" -- "${@:2}"; else vx machine exec "$db_id" --no-terminal -- "${@:2}"; fi </dev/null
}

vx machine exec "$app_id" --no-terminal --input -- bash -s -- "$db" <<'SETUP'
set -euo pipefail
db=$1
command -v psql >/dev/null || { apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -y -q postgresql-client; } </dev/null >/tmp/setup.log 2>&1 || { tail -20 /tmp/setup.log >&2; exit 1; }
# One psql stays open and takes its commands from a pipe. It connects once and
# never again: without a terminal, psql ends when it loses its connection.
cat >/usr/local/bin/open-psql <<'SH'
#!/bin/bash
echo $$ >/run/open-psql.pid
exec 3<>/run/open-psql.in
exec psql -h "$1" -U postgres -d shop -At <&3 >/run/open-psql.out 2>&1
SH
# type-sql <sql>: types it into that psql and prints the answer. Fails when psql
# is gone or doesn't answer.
cat >/usr/local/bin/type-sql <<'SH'
#!/bin/bash
alive() { kill -0 "$(cat /run/open-psql.pid)" 2>/dev/null; }
mark=$(date +%s%N)
alive && printf '\\echo begin-%s\n%s;\n\\echo end-%s\n' "$mark" "$1" "$mark" 1<>/run/open-psql.in # <> does not wait for a reader
for _ in $(seq 100); do
  alive || break
  if grep -qx "end-$mark" /run/open-psql.out; then
    sed "0,/^begin-$mark$/d; /^end-$mark$/,\$d" /run/open-psql.out
    exit
  fi
  sleep 0.1
done
echo "no answer on the open connection; the end of what psql printed:" >&2
tail -n 5 /run/open-psql.out >&2
exit 1
SH
chmod +x /usr/local/bin/open-psql /usr/local/bin/type-sql
[ ! -e /run/open-psql.pid ] || pkill -x psql -F /run/open-psql.pid || true # of an earlier run
rm -f /run/open-psql.*
mkfifo /run/open-psql.in
setsid -f open-psql "$db" </dev/null >/dev/null 2>&1
for _ in $(seq 50); do [ ! -s /run/open-psql.pid ] || exit 0; sleep 0.1; done
exit 1
SETUP
# Postgres rolls back when the connection ends.
trap 'in_app "" pkill -x psql -F /run/open-psql.pid || true' EXIT

# expect <answer> <copy> <sql>: stops unless psql gives exactly that answer.
expect() {
  local got
  got=$(in_app "$2" type-sql "$3")
  [ "$got" = "$1" ] || die "${2:-the original} answered \"$got\" to $3"
}

# row <name> <copy> <COMMIT, ROLLBACK or "">
row() {
  local now count stored
  [ -z "$3" ] || expect "$3" "$2" "$3"
  now=$(in_app "$2" type-sql 'SELECT pg_backend_pid()')
  [ "$now" = "$session" ] || die "$1 has session $now, not $session"
  # On another connection, so it sees only what is committed.
  count=$(in_db "$2" psql -U postgres -d shop -Atc "SELECT count(*) FROM orders WHERE id = '$id'")
  case $count in
    0) stored=no ;;
    1) stored=yes ;;
    *) die "$1 has $count orders $id" ;;
  esac
  printf '%-10s %-12s %-9s %s\n' "$1" "${3:--}" "$now" "$stored"
}

# The shop makes the table with its first order, which may be yet to come.
in_db "" psql -q -U postgres -d shop -c "SET client_min_messages = warning" \
  -c "CREATE TABLE IF NOT EXISTS orders (id text PRIMARY KEY, item text NOT NULL, qty integer NOT NULL)"

echo "The app begins a transaction, writes an order and stops halfway."
expect BEGIN "" BEGIN
expect "INSERT 0 1" "" "INSERT INTO orders VALUES ('$id', 'apple', 1)"
session=$(in_app "" type-sql 'SELECT pg_backend_pid()')
echo
printf '%-10s %-12s %-9s %s\n' "" "THE APP SAYS" "SESSION" "ORDER STORED"
row original "" ""
echo
echo "\$ province group fork $first $second --env $app --env $db"
copied=$("$province" group fork "$first" "$second" --env "$app" --env "$db" --json) || die "no copies: $copied"
jq -r '"copied in \(.timings_ms.total / 100 | round / 10) s", (.copies[] | "\(.name): \(.connections) open connection\(if .connections == 1 then "" else "s" end) kept"), .warnings[]' <<<"$copied"
echo
row "$first" "$first" COMMIT
row "$second" "$second" ROLLBACK
row original "" ""

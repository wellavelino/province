#!/usr/bin/env bash
# Does copying four machines at one moment lose anything? By hand, on a virtax host.
#
#   app  -- orders -->  redis  <-- takes them --  worker  -- stores them -->  db
#
# An order is confirmed once Redis has it, and Redis keeps it in memory only. While
# orders pile up there, all four machines are copied. In each copy the programs must
# go on over the connections they had, and in the end every confirmed order must be
# in the database, once, and no other. In a last copy Redis is restarted: there the
# check must find lost orders, or it proves nothing.
#
#   four.sh up       installs everything on four running envs: app db redis worker
#   four.sh test     copies them (as f1 f2, then f3), checks, removes the copies
#
# Needs province, vx and jq here. The envs need internet access for `up`. Run `up`
# again before another `test`. It deletes what an earlier run stored.
set -euo pipefail
cd "$(dirname "$0")"
province=${PROVINCE:-province}

die() {
  echo "$0: $*" >&2
  exit 1
}

declare -A id
for env in app db redis worker; do
  id[$env]=$("$province" env show "$env" --json | jq -er .instance) || die "no env $env"
done

# on <copy> <env> <command>...: runs it there, or in the original if copy is "".
on() {
  if [ -n "$1" ]; then "$province" group exec "$1" "$2" -- "${@:3}"; else vx machine exec "${id[$2]}" --no-terminal -- "${@:3}"; fi </dev/null
}
# script <env>: runs the script on standard input as root in the original.
script() { vx machine exec "${id[$1]}" --no-terminal --input -- bash -s; }

install() { # <env> <package>...
  echo "== $1"
  script "$1" <<EOF
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
{ apt-get update -q && apt-get install -y -q procps iproute2 nftables ${*:2}; } </dev/null >/tmp/setup.log 2>&1 || { tail -20 /tmp/setup.log >&2; exit 1; }
EOF
}

up() {
  local env
  for env in app worker; do
    on "" "$env" sh -c 'pkill -f "^python3 /usr/local/bin/four.py" || true; rm -rf /run/four; mkdir /run/four'
  done

  install redis redis-server
  script redis <<'EOF'
set -euo pipefail
cat >/usr/local/bin/start-redis <<'SH'
#!/bin/sh
# In memory only, so a restart loses what waits in it.
pkill -x redis-server && sleep 1
exec setsid -f redis-server --bind 0.0.0.0 --protected-mode no --save "" --appendonly no >/var/log/four.log 2>&1 </dev/null
SH
chmod +x /usr/local/bin/start-redis
start-redis
for _ in $(seq 20); do [ "$(redis-cli ping 2>/dev/null)" != PONG ] || exit 0; sleep 0.5; done
tail /var/log/four.log >&2; exit 1
EOF

  install db postgresql
  script db <<'EOF'
set -euo pipefail
read -r version cluster _ < <(pg_lsclusters -h)
conf=/etc/postgresql/$version/$cluster
echo "listen_addresses = '*'" >"$conf/conf.d/four.conf"
# No passwords: a throwaway test on a private network.
printf '%s\n' 'local all all trust' 'host four postgres 10.0.0.0/8 trust' >"$conf/pg_hba.conf"
chown postgres: "$conf/conf.d/four.conf" "$conf/pg_hba.conf"
setsid pg_ctlcluster "$version" "$cluster" restart </dev/null >/dev/null 2>&1
for _ in $(seq 30); do ! pg_isready -q || break; sleep 1; done
psql -q -U postgres -c 'DROP DATABASE IF EXISTS four WITH (FORCE)' -c 'CREATE DATABASE four'
psql -q -U postgres -d four -c 'CREATE TABLE orders (id bigint PRIMARY KEY)'
EOF

  install worker python3 python3-psycopg2 postgresql-client
  install app python3 redis-tools
  for env in worker app; do
    vx machine exec "${id[$env]}" --no-terminal --input -- sh -c 'cat >/usr/local/bin/four.py' <four.py
    case $env in worker) set -- worker redis db ;; *) set -- app redis ;; esac
    on "" "$env" sh -c "setsid -f python3 /usr/local/bin/four.py $* >/var/log/four.log 2>&1 </dev/null
      for _ in \$(seq 20); do [ ! -s /run/four/started ] || exit 0; sleep 0.5; done; tail /var/log/four.log >&2; exit 1"
  done
  echo "Orders flow. Next: four.sh test"
}

confirmed() { on "$1" app wc -l /run/four/confirmed | cut -d' ' -f1; }
stored() { on "$1" db psql -U postgres -d four -Atc 'SELECT count(*) FROM orders'; }
waiting() { on "$1" redis redis-cli llen queue; }

# ended <copy> <env>: tells the program to stop and prints what it noted at the end.
ended() {
  # shellcheck disable=SC2016
  on "$1" "$2" sh -c 'touch /run/four/stop
    for _ in $(seq 240); do [ ! -s /run/four/ended ] || { cat /run/four/ended; exit; }; sleep 0.5; done
    echo "failed: still running after 2 minutes"'
}

# check <copy>: stops the programs and counts. Sets $lost, $extra and $same.
check() {
  local env end start list
  same=yes
  for env in app worker; do # the app first, so that the worker can finish
    end=$(ended "$1" "$env")
    start=$(on "$1" "$env" cat /run/four/started)
    echo "  $env: connections at the start: $start; at the end: $end"
    [ "$end" = "$start" ] || same=no
  done
  list=$(mktemp -d)
  on "$1" app cat /run/four/confirmed | sort >"$list/confirmed"
  on "$1" db psql -U postgres -d four -Atc 'SELECT id FROM orders' | sort >"$list/stored"
  lost=$(comm -23 "$list/confirmed" "$list/stored" | wc -l)
  extra=$(comm -13 "$list/confirmed" "$list/stored" | wc -l)
  echo "  $(wc -l <"$list/confirmed") orders confirmed, $(wc -l <"$list/stored") stored: $lost lost, $extra never confirmed; same connections: $same"
  rm -r "$list"
}

# goes_on <copy>: do orders wait in Redis, and are more confirmed and stored?
goes_on() {
  local c s w
  c=$(confirmed "$1") s=$(stored "$1") w=$(waiting "$1")
  echo "  first look: $c confirmed, $s stored, $w waiting in Redis"
  sleep 3
  [ "$w" -gt 0 ] && [ "$(confirmed "$1")" -gt "$c" ] && [ "$(stored "$1")" -gt "$s" ]
}

copy() { # <copy>...
  local out
  echo "\$ province group fork $* --env app --env db --env redis --env worker"
  out=$("$province" group fork "$@" --env app --env db --env redis --env worker --json) || die "no copies: $out"
  jq -r '"copied in \(.timings_ms.total / 100 | round / 10) s; the originals stood still for at most \([.paused_ms[]] | max) ms", (.copies[] | "\(.name): open connections kept: \(.connections)"), .warnings[]' <<<"$out"
}

run_test() {
  local c bad=0
  goes_on "" || die "no orders flow in the originals: run '$0 up' again"
  trap 'for c in f1 f2 f3; do "$province" group destroy $c --yes >/dev/null 2>&1 || true; done' EXIT

  copy f1 f2
  for c in f1 f2; do
    echo "$c:"
    goes_on "$c" || { echo "  FAIL: the orders stand still, or none wait"; bad=1; }
    on "$c" app redis-cli -h redis ping >/dev/null || { echo "  FAIL: no new connection to Redis"; bad=1; }
    on "$c" worker psql -h db -U postgres -d four -Atc 'SELECT 1' >/dev/null || { echo "  FAIL: no new connection to the database"; bad=1; }
    check "$c"
    [ "$lost$extra$same" = 00yes ] || { echo "  FAIL"; bad=1; }
  done
  "$province" group destroy f1 f2 --yes

  copy f3
  echo "f3, where Redis is restarted:"
  on f3 redis /usr/local/bin/start-redis
  check f3
  [ "$lost" -gt 0 ] || { echo "  FAIL: the check did not see the loss"; bad=1; }
  [ "$(waiting f3)" = 0 ] || { echo "  FAIL: Redis kept its orders"; bad=1; }
  "$province" group destroy f3 --yes

  echo "the originals:"
  goes_on "" || { echo "  FAIL: the orders stand still"; bad=1; }
  check ""
  [ "$lost$extra$same" = 00yes ] || { echo "  FAIL"; bad=1; }
  [ "$bad" = 0 ] || die "failed"
  echo "PASS"
}

case ${1:-} in
  up) up ;;
  test) run_test ;;
  *) die "usage: $0 up | test" ;;
esac

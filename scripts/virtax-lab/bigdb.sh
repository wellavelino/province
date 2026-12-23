#!/usr/bin/env bash
# Does the size of the database matter when Province copies an app and its database?
# By hand, on a virtax host.
#
# pgbench runs on the app machine and changes the database all the time. Both
# machines are copied three times with a small database (one pgbench scale, some
# 15 MB) and three times after it has grown (340, some 5 GB, more than the machine
# has memory for). Each copy must hold what pgbench promises: the balances of its
# tables add up to the same sum. And pgbench must go on in the copy, over the
# connections it had.
#
#   bigdb.sh up      installs Postgres and pgbench on two running envs: app db
#   bigdb.sh test    copies them (as b1), prints a line for each copy, removes them
#
# Needs province, vx and jq here. Give db room: --ram 2048 --disk 30. The envs need
# internet access for `up`. SCALE sets the size of the large database. Six copyings
# in all: virtax 0.1.16 pauses the machines for some 9 s at about every seventh.
# The first copy of new machines is slow whatever they hold, so compare copies 2
# and 3. The large database also fills the memory of its machine with cached data.
set -euo pipefail
province=${PROVINCE:-province} scale=${SCALE:-340}

die() {
  echo "$0: $*" >&2
  exit 1
}

declare -A id
for env in app db; do
  id[$env]=$("$province" env show "$env" --json | jq -er .instance) || die "no env $env"
done

# on <copy> <env> <command>...: runs it there, or in the original if copy is "".
on() {
  if [ -n "$1" ]; then "$province" group exec "$1" "$2" -- "${@:3}"; else vx machine exec "${id[$2]}" --no-terminal -- "${@:3}"; fi </dev/null
}
script() { vx machine exec "${id[$1]}" --no-terminal --input -- bash -s; }
sql() { on "$1" db psql -U postgres -d bench -Atc "$2"; } # <copy> <sql>

up() {
  for env in app db; do
    echo "== $env"
    script "$env" <<'EOF'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
{ apt-get update -q && apt-get install -y -q postgresql procps iproute2 nftables; } </dev/null >/tmp/setup.log 2>&1 || { tail -20 /tmp/setup.log >&2; exit 1; }
EOF
  done
  script db <<'EOF'
set -euo pipefail
read -r version cluster _ < <(pg_lsclusters -h)
conf=/etc/postgresql/$version/$cluster
printf '%s\n' "listen_addresses = '*'" 'shared_buffers = 512MB' 'max_wal_size = 2GB' >"$conf/conf.d/bench.conf"
# No passwords: a throwaway test on a private network.
printf '%s\n' 'local all all trust' 'host bench postgres 10.0.0.0/8 trust' >"$conf/pg_hba.conf"
chown postgres: "$conf/conf.d/bench.conf" "$conf/pg_hba.conf"
setsid pg_ctlcluster "$version" "$cluster" restart </dev/null >/dev/null 2>&1
for _ in $(seq 30); do ! pg_isready -q || break; sleep 1; done
psql -q -U postgres -c 'DROP DATABASE IF EXISTS bench WITH (FORCE)' -c 'CREATE DATABASE bench'
EOF
}

# fill <scale>: makes the tables again and starts pgbench: 4 connections, 100
# transactions a second together.
fill() {
  on "" app sh -c 'pkill -x pgbench || true'
  on "" db bash -c "set -o pipefail; \$(ls -d /usr/lib/postgresql/*/bin)/pgbench -i -q -s $1 -U postgres bench 2>&1 | tail -1" ||
    die "could not fill the database"
  [ "$(sql "" "SELECT pg_database_size('bench')")" -gt $(($1 * 13000000)) ] || die "the database is too small"
  on "" app sh -c "setsid -f \$(ls -d /usr/lib/postgresql/*/bin)/pgbench -h db -U postgres -n -c 4 -R 100 -T 7200 bench >/var/log/pgbench.log 2>&1 </dev/null"
  sleep 5
}

# goes_on <copy>: does pgbench store more and more, and over the same connections?
goes_on() {
  local before after pids _
  pids="SELECT string_agg(pid::text, ' ' ORDER BY pid) FROM pg_stat_activity WHERE application_name = 'pgbench'"
  before=$(sql "$1" 'SELECT count(*) FROM pgbench_history')
  [ "$(sql "$1" "$pids")" = "$sessions" ] || return 1
  # After a copy it can take TCP some seconds to send again what got no answer.
  for _ in $(seq 30); do
    sleep 1
    after=$(sql "$1" 'SELECT count(*) FROM pgbench_history')
    [ "$after" -le "$before" ] || break
  done
  [ "$after" -gt "$before" ] && [ "$(sql "$1" "$pids")" = "$sessions" ]
}

# One statement, so that it sees one moment of a database that keeps changing.
sums='SELECT (SELECT sum(tbalance) FROM pgbench_tellers) = (SELECT sum(bbalance) FROM pgbench_branches)
  AND (SELECT sum(bbalance) FROM pgbench_branches) = (SELECT coalesce(sum(delta), 0) FROM pgbench_history)'
all_sums="$sums AND (SELECT sum(abalance) FROM pgbench_accounts) = (SELECT coalesce(sum(delta), 0) FROM pgbench_history)"

copies() { # <name of the size>
  local n out began size
  size=$(sql "" "SELECT pg_size_pretty(pg_database_size('bench'))")
  sessions=$(sql "" "SELECT string_agg(pid::text, ' ' ORDER BY pid) FROM pg_stat_activity WHERE application_name = 'pgbench'")
  goes_on "" || die "pgbench does not run in the originals"
  echo "$1 database: $size"
  for n in 1 2 3; do
    out=$("$province" group fork b1 --env app --env db --json 2>>"$log") || { tail "$log" >&2; die "no copy: $out"; }
    jq -r --arg n "$n" '"  copy \($n): ready after \(.timings_ms.total / 1000) s (saving \(.timings_ms.save / 1000) s, starting \(.timings_ms.start / 1000) s); app stood still \(.paused_ms.app) ms, db \(.paused_ms.db) ms; connections kept: \(.copies[0].connections)", .warnings[]' <<<"$out"
    echo "$out" >>"$log"
    verdict "    " "" "not all 4 connections kept" [ "$(jq '.copies[0].connections' <<<"$out")" = 4 ]
    verdict "    " "pgbench goes on in the copy, over the same connections" "pgbench does not go on over the same connections" goes_on b1
    verdict "    " "the sums are right" "the sums are wrong" holds b1 "$sums"
    if [ "$n" = 3 ]; then
      storage "with a copy"
      began=$SECONDS
      verdict "    " "the sums over all data are right" "the sums over all data are wrong" holds b1 "$all_sums"
      echo "    reading all data of the copy took $((SECONDS - began)) s"
    fi
    "$province" group destroy b1 --yes >/dev/null 2>>"$log"
  done
  verdict "  " "the originals go on" "the originals stand still" goes_on ""
  verdict "  " "" "the sums in the originals are wrong" holds "" "$sums"
}

# verdict <indent> <good> <bad> <command>...: runs the command and says how it went.
verdict() {
  if "${@:4}"; then
    [ -z "$2" ] || echo "$1$2"
  else
    echo "$1FAIL: $3"
    bad=1
  fi
}
holds() { [ "$(sql "$1" "$2")" = t ]; } # <copy> <sql>

storage() { # <when>
  echo "    storage $1:"
  { vx cluster pool || true; vx cluster totals || true; } 2>&1 | sed 's/^/      /'
}

run_test() {
  bad=0
  log=$(mktemp)
  echo "log: $log"
  trap '"$province" group destroy b1 --yes >/dev/null 2>&1 || true' EXIT
  fill 1
  storage "at the start"
  copies small
  echo "filling the large database"
  SECONDS=0
  fill "$scale"
  echo "  took $((SECONDS - 5)) s"
  storage "before the copies"
  copies large
  [ "$bad" = 0 ] || die "failed"
  echo "PASS"
}

case ${1:-} in
  up) up ;;
  test) run_test ;;
  *) die "usage: $0 up | test" ;;
esac

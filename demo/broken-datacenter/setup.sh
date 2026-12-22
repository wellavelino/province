#!/usr/bin/env bash
# Installs the broken shop on two running envs of a virtax host: the shop on the
# first, its Postgres database on the second. The envs still need internet access.
#
#   ./setup.sh [app-env] [db-env]        (default: app db)
#
# Needs province, vx and jq here, and ./shopdemo-machines, built for Linux as the
# README says.
# Run it again to repair a half-finished setup or to start over. It deletes the
# stored orders, so stop `shopdemo load` first and delete its receipts.
set -euo pipefail
cd "$(dirname "$0")"

app=${1:-app} db=${2:-db}
province=${PROVINCE:-province} shopdemo=${SHOPDEMO:-./shopdemo-machines}

app_id=$("$province" env show "$app" --json | jq -er .instance)
db_id=$("$province" env show "$db" --json | jq -er .instance)

# run <machine>: runs the script on standard input as root in the machine.
run() { vx machine exec "$1" --no-terminal --input -- bash -s; }

echo "== $app: tools"
run "$app_id" <<'EOF'
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
{ command -v curl && command -v pkill; } >/dev/null || { apt-get update -q && apt-get install -y -q curl procps; } </dev/null >/tmp/setup.log 2>&1 || { tail -20 /tmp/setup.log >&2; exit 1; }
# A shop that still runs would write its waiting orders into the new database.
pkill -x shopdemo || true
EOF

echo "== $db: Postgres"
run "$db_id" <<'EOF'
set -euo pipefail
pkill -x shopdemo || true # a stock count of an earlier run
export DEBIAN_FRONTEND=noninteractive
{ apt-get update -q && apt-get install -y -q postgresql procps; } </dev/null >/tmp/setup.log 2>&1 || { tail -20 /tmp/setup.log >&2; exit 1; }
read -r version cluster _ < <(pg_lsclusters -h)
conf=/etc/postgresql/$version/$cluster
cat > "$conf/conf.d/shop.conf" <<'CONF'
listen_addresses = '*'
CONF
# No passwords: this is a throwaway demo on a private network. The shop's address
# is another one in every copy, so the rule names the private range, not the machine.
cat > "$conf/pg_hba.conf" <<'CONF'
local all  all                    trust
host  all  all      127.0.0.1/32  trust
host  all  all      ::1/128       trust
host  shop postgres 10.0.0.0/8    trust
CONF
chown postgres: "$conf/conf.d/shop.conf" "$conf/pg_hba.conf"
# There is no systemd in the env, so Postgres gets a session of its own.
setsid pg_ctlcluster "$version" "$cluster" restart </dev/null >/dev/null 2>&1
for _ in $(seq 30); do pg_isready -q && break; sleep 1; done
psql -q -U postgres -c 'DROP DATABASE IF EXISTS shop WITH (FORCE)' -c 'CREATE DATABASE shop'
EOF

for id in "$app_id" "$db_id"; do
  vx machine exec "$id" --no-terminal --input -- \
    sh -c 'cat > /usr/local/bin/shopdemo.new && chmod +x /usr/local/bin/shopdemo.new && mv /usr/local/bin/shopdemo.new /usr/local/bin/shopdemo' < "$shopdemo"
done

echo "== $app: the shop"
# start-shop is also how a repair restarts the shop in a copy.
run "$app_id" <<EOF
set -euo pipefail
cat > /usr/local/bin/start-shop <<'SH'
#!/bin/sh
export SHOP_DB="host=$db user=postgres dbname=shop"
setsid -f shopdemo serve >>/var/log/shop.log 2>&1 </dev/null
SH
chmod +x /usr/local/bin/start-shop
: > /var/log/shop.log # starts of an earlier setup would look like crashes
start-shop
for _ in \$(seq 20); do curl -fsS localhost:8000/health && exit 0; sleep 1; done
echo "the shop does not answer" >&2; tail /var/log/shop.log >&2; exit 1
EOF
echo "The shop runs on $app, port 8000"

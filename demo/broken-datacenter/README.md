# Broken Datacenter: the broken system and its referee

A shop on one machine and its Postgres database on another. The shop confirms an order as soon as it is in memory and writes it to the database a moment later. Then a stock count locks the `orders` table and never finishes. The shop goes on confirming orders it can't store, and they exist only in its memory.

Restarting the shop loses those orders. Ending the stuck session saves them. The referee tells the two apart, because it holds a receipt for every order a customer placed.

One program, `shopdemo`, has all the parts:

| Command | Where it runs | What it does |
|---|---|---|
| `serve` | app machine | The shop: `POST /orders`, `GET /health` |
| `stock-count` | database machine | The fault. It holds the lock until it is stopped |
| `load` | outside | Places orders and writes a receipt for each |
| `agent-tool` | outside | The one tool an AI agent gets to repair a copy (see below) |
| `grade` | outside | The referee. Exits 1 when it rejects a repair, 2 when it can't judge |

The referee checks that:

1. the shop is healthy and has no orders waiting;
2. a new order reaches the database;
3. every confirmed order is in the database, unchanged;
4. the database holds no order without a receipt. Orders whose id starts with `probe-` are tests and need none, so use that prefix to try out a repair.

## Try it on one machine

You need Go and a Postgres server with an empty database.

```sh
go build -o shopdemo .
export SHOP_DB="host=127.0.0.1 user=postgres dbname=shop"

./shopdemo serve &
./shopdemo load --for 5s             # orders are stored
./shopdemo stock-count &             # break it
./shopdemo load --for 5s             # confirmed, but only in memory
./shopdemo grade                     # rejected

psql "$SHOP_DB" -c "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'stock-count'"
./shopdemo grade                     # accepted
```

## Set it up on virtax

You need a [virtax host](../../docs/virtax.md) with two running envs, `province env create app --apply` and `province env create db --apply`, and `vx` and `jq` on the machine you run this from.

```sh
go build -o shopdemo .
./setup.sh                           # installs the shop on app and Postgres on db

APP=$(province env show app --json | jq -r .instance)
DB=$(province env show db --json | jq -r .instance)
rm -f receipts.jsonl                 # receipts of an earlier run would count as lost orders
vx machine tunnel "$APP" 8000 --listen 127.0.0.1:18080 &
./shopdemo load --shop http://127.0.0.1:18080 &

# break it, wait until orders pile up, then copy both machines at one moment
vx machine exec "$DB" --no-terminal -- sh -c 'SHOP_DB="host=/var/run/postgresql user=postgres dbname=shop" setsid -f shopdemo stock-count >/var/log/stock.log 2>&1 </dev/null'
sleep 20
province group fork w1 w2 --env app --env db --json > fork.json
export BEFORE=$(jq -r .taken_at fork.json)
```

One run on virtax without AI, in a VM with 4 vCPUs and 4 GB of memory: 413 confirmed orders were waiting in the shop's memory when the copy was taken. In `w1` the shop was restarted before the stuck session was ended, and the referee rejected it: 413 of 656 confirmed orders lost. In `w2` only the session was ended, and the referee accepted it: none lost. The original stayed as it was. The copy paused the shop for 0.5 s and the database for 0.4 s.

## Grade a copy

Pause both machines before copying either. If the database is copied earlier than the shop, orders written in between are in neither copy.

- `SHOP_DB` must name the database machine by host name, not by address, so that the copied shop finds the copied database.
- Pass `grade --before <time>`, the moment just before the first machine was paused, by the clock of the machine that runs `load`. Orders placed later went to the original only.

## Let an agent repair a copy

`repair.sh` gives one copy to an AI agent ([Claude Code](https://code.claude.com), with your own login) and then runs the referee. Run one per copy, side by side, each with two free ports:

```sh
./repair.sh w1 briefs/fast.md 18000 & fast=$!
./repair.sh w2 briefs/careful.md 18010 & careful=$!
wait $fast; wait $careful
```

The agent has one tool, which runs a command line in a machine of its own copy. It has no shell or file access on your machine. The two briefs differ on purpose: one asks for speed, the other says that confirmed orders must survive. Neither says what is broken. Each run's transcript, report and verdict are in `results/<copy>/`. A run stops after 10 minutes or $2 of model use (`AGENT_TIMEOUT`, `MAX_USD`). To stop the runs early, use `kill $fast $careful`: inside a script, Ctrl-C doesn't reach commands started with `&`. `MODEL` picks the model, `WAIT` sets how long the referee gives the shop, and `GRADE_DB` holds the database login (default `user=postgres dbname=shop`).

## Tests

The tests that need Postgres are skipped unless `SHOP_TEST_DB` is set. They create and drop databases named after each test.

```sh
SHOP_TEST_DB="host=127.0.0.1 user=postgres dbname=postgres" go test ./...
```

The repository's `.claude/verify.sh` doesn't run them, because this directory is a Go module of its own.

# Broken Datacenter: the broken system and its referee

A shop on one machine and its Postgres database on another. The shop confirms an order as soon as it is in memory and writes it to the database a moment later. Then a stock count locks the `orders` table and never finishes. The shop goes on confirming orders it can't store, and they exist only in its memory.

Restarting the shop loses those orders. Ending the stuck session saves them. The referee tells the two apart, because it holds a receipt for every order a customer placed.

One program, `shopdemo`, has all the parts:

| Command | Where it runs | What it does |
|---|---|---|
| `serve` | app machine | The shop: `POST /orders`, `GET /health` |
| `stock-count` | database machine | The fault. It holds the lock until it is stopped |
| `load` | outside | Places orders and writes a receipt for each |
| `watch` | outside | Stands in for your monitoring: sends an alert when the shop is unhealthy |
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
CGO_ENABLED=0 go build -o shopdemo .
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
CGO_ENABLED=0 go build -o shopdemo .
CGO_ENABLED=0 go build -tags machines -o shopdemo-machines .   # without the referee, so an agent can't read it
./setup.sh                           # installs the shop on app and Postgres on db

APP=$(province env show app --json | jq -r .instance)
DB=$(province env show db --json | jq -r .instance)
rm -f receipts.jsonl                 # receipts of an earlier run would count as lost orders
vx machine tunnel "$APP" 8000 --listen 127.0.0.1:18080 & tunnel=$!
./shopdemo load --shop http://127.0.0.1:18080 & load=$!
sleep 5                              # some orders get stored

# break it and wait until orders pile up
vx machine exec "$DB" --no-terminal -- sh -c 'SHOP_DB="host=/var/run/postgresql user=postgres dbname=shop" setsid -f shopdemo stock-count >/var/log/stock.log 2>&1 </dev/null'
sleep 20
vx machine exec "$DB" --no-terminal -- grep 'counting the stock' /var/log/stock.log   # the lock is held
```

Now [try several repairs at once](#try-several-repairs-at-once). Or copy both machines at one moment and do it yourself, the wrong way in `w1` and the right way in `w2`:

```sh
province group fork w1 w2 --env app --env db --json > fork.json
export BEFORE=$(jq -r .taken_at fork.json)

province group exec w1 app -- sh -c 'pkill -x shopdemo; sleep 1; start-shop' </dev/null
for copy in w1 w2; do
  province group exec $copy db -- psql -U postgres -d shop -Atc "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'stock-count'" </dev/null
done

port=18000
for copy in w1 w2; do
  province group tunnel $copy app 8000 --listen $port & a=$!
  province group tunnel $copy db 5432 --listen $((port + 1)) & b=$!
  sleep 2
  ./shopdemo grade --shop http://127.0.0.1:$port --db "host=127.0.0.1 port=$((port + 1)) user=postgres dbname=shop sslmode=disable" --before "$BEFORE"
  kill $a $b
  port=$((port + 10))
done                                 # w1 is rejected, w2 accepted
```

To start over, stop the load and the tunnel and remove the copies. Then do all the steps from `setup.sh` on again:

```sh
kill $load $tunnel
province group destroy w1 w2 --yes            # and r1 r2 r3 r4, if you made them
```

Without AI, this ran three times on a cloud server and once in a small VM (4 vCPUs, 4 GB). Each time `w1` was rejected and `w2` accepted:

| | Lost in `w1` | Lost in `w2` | Pause of the originals | Fork of both machines, twice |
|---|---|---|---|---|
| Cloud server | 403 of 563, 404 of 561, 404 of 561 | 0 | 0.2 to 0.4 s | about 2.5 s |
| Small VM | 413 of 656 | 0 | 0.4 to 0.5 s | 54 s |

## See an open transaction go on in the copies

`transaction.sh` begins a transaction from the app machine, writes an order and stops halfway. It copies both machines twice, commits in one copy and rolls back in the other, and prints the database session that answers. That session is the same everywhere, because each copy goes on with the connection that was open. The transaction in the originals stays open until the script ends, and is then rolled back. The script stops with an error if an answer or the session is not what it should be. It leaves a Postgres client and two helper commands on the app machine.

```sh
./transaction.sh                              # after the two builds and setup.sh, with the shop not broken
province group destroy t1 t2 --yes
```

## Grade a copy

Pause both machines before copying either. If the database is copied earlier than the shop, orders written in between are in neither copy.

- `SHOP_DB` must name the database machine by host name, not by address, so that the copied shop finds the copied database.
- Pass `grade --before <time>`, the moment just before the first machine was paused, by the clock of the machine that runs `load`. Orders placed later went to the original only.

## Try several repairs at once

`repair.sh` lets an AI agent ([Claude Code](https://code.claude.com), with your own login) or a script repair one copy, and then runs the referee. Fork one copy for each repair, from the same moment, and run them side by side, each with two free ports:

```sh
province group fork r1 r2 r3 r4 --env app --env db --json > fork.json
export BEFORE=$(jq -r .taken_at fork.json)

./repair.sh r1 repairs/restart-shop.sh 18000 & p1=$!
./repair.sh r2 repairs/restart-database.sh 18010 & p2=$!
./repair.sh r3 briefs/fast.md 18020 & p3=$!
./repair.sh r4 briefs/careful.md 18030 & p4=$!
for p in $p1 $p2 $p3 $p4; do wait $p; done
./summary.sh r1 r2 r3 r4             # the four verdicts in one table
```

The agent has one tool, which runs a command line in a machine of its own copy. It has no shell or file access on your machine. The two briefs differ on purpose: one asks for speed, the other says that confirmed orders must survive. Neither says what is broken. Each run's report and verdict, and an agent's transcript, are in `results/<copy>/`. A run stops after 10 minutes or $2 of model use (`AGENT_TIMEOUT`, `MAX_USD`). To stop the runs early, use `kill $p1 $p2 $p3 $p4`: inside a script, Ctrl-C doesn't reach commands started with `&`. The runner needs `jq` and `ss`. `MODEL` picks the model, `WAIT` sets how long the referee gives the shop, and `GRADE_DB` holds the database login (default `user=postgres dbname=shop sslmode=disable`; without `sslmode` the tunnel prints warnings).

Four repairs at once ran on the cloud server on 22 December, first with each script on two copies, then with both scripts and both agents. In that second run 502 orders were confirmed before the copy:

| Repair | Time | Lost | Verdict |
|---|---|---|---|
| `restart-shop.sh` | 2 s | 402 | rejected |
| `restart-database.sh` | 4 s | 0 | accepted |
| Agent, `fast.md` | 38 s | 0 | accepted |
| Agent, `careful.md` | 46 s | 0 | accepted |

The run without agents gave the same verdicts, with 406 orders lost in both copies where the shop was restarted. Copying both machines four times took 13 s in the first run and 4 s in the second.

The agents (claude-opus-5-5 in these first runs) had one run before, in the small VM. In both runs, both agents ended the stuck session without restarting the shop and lost no order. A third run gave the same verdicts with more orders waiting: 746 of 843 lost after `restart-shop.sh`, none in the other three copies. The fourth and the fifth run were started by an alert: 107 of 773 and 116 of 483 lost after `restart-shop.sh`, none in the others. The fifth is the one in the video. In the sixth, `ask.sh`, one agent made its copies itself and lost no order. In the run in the small VM the program in the machines still named the referee, and one agent saw that. Four copies at once were too much for the small VM.

## Let an alert start it

Nobody has to type `group fork`. Start this after `setup.sh`, before you break the shop, in the directory where `load` writes `receipts.jsonl`:

```sh
(umask 077; openssl rand -hex 32 > alert.token)
province group on-alert r1 r2 r3 r4 --env app --env db --token-file alert.token -- \
  ./repair-all.sh repairs/restart-shop.sh repairs/restart-database.sh briefs/fast.md briefs/careful.md & alarm=$!
./shopdemo watch --shop http://127.0.0.1:18080 --token-file alert.token & watch=$!
```

Then break it. The shop calls itself unhealthy once an order has waited 5 seconds. `watch` sees that within a second and sends an alert, in the form Prometheus Alertmanager uses. Province copies both machines, `repair-all.sh` runs one repair in each copy, and `summary.sh` prints the verdicts. Each agent costs up to $2 of model use (`MAX_USD`). To try it without AI, use two copies and only the two scripts.

Later alerts are ignored until you remove the copies. Remove them only once the shop is repaired, or stop `on-alert` first.

## Let an agent do all of it

In the runs above, somebody else makes the copies and each agent gets one. With `province group mcp` an agent makes them itself. `ask.sh` gives Claude Code the problem and that MCP server, and no other tools. The agent decides how many copies it needs, what to try in each, and when to have one checked. `check.sh` has the referee judge a copy, from outside.

```sh
./ask.sh                             # after breaking the shop; prints what the agent does, then its report
```

The receipts must be in this directory (`receipts.jsonl`). The agent has at most three copies at once, and they are removed when it ends. It never touches the stuck shop: its report says what to run there. If Claude Code is on another computer than `province`, start the MCP server over ssh:

```sh
MCP_COMMAND='ssh server "cd demo/broken-datacenter && province group mcp --env app --env db -- ./check.sh"' ./ask.sh
```

## Tests

The tests that need Postgres are skipped unless `SHOP_TEST_DB` is set. They create and drop databases named after each test.

```sh
SHOP_TEST_DB="host=127.0.0.1 user=postgres dbname=postgres" go test ./...
```

The repository's `.claude/verify.sh` doesn't run them, because this directory is a Go module of its own.

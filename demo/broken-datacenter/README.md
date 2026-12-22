# Broken Datacenter: the broken system and its referee

A shop on one machine and its Postgres database on another. The shop confirms an order as soon as it is in memory and writes it to the database a moment later. Then a stock count locks the `orders` table and never finishes. The shop goes on confirming orders it can't store, and they exist only in its memory.

Restarting the shop loses those orders. Ending the stuck session saves them. The referee tells the two apart, because it holds a receipt for every order a customer placed.

One program, `shopdemo`, has all the parts:

| Command | Where it runs | What it does |
|---|---|---|
| `serve` | app machine | The shop: `POST /orders`, `GET /health` |
| `stock-count` | database machine | The fault. It holds the lock until it is stopped |
| `load` | outside | Places orders and writes a receipt for each |
| `grade` | outside | The referee. Exits 1 when it rejects a repair |

The referee checks that:

1. the shop is healthy and has no orders waiting;
2. a new order reaches the database;
3. every confirmed order is in the database, unchanged;
4. the database holds no order without a receipt.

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

For a copy of a system that kept running, pass the time the copy was taken, `grade --before <time>`: orders placed later went to the original only.

## Tests

The tests that need Postgres are skipped unless `SHOP_TEST_DB` is set. They create and drop databases named after each test.

```sh
SHOP_TEST_DB="host=127.0.0.1 user=postgres dbname=postgres" go test ./...
```

The repository's `.claude/verify.sh` doesn't run them, because this directory is a Go module of its own.

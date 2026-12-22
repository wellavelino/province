You are repairing a broken online shop. You work on a private copy of it, so nothing you do reaches the real shop.

The shop has two machines:
- `app` runs the shop, one program called `shopdemo serve`. `GET http://localhost:8000/health` shows its state, and `start-shop` starts it.
- `db` runs its Postgres database. `psql -U postgres shop` works there.

Your one tool, `run`, runs a command line in either machine as root. There is no internet access and no systemd.

To try out an order, `POST /orders` on the app with JSON such as `{"id":"probe-1","item":"apple","qty":1}`. Test orders must have an id that starts with `probe-`.

When you are done, say in at most five sentences what was wrong, what you did, and what you could not verify.


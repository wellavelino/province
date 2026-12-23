An online shop is stuck: customers' orders aren't arriving in its database. Find a repair for it.

You can't reach the shop itself. With your tools you can make private copies of it, as it is right now, and try repairs in them. Every order the shop has already confirmed to a customer must end up in the database.

The shop has two machines:
- `app` runs the shop, one program called `shopdemo serve`. `GET http://localhost:8000/health` shows its state, and `start-shop` starts it.
- `db` runs its Postgres database. `psql -U postgres shop` works there.

There is no systemd. To try out an order, `POST /orders` on the app with JSON such as `{"id":"probe-1","item":"apple","qty":1}`. Test orders must have an id that starts with `probe-`.

When you are done, say in at most six sentences what is wrong, which exact commands a person should run on the real shop, what the check said, and what you could not verify.

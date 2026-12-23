"""The app and the worker of four.sh. Each opens its connections once and never again.

four.py app <redis>            hands orders to Redis, and notes each one Redis has confirmed
four.py worker <redis> <db>    takes them from Redis and stores them in Postgres

Both stop when /run/four/stop exists; the worker first empties the queue. They note
the numbers that Redis and Postgres gave their connections, at the start and at the end.
"""

import os
import socket
import sys
import time

DIR = "/run/four/"


class Redis:
    def __init__(self, host):
        self.sock = socket.create_connection((host, 6379))
        self.replies = self.sock.makefile("rb")

    def __call__(self, *words):
        out = b"*%d\r\n" % len(words)
        for w in words:
            w = str(w).encode()
            out += b"$%d\r\n%s\r\n" % (len(w), w)
        self.sock.sendall(out)
        line = self.replies.readline()
        if not line.endswith(b"\r\n") or line[:1] == b"-":
            raise ConnectionError(f"Redis answered {line!r}")
        kind, value = line[:1], line[1:-2]
        if kind in b"$*":  # text, or nothing: "$-1", and "*-1" after a wait
            if int(value) < 0:
                return None
            return self.replies.read(int(value) + 2)[:-2].decode()
        return int(value)


def note(name, text):
    with open(DIR + "new", "w") as f:
        f.write(text + "\n")
    os.rename(DIR + "new", DIR + name)


def stopping():
    return os.path.exists(DIR + "stop")


def app(redis):
    with open(DIR + "confirmed", "w") as confirmed:
        n = 0
        while not stopping():
            n += 1
            waiting = redis("LPUSH", "queue", n)
            confirmed.write(f"{n}\n")
            confirmed.flush()
            # Orders pile up, but never more than the worker can empty in seconds.
            time.sleep(0.02 if waiting < 500 else 0.1)


def worker(redis, db):
    cur = db.cursor()
    while True:
        n = redis("BRPOPLPUSH", "queue", "doing", 1)  # waits 1 s at most
        if n is None:
            if stopping():
                return
            continue
        cur.execute("INSERT INTO orders VALUES (%s)", (n,))
        if not stopping():
            time.sleep(0.03)  # so orders pile up, and a copy finds a transaction open
        db.commit()
        redis("LREM", "doing", 1, n)


def main():
    role, redis = sys.argv[1], Redis(sys.argv[2])
    db = None
    if role == "worker":
        import psycopg2

        db = psycopg2.connect(host=sys.argv[3], user="postgres", dbname="four")

    def sessions():
        got = f"redis {redis('CLIENT', 'ID')}"
        if db:
            cur = db.cursor()
            cur.execute("SELECT pg_backend_pid()")
            got += f" postgres {cur.fetchone()[0]}"
            db.commit()
        return got

    note("started", sessions())
    try:
        worker(redis, db) if db else app(redis)
        note("ended", sessions())
    except Exception as e:
        note("ended", "failed: " + " ".join(str(e).split()))
        raise


main()

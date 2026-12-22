package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	batchSize    = 100
	writeTimeout = 3 * time.Second
	staleAfter   = 5 * time.Second // the shop is unhealthy once an order waits this long
)

const schema = `CREATE TABLE IF NOT EXISTS orders (
	id   text PRIMARY KEY,
	item text NOT NULL,
	qty  integer NOT NULL
)`

type order struct {
	ID   string `json:"id"`
	Item string `json:"item"`
	Qty  int    `json:"qty"`
}

type queuedOrder struct {
	order
	since time.Time
}

type health struct {
	Healthy       bool    `json:"healthy"`
	Queued        int     `json:"queued"`
	OldestSeconds float64 `json:"oldest_seconds"`
	LastError     string  `json:"last_error,omitempty"`
}

// shop confirms an order as soon as it is in memory and writes it to the
// database afterwards. That is the weakness the demo is about: while the
// database is stuck, confirmed orders exist only in this process.
type shop struct {
	dsn string

	mu      sync.Mutex
	queue   []queuedOrder
	lastErr string
}

func (s *shop) add(o order) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queue = append(s.queue, queuedOrder{o, time.Now()})
}

func (s *shop) health() health {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := health{Healthy: true, Queued: len(s.queue), LastError: s.lastErr}
	if len(s.queue) > 0 {
		age := time.Since(s.queue[0].since)
		h.OldestSeconds = age.Seconds()
		h.Healthy = age < staleAfter
	}
	return h
}

func (s *shop) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /orders", func(w http.ResponseWriter, r *http.Request) {
		var o order
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&o); err != nil {
			http.Error(w, "bad order: "+err.Error(), http.StatusBadRequest)
			return
		}
		// One order the database refuses would hold up all the others.
		if o.ID == "" || o.Item == "" || len(o.ID) > 100 || len(o.Item) > 100 || strings.Contains(o.ID+o.Item, "\x00") || o.Qty < 1 || o.Qty > 1000 {
			http.Error(w, "an order needs an id and an item of up to 100 bytes, and a qty from 1 to 1000", http.StatusBadRequest)
			return
		}
		s.add(o)
		writeJSON(w, http.StatusAccepted, o)
	})
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		h := s.health()
		status := http.StatusOK
		if !h.Healthy {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, h)
	})
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// write moves queued orders into the database until ctx ends. It dials again
// after every error, resolving the host name each time, so in a copied system
// it finds the copied database.
func (s *shop) write(ctx context.Context) {
	var conn *pgx.Conn
	defer func() {
		if conn != nil {
			closeConn(conn)
		}
	}()
	for ctx.Err() == nil {
		n, err := s.writeBatch(ctx, &conn)
		if err != nil && conn != nil {
			closeConn(conn)
			conn = nil
		}
		s.mu.Lock()
		s.queue = s.queue[n:]
		s.lastErr = ""
		if err != nil {
			s.lastErr = err.Error()
		}
		s.mu.Unlock()
		if err != nil || n < batchSize {
			select {
			case <-ctx.Done():
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
}

// writeBatch writes the oldest orders and returns how many are safely stored.
//
// It is one statement outside any explicit transaction, so the database
// finishes it even when the client disappears. A copy taken halfway therefore
// holds no abandoned write of the shop's own. ON CONFLICT covers a retry after
// a commit whose answer was lost.
func (s *shop) writeBatch(ctx context.Context, conn **pgx.Conn) (int, error) {
	s.mu.Lock()
	batch := s.queue[:min(len(s.queue), batchSize)]
	s.mu.Unlock()
	if len(batch) == 0 {
		return 0, nil
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	if *conn == nil {
		c, err := pgx.Connect(ctx, s.dsn)
		if err != nil {
			return 0, err
		}
		*conn = c
		if _, err := c.Exec(ctx, schema); err != nil {
			return 0, err
		}
	}
	var ids, items []string
	var qtys []int32
	for _, o := range batch {
		ids, items, qtys = append(ids, o.ID), append(items, o.Item), append(qtys, int32(o.Qty))
	}
	_, err := (*conn).Exec(ctx, `INSERT INTO orders (id, item, qty)
		SELECT * FROM unnest($1::text[], $2::text[], $3::int[])
		ON CONFLICT (id) DO NOTHING`, ids, items, qtys)
	if err != nil {
		return 0, err
	}
	return len(batch), nil
}

// stockCount is the fault: a job that locks the orders table to count it, then
// waits forever and never ends its transaction. Reads still work, writes don't.
// ready is called once the lock is held.
func stockCount(ctx context.Context, dsn string, ready func()) error {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return err
	}
	cfg.RuntimeParams["application_name"] = "stock-count"
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return err
	}
	defer closeConn(conn)
	for _, sql := range []string{
		schema, // the shop creates the table with its first order, which may be yet to come
		"BEGIN",
		"LOCK TABLE orders IN SHARE MODE",
		"SELECT item, sum(qty) FROM orders GROUP BY item",
	} {
		if _, err := conn.Exec(ctx, sql); err != nil {
			return err
		}
	}
	ready()
	<-ctx.Done()
	return nil
}

func stockCountCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stock-count", flag.ExitOnError)
	dsn := fs.String("db", os.Getenv("SHOP_DB"), "Postgres connection string (default $SHOP_DB)")
	_ = fs.Parse(args)
	if *dsn == "" {
		return errors.New("stock-count needs --db or SHOP_DB")
	}
	return stockCount(ctx, *dsn, func() { log.Print("counting the stock") })
}

func closeConn(c *pgx.Conn) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = c.Close(ctx)
}

func serveCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("listen", ":8000", "address to listen on")
	dsn := fs.String("db", os.Getenv("SHOP_DB"), "Postgres connection string (default $SHOP_DB)")
	_ = fs.Parse(args)
	if *dsn == "" {
		return errors.New("serve needs --db or SHOP_DB")
	}
	s := &shop{dsn: *dsn}
	go s.write(ctx)

	srv := &http.Server{Addr: *addr, Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	log.Print("shop listening on ", *addr)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

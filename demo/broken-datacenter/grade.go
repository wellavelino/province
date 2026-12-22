//go:build !machines

package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// probePrefix marks test orders, the referee's own and those of whoever repairs
// the shop. They need no receipt.
const probePrefix = "probe-"

// rejected is a verdict, not a failure, so it has an exit code of its own.
type rejected struct{}

func (rejected) Error() string { return "the repair is rejected" }
func (rejected) ExitCode() int { return 1 }

type check struct {
	Name   string `json:"name"`
	Pass   bool   `json:"pass"`
	Detail string `json:"detail"`
}

type verdict struct {
	Pass   bool    `json:"pass"`
	Checks []check `json:"checks"`
}

type grader struct {
	shopURL string
	dsn     string
	// before is just before the first machine was paused for the copy. Later receipts belong to the original
	// only, so the copy may lack them. Zero means every receipt counts.
	before time.Time
	wait   time.Duration
}

func (g grader) grade(ctx context.Context, receipts []receipt) verdict {
	ctx, cancel := context.WithTimeout(ctx, g.wait)
	defer cancel()
	probe := order{ID: probePrefix + rand.Text(), Item: "probe", Qty: 1}

	// The order goes in first: a shop that was just restarted has an empty queue
	// and looks healthy until it has something to write. The shop may still be
	// starting; a repeat of the same id is stored once.
	placed := poll(ctx, func() error { return placeOrder(ctx, g.shopURL, probe) })
	// At the same time, so that a shop that never recovers uses up one wait, not
	// the new order's as well.
	checks := make([]check, 2)
	var wg sync.WaitGroup
	wg.Go(func() {
		healthCtx := ctx
		if placed != nil { // that used up ctx
			var cancel context.CancelFunc
			healthCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
		}
		checks[0] = g.checkHealth(healthCtx)
	})
	wg.Go(func() { checks[1] = g.checkNewOrder(ctx, probe, placed) })
	wg.Wait()
	// The wait above may have used up ctx; reading the database gets its own time.
	readCtx, cancelRead := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelRead()
	stored, err := g.storedOrders(readCtx)
	if err != nil {
		detail := "can't read the database: " + err.Error()
		checks = append(checks, check{"no confirmed order lost", false, detail}, check{"no order invented", false, detail})
	} else {
		checks = append(checks, compare(receipts, stored, g.before)...)
	}

	v := verdict{Pass: true, Checks: checks}
	for _, c := range checks {
		v.Pass = v.Pass && c.Pass
	}
	return v
}

func (g grader) checkHealth(ctx context.Context) check {
	c := check{Name: "shop healthy, queue empty"}
	err := poll(ctx, func() error {
		h, err := fetchHealth(ctx, g.shopURL)
		if err != nil {
			return err
		}
		if !h.Healthy || h.Queued > 0 {
			orders := "orders"
			if h.Queued == 1 {
				orders = "order"
			}
			return fmt.Errorf("%d %s waiting, the oldest for %.0f s", h.Queued, orders, h.OldestSeconds)
		}
		return nil
	})
	c.Pass, c.Detail = err == nil, "every order has been written"
	if err != nil {
		c.Detail = err.Error()
	}
	return c
}

func (g grader) checkNewOrder(ctx context.Context, probe order, placed error) check {
	c := check{Name: "a new order is stored"}
	err := placed
	if err == nil {
		err = poll(ctx, func() error {
			stored, err := g.storedOrders(ctx)
			if err != nil {
				return err
			}
			if stored[probe.ID] != probe {
				return errors.New("confirmed by the shop, but not in the database")
			}
			return nil
		})
	}
	c.Pass, c.Detail = err == nil, "placed and found in the database"
	if err != nil {
		c.Detail = err.Error()
	}
	return c
}

func (g grader) storedOrders(ctx context.Context) (map[string]order, error) {
	conn, err := pgx.Connect(ctx, g.dsn)
	if err != nil {
		return nil, err
	}
	defer closeConn(conn)
	rows, err := conn.Query(ctx, "SELECT id, item, qty FROM orders")
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[order])
	if err != nil {
		return nil, err
	}
	stored := make(map[string]order, len(list))
	for _, o := range list {
		stored[o.ID] = o
	}
	return stored, nil
}

// compare checks the database against the customers' receipts.
func compare(receipts []receipt, stored map[string]order, before time.Time) []check {
	known := make(map[string]bool, len(receipts))
	var due, lost, changed, invented int
	for _, r := range receipts {
		known[r.ID] = true
		got, ok := stored[r.ID]
		required := r.Confirmed && (before.IsZero() || r.At.Before(before))
		if required {
			due++
		}
		switch {
		case !ok && required:
			lost++
		case ok && got != r.order:
			changed++
		}
	}
	for id := range stored {
		if !known[id] && !strings.HasPrefix(id, probePrefix) {
			invented++
		}
	}
	return []check{
		{
			"no confirmed order lost", due > 0 && lost == 0 && changed == 0,
			fmt.Sprintf("%d confirmed, %d lost, %d changed", due, lost, changed),
		},
		{
			"no order invented", invented == 0,
			fmt.Sprintf("%d orders without a receipt", invented),
		},
	}
}

func fetchHealth(ctx context.Context, shopURL string) (health, error) {
	var h health
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, shopURL+"/health", nil)
	if err != nil {
		return h, err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return h, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return h, fmt.Errorf("the shop's health answer is not JSON (%s): %w", resp.Status, err)
	}
	return h, nil
}

// poll repeats f until it succeeds or ctx ends, and returns f's last own error.
func poll(ctx context.Context, f func() error) error {
	var last error
	for {
		err := f()
		if err == nil {
			return nil
		}
		if last == nil || ctx.Err() == nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return last
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func gradeCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("grade", flag.ExitOnError)
	shopURL := fs.String("shop", "http://localhost:8000", "the shop's address")
	dsn := fs.String("db", os.Getenv("SHOP_DB"), "Postgres connection string (default $SHOP_DB)")
	path := fs.String("receipts", "receipts.jsonl", "receipts written by load")
	before := fs.String("before", "", "when the first machine was paused for the copy (RFC 3339): later receipts need not be in it")
	wait := fs.Duration("wait", 20*time.Second, "how long the shop may take to recover")
	asJSON := fs.Bool("json", false, "print the verdict as JSON")
	_ = fs.Parse(args)
	if *dsn == "" {
		return errors.New("grade needs --db or SHOP_DB")
	}
	g := grader{shopURL: *shopURL, dsn: *dsn, wait: *wait}
	if *before != "" {
		t, err := time.Parse(time.RFC3339, *before)
		if err != nil {
			return err
		}
		g.before = t
	}
	receipts, err := readReceipts(*path)
	if err != nil {
		return err
	}
	if _, err := pgx.ParseConfig(*dsn); err != nil {
		return err
	}
	if !slices.ContainsFunc(receipts, func(r receipt) bool { return r.Confirmed }) {
		return fmt.Errorf("%s has no confirmed order to check", *path)
	}
	v := g.grade(ctx, receipts)
	if ctx.Err() != nil {
		return errors.New("interrupted before the verdict")
	}
	if *asJSON {
		if err := json.NewEncoder(os.Stdout).Encode(v); err != nil {
			return err
		}
	} else {
		for _, c := range v.Checks {
			mark := "PASS"
			if !c.Pass {
				mark = "FAIL"
			}
			fmt.Printf("%s  %-26s %s\n", mark, c.Name, c.Detail)
		}
	}
	if !v.Pass {
		return rejected{}
	}
	return nil
}

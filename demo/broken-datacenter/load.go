//go:build !machines

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

var items = []string{"apple", "bread", "cheese", "coffee"}

// receipt is what the customer knows about an order. An unconfirmed one may or
// may not have reached the shop.
type receipt struct {
	order
	Confirmed bool      `json:"confirmed"`
	At        time.Time `json:"at"`
}

var httpClient = &http.Client{Timeout: 5 * time.Second}

func placeOrder(ctx context.Context, shopURL string, o order) error {
	body, err := json.Marshal(o)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, shopURL+"/orders", bytes.NewReader(body))
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("the shop answered %s", resp.Status)
	}
	return nil
}

// load places orders at the given rate until ctx ends, writing one receipt each.
func load(ctx context.Context, shopURL string, out io.Writer, every time.Duration) (confirmed, unconfirmed int, err error) {
	enc := json.NewEncoder(out)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for i := 0; ; i++ {
		select {
		case <-ctx.Done():
			return confirmed, unconfirmed, nil
		case <-tick.C:
		}
		r := receipt{order: order{ID: rand.Text(), Item: items[i%len(items)], Qty: 1 + i%5}}
		// Not ctx: an order under way when the load stops still gets its receipt.
		r.Confirmed = placeOrder(context.Background(), shopURL, r.order) == nil
		r.At = time.Now()
		if r.Confirmed {
			confirmed++
		} else {
			unconfirmed++
		}
		if err := enc.Encode(r); err != nil {
			return confirmed, unconfirmed, err
		}
	}
}

func readReceipts(path string) ([]receipt, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var rs []receipt
	for dec := json.NewDecoder(f); ; {
		var r receipt
		if err := dec.Decode(&r); errors.Is(err, io.EOF) {
			return rs, nil
		} else if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		rs = append(rs, r)
	}
}

func loadCmd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	shopURL := fs.String("shop", "http://localhost:8000", "the shop's address")
	path := fs.String("receipts", "receipts.jsonl", "file to append receipts to")
	rate := fs.Int("rate", 20, "orders per second")
	length := fs.Duration("for", 0, "how long to run (default: until interrupted)")
	_ = fs.Parse(args)
	if *rate < 1 || *rate > 1000 {
		return errors.New("--rate must be between 1 and 1000")
	}
	if *length > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *length)
		defer cancel()
	}
	f, err := os.OpenFile(*path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	confirmed, unconfirmed, err := load(ctx, *shopURL, f, time.Second/time.Duration(*rate))
	fmt.Printf("%d orders confirmed, %d not\n", confirmed, unconfirmed)
	return errors.Join(err, f.Close())
}

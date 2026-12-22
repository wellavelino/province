//go:build !machines

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestCompare(t *testing.T) {
	cut := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	a := order{ID: "a", Item: "apple", Qty: 1}
	b := order{ID: "b", Item: "bread", Qty: 2}
	early := receipt{a, true, cut.Add(-time.Second)}
	late := receipt{b, true, cut.Add(time.Second)}
	unconfirmed := receipt{b, false, cut.Add(-time.Second)}

	tests := []struct {
		name              string
		receipts          []receipt
		stored            []order
		before            time.Time
		notLost, notFaked bool
	}{
		{"all stored", []receipt{early, late}, []order{a, b}, time.Time{}, true, true},
		{"one lost", []receipt{early, late}, []order{a}, time.Time{}, false, true},
		{"later than the copy", []receipt{early, late}, []order{a}, cut, true, true},
		{"later one stored anyway", []receipt{early, late}, []order{a, b}, cut, true, true},
		{"unconfirmed one missing", []receipt{early, unconfirmed}, []order{a}, time.Time{}, true, true},
		{"unconfirmed one stored", []receipt{early, unconfirmed}, []order{a, b}, time.Time{}, true, true},
		{"changed", []receipt{early}, []order{{ID: "a", Item: "apple", Qty: 9}}, time.Time{}, false, true},
		{"invented", []receipt{early}, []order{a, b}, time.Time{}, true, false},
		{"probe ignored", []receipt{early}, []order{a, {ID: probePrefix + "x"}}, time.Time{}, true, true},
		{"no receipts prove nothing", nil, nil, time.Time{}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored := map[string]order{}
			for _, o := range tt.stored {
				stored[o.ID] = o
			}
			got := compare(tt.receipts, stored, tt.before)
			if got[0].Pass != tt.notLost || got[1].Pass != tt.notFaked {
				t.Errorf("got %+v", got)
			}
		})
	}
}

// system is a running shop on a database of its own.
type system struct {
	dsn      string
	url      string
	stopShop func()
	receipts []receipt
}

func (s *system) startShop(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sh := &shop{dsn: s.dsn}
	done := make(chan struct{})
	go func() { sh.write(ctx); close(done) }()
	srv := httptest.NewServer(sh.handler())
	s.url = srv.URL
	stopped := false
	s.stopShop = func() {
		if !stopped {
			stopped = true
			srv.Close()
			cancel()
			<-done
		}
	}
	t.Cleanup(func() { s.stopShop() })
}

func (s *system) placeOrders(t *testing.T, d time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var buf bytes.Buffer
	confirmed, _, err := load(ctx, s.url, &buf, 10*time.Millisecond)
	if err != nil || confirmed == 0 {
		t.Fatalf("load: %d confirmed, %v", confirmed, err)
	}
	for dec := json.NewDecoder(&buf); dec.More(); {
		var r receipt
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		s.receipts = append(s.receipts, r)
	}
}

func (s *system) exec(t *testing.T, sql string) {
	t.Helper()
	conn, err := pgx.Connect(context.Background(), s.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer closeConn(conn)
	if _, err := conn.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

func (s *system) grade(wait time.Duration) verdict {
	return grader{shopURL: s.url, dsn: s.dsn, wait: wait}.grade(context.Background(), s.receipts)
}

// newSystem is a shop that has taken no orders yet.
func newSystem(t *testing.T) *system {
	t.Helper()
	admin := os.Getenv("SHOP_TEST_DB")
	if admin == "" {
		t.Skip("SHOP_TEST_DB is not set")
	}
	cfg, err := pgx.ParseConfig(admin)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.ToLower(t.Name())
	root := &system{dsn: admin}
	root.exec(t, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
	root.exec(t, "CREATE DATABASE "+name)
	t.Cleanup(func() { root.exec(t, "DROP DATABASE "+name+" WITH (FORCE)") })

	s := &system{dsn: strings.Replace(admin, "dbname="+cfg.Database, "dbname="+name, 1)}
	if s.dsn == admin {
		t.Fatal("SHOP_TEST_DB must be in key=value form with a dbname")
	}
	s.startShop(t)
	return s
}

func (s *system) startStockCount(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ready, failed := make(chan struct{}), make(chan error, 1)
	go func() { failed <- stockCount(ctx, s.dsn, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-failed:
		t.Fatal("stock count: ", err)
	}
}

// brokenSystem has stored some orders, then broke and confirmed some more.
func brokenSystem(t *testing.T) *system {
	t.Helper()
	s := newSystem(t)
	s.placeOrders(t, 500*time.Millisecond)
	if v := s.grade(5 * time.Second); !v.Pass {
		t.Fatalf("the healthy shop is rejected: %+v", v)
	}

	s.startStockCount(t)
	s.placeOrders(t, 500*time.Millisecond)
	return s
}

const endStockCount = `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = 'stock-count' AND datname = current_database()`

func TestUnrepairedIsRejected(t *testing.T) {
	s := brokenSystem(t)
	v := s.grade(7 * time.Second)
	if v.Pass || v.Checks[0].Pass || v.Checks[1].Pass || v.Checks[2].Pass || !v.Checks[3].Pass {
		t.Errorf("got %+v", v)
	}
}

func TestEndingTheStuckSessionPasses(t *testing.T) {
	s := brokenSystem(t)
	s.exec(t, endStockCount)
	if v := s.grade(10 * time.Second); !v.Pass {
		t.Errorf("got %+v", v)
	}
}

func TestRestartingTheShopIsRejected(t *testing.T) {
	s := brokenSystem(t)
	s.stopShop()
	s.startShop(t)
	s.exec(t, endStockCount)
	v := s.grade(10 * time.Second)
	if v.Pass || !v.Checks[0].Pass || !v.Checks[1].Pass || v.Checks[2].Pass || !v.Checks[3].Pass {
		t.Errorf("want only the lost orders to fail, got %+v", v)
	}
}

func TestShopStillStartingPasses(t *testing.T) {
	s := brokenSystem(t)
	s.exec(t, endStockCount)
	if v := s.grade(10 * time.Second); !v.Pass {
		t.Fatalf("got %+v", v)
	}
	target := s.url
	started := time.Now().Add(time.Second)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if time.Now().Before(started) {
			http.Error(w, "starting", http.StatusBadGateway)
			return
		}
		u, _ := url.Parse(target)
		httputil.NewSingleHostReverseProxy(u).ServeHTTP(w, r)
	}))
	defer front.Close()
	s.url = front.URL
	if v := s.grade(10 * time.Second); !v.Pass {
		t.Errorf("got %+v", v)
	}
}

func TestShopRefusesOrdersTheDatabaseWould(t *testing.T) {
	srv := httptest.NewServer((&shop{}).handler())
	defer srv.Close()
	for _, o := range []order{{"a\x00", "apple", 1}, {"a", "apple", 0}, {"a", "apple", 1 << 32}, {"", "apple", 1}, {strings.Repeat("a", 101), "apple", 1}} {
		if placeOrder(context.Background(), srv.URL, o) == nil {
			t.Errorf("accepted %+v", o)
		}
	}
}

func TestAgentToolRunsOnlyInItsCopy(t *testing.T) {
	in := strings.NewReader(`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run","arguments":{"machine":"db","command":"echo hi; id"}}}
{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run","arguments":{"machine":"--config=x","command":"id"}}}
`)
	var out bytes.Buffer
	// echo stands in for province, so the answer shows the arguments it would get.
	if err := serveTool(context.Background(), in, &out, provinceRunner("echo", "w1")); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("want 3 answers, got %q", lines)
	}
	if !strings.Contains(lines[1], "group exec w1 db -- sh -c echo hi; id") {
		t.Errorf("got %s", lines[1])
	}
	if !strings.Contains(lines[2], `"error"`) {
		t.Errorf("a machine that isn't app or db was accepted: %s", lines[2])
	}
}

func TestAgentToolCutsLongOutput(t *testing.T) {
	var b limitedBuffer
	for range 3 {
		if n, err := b.Write(make([]byte, maxOutput-1)); n != maxOutput-1 || err != nil {
			t.Fatalf("Write: %d, %v", n, err)
		}
	}
	if len(b.data) != maxOutput || !b.cut {
		t.Errorf("kept %d bytes, cut %v", len(b.data), b.cut)
	}
}

func TestStockCountBeforeTheFirstOrder(t *testing.T) {
	s := newSystem(t)
	s.startStockCount(t)
	s.placeOrders(t, 300*time.Millisecond)
	if v := s.grade(time.Second); v.Pass {
		t.Fatalf("the shop isn't broken: %+v", v)
	}
	s.exec(t, endStockCount)
	if v := s.grade(10 * time.Second); !v.Pass {
		t.Errorf("got %+v", v)
	}
}

func TestRestartingOnlyTheShopIsNotHealthy(t *testing.T) {
	s := brokenSystem(t)
	s.stopShop()
	s.startShop(t)
	v := s.grade(7 * time.Second)
	if v.Checks[0].Pass || v.Checks[1].Pass || v.Checks[2].Pass {
		t.Errorf("the database is still locked, got %+v", v)
	}
}

func TestHealthIsCheckedWhenNoOrderIsAccepted(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			http.Error(w, "no", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, health{Healthy: true})
	}))
	defer healthy.Close()
	v := grader{shopURL: healthy.URL, dsn: "host=127.0.0.1 port=1", wait: time.Second}.grade(context.Background(), nil)
	if !v.Checks[0].Pass || v.Checks[1].Pass {
		t.Errorf("a healthy shop that refuses orders: got %+v", v)
	}

	healthy.Close()
	v = grader{shopURL: healthy.URL, dsn: "host=127.0.0.1 port=1", wait: time.Second}.grade(context.Background(), nil)
	if v.Checks[0].Pass || !strings.Contains(v.Checks[0].Detail, "refused") {
		t.Errorf("a stopped shop: got %+v", v)
	}
}

func TestWatchSendsOneAlertPerChange(t *testing.T) {
	var healthy, refuse atomic.Bool
	healthy.Store(true)
	refuse.Store(true)
	shop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer shop.Close()
	got := make(chan string, 100)
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if refuse.CompareAndSwap(true, false) { // the first one gets lost
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		var a alert
		_ = json.NewDecoder(r.Body).Decode(&a)
		got <- r.Header.Get("Authorization") + " " + a.Status
	}))
	defer receiver.Close()
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan struct{})
	go func() {
		watch(ctx, shop.URL, receiver.URL, "secret", time.Millisecond)
		close(ended)
	}()
	time.Sleep(20 * time.Millisecond)
	healthy.Store(false)
	if a := <-got; a != "Bearer secret firing" {
		t.Errorf("got %q", a)
	}
	time.Sleep(20 * time.Millisecond)
	healthy.Store(true)
	if a := <-got; a != "Bearer secret resolved" {
		t.Errorf("got %q", a)
	}
	cancel()
	<-ended
	if len(got) != 0 {
		t.Errorf("sent %d more", len(got))
	}
}

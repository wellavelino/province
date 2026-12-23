package env

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/run/runtest"
	"github.com/wellavelino/province/internal/virtax"
)

func TestParseConnProbe(t *testing.T) {
	e := parseConnProbe(`tools
addr lo 127.0.0.1
addr eth0 10.64.1.2
addr eth0 ::1%x;}}table"q"{
addr tailscale0 100.64.0.7
reserved 1,2-3
  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:1538 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   1: 0100007F:1538 0100007F:9C40 01 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   2: 0200400A:9C41 0300400A:1538 01 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   3: 0200400A:9C42 0300400A:1538 06 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
   4: 07004064:9C43 08004064:1538 01 00000000:00000000 00:00000000 00000000     0        0 1 1 0 100 0 0 10 0
  sl  local_address                         remote_address                        st
   0: 0000000000000000FFFF00000200400A:9C44 0000000000000000FFFF00000300400A:1538 08 00000000:00000000
   1: 000080FE000000000000000001000000:9C45 000080FE000000000000000002000000:1538 01 00000000:00000000
`)
	db := netip.MustParseAddrPort("10.64.0.3:5432")
	want := []conn{{netip.MustParseAddrPort("10.64.0.2:40001"), db}, {netip.MustParseAddrPort("10.64.0.2:40004"), db}}
	if got := e.conns; !slices.Equal(got, want) || !e.tools || e.reserved != "1,2-3" || e.now != netip.MustParseAddr("10.64.1.2") {
		t.Fatalf("%v, tools %v, now %v; want %v", got, e.tools, e.now, want)
	}
}

// probe is what connProbe prints in a machine now at 10.64.1.<n> that was at
// 10.64.0.<n> and has a connection for each of lines.
func probe(n int, lines ...string) string {
	return fmt.Sprintf("tools\naddr lo 127.0.0.1\naddr eth0 10.64.1.%d\n%s\n", n, strings.Join(lines, "\n"))
}

const (
	appToDB  = " 1: 0200400A:9C41 0300400A:1538 01 x"
	dbToApp  = " 1: 0300400A:1538 0200400A:9C41 01 x"
	halfOpen = " 2: 0300400A:1538 0200400A:9C49 01 x" // the app gave it up
)

// scripts answers the commands in machine id in turn.
func scripts(f *runtest.Fake, id, probe string) {
	f.On(vx("machine exec "+id+" --no-terminal --input -- bash -s"), runtest.Response{Stdout: probe})
}

func TestGroupForkKeepsConnections(t *testing.T) {
	r, f := newGroupRig(t, func(f *runtest.Fake) {
		scripts(f, "a1", probe(2, appToDB))
		scripts(f, "b1", probe(3, "reserved 39000-39005", dbToApp, halfOpen))
	})
	res, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1", "c2"})
	if err != nil || len(res.Warnings) > 0 {
		t.Fatal(err, res)
	}
	if g, err := r.m.GroupShow("c1"); err != nil || g.Connections != 1 || res.Copies[1].Connections != 0 {
		t.Fatalf("record = %+v, %v; c2 = %+v", g, err, res.Copies[1])
	}
	in, out := map[string]int{}, map[string]int{}
	for i, c := range f.Calls() {
		if len(c.Argv) < 4 || c.Argv[2] != "exec" {
			continue
		}
		switch id := c.Argv[3]; {
		case strings.Contains(c.Stdin, "chain incoming"):
			in[id] = i
			if id == "b1" && !strings.Contains(c.Stdin, `ip addr replace 10.64.0.3/32 dev lo
echo 5432,39000-39005 >/proc/sys/net/ipv4/ip_local_reserved_ports
`) {
				t.Errorf("incoming of the db:\n%s", c.Stdin)
			}
			if id == "b1" && !strings.Contains(c.Stdin, "ip saddr 10.64.1.2 ip daddr 10.64.1.3 tcp sport . tcp dport { 40001 . 5432 } ip saddr set 10.64.0.2 ip daddr set 10.64.0.3 notrack\n") {
				t.Errorf("incoming of the db:\n%s", c.Stdin)
			}
		case strings.Contains(c.Stdin, "chain outgoing"):
			out[id] = i
			if id == "b1" && !strings.Contains(c.Stdin, "ip saddr 10.64.0.3 ip daddr 10.64.0.2 tcp sport . tcp dport { 5432 . 40001 } ip saddr set 10.64.1.3 ip daddr set 10.64.1.2\n") {
				t.Errorf("outgoing of the db:\n%s", c.Stdin)
			}
		}
	}
	if len(in) != 2 || len(out) != 2 || max(in["a1"], in["b1"]) > min(out["a1"], out["b1"]) {
		t.Fatalf("incoming %v must be in all machines before outgoing %v", in, out)
	}
}

// What stops the connections from being kept is a warning: the copy is made.
func TestGroupForkCannotKeepConnections(t *testing.T) {
	many := func(self, peer string, own bool) []string {
		var out []string
		for i := range maxKept + 1 {
			a, b := fmt.Sprintf("%04X", 40000+i), "1538"
			if own {
				a, b = b, a
			}
			out = append(out, fmt.Sprintf(" 1: %s:%s %s:%s 01 x", self, a, peer, b))
		}
		return out
	}
	for name, tc := range map[string]struct {
		app, db string
		want    string
	}{
		"no nft":         {strings.TrimPrefix(probe(2, appToDB), "tools\n"), probe(3, dbToApp), "nftables"},
		"two addresses":  {probe(2, "addr eth0 10.64.1.9", appToDB), probe(3, dbToApp), "exactly one"},
		"address in use": {probe(2, "addr docker0 10.64.0.3", appToDB), probe(3, dbToApp), "in use"},
		// The db also says it had the app's address, to get its connections.
		"address claimed twice": {probe(2, appToDB), probe(3, dbToApp, appToDB), "had the same address"},
		"several addresses":     {probe(2, appToDB, " 1: 0900400A:9C41 0300400A:1538 01 x"), probe(3, dbToApp, " 1: 0300400A:1538 0900400A:9C41 01 x"), "several addresses"},
		"new address twice":     {probe(2, appToDB), probe(2, dbToApp), "have the same address"},
		"too many":              {probe(2, many("0200400A", "0300400A", false)...), probe(3, many("0300400A", "0200400A", true)...), "at most 500"},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := newGroupRig(t, func(f *runtest.Fake) {
				scripts(f, "a1", tc.app)
				scripts(f, "b1", tc.db)
			})
			res, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"})
			if err != nil || !res.Copies[0].Ready || res.Copies[0].Connections != 0 {
				t.Fatal(err, res)
			}
			if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "copy c1") || !strings.Contains(res.Warnings[0], tc.want) {
				t.Fatalf("warnings = %q", res.Warnings)
			}
		})
	}
	// Half of the rules would let the db get what the app sends, unanswered.
	t.Run("rules fail in one machine", func(t *testing.T) {
		r, f := newGroupRig(t, func(f *runtest.Fake) {
			scripts(f, "a1", probe(2, appToDB))
			scripts(f, "b1", probe(3, "reserved 7", dbToApp))
		})
		failing := &failOn{Fake: f, id: "b1", stdin: "chain outgoing"}
		r.m.Virtax = func(config.Host) *virtax.Client { return &virtax.Client{Runner: failing, Log: io.Discard} }
		res, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"})
		if err != nil || len(res.Warnings) != 1 || res.Copies[0].Connections != 0 {
			t.Fatal(err, res)
		}
		undone := ""
		for _, c := range f.Calls() {
			if strings.Contains(c.Stdin, "nft delete table") {
				undone += c.Argv[3] + c.Stdin
			}
		}
		for _, want := range []string{"a1", "b1", "ip addr del 10.64.0.2/32 dev lo", "ip addr del 10.64.0.3/32 dev lo", "echo '7' >"} {
			if !strings.Contains(undone, want) {
				t.Errorf("no %q in:\n%s", want, undone)
			}
		}
	})
	t.Run("exec fails", func(t *testing.T) {
		r, _ := newGroupRig(t, func(f *runtest.Fake) {
			f.On(vx("machine exec a1 --no-terminal --input"), runtest.Response{Err: &run.ExitError{Cmd: "vx", Code: 1}})
		})
		res, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"})
		if err != nil || len(res.Warnings) != 1 {
			t.Fatal(err, res)
		}
	})
}

// failOn fails the commands in machine id whose stdin holds stdin.
type failOn struct {
	*runtest.Fake
	id, stdin string
}

func (f *failOn) Run(ctx context.Context, c run.Cmd) error {
	if len(c.Args) > 2 && c.Args[2] == f.id && c.Stdin != nil {
		b, err := io.ReadAll(c.Stdin)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), f.stdin) {
			return &run.ExitError{Cmd: "vx", Code: 1}
		}
		c.Stdin = bytes.NewReader(b)
	}
	return f.Fake.Run(ctx, c)
}

func TestLimitedBuffer(t *testing.T) {
	b := limitedBuffer{left: 5}
	if n, err := io.Copy(&b, strings.NewReader("12345")); n != 5 || err != nil || b.buf.String() != "12345" {
		t.Fatal(n, err)
	}
	if _, err := io.Copy(&b, strings.NewReader("6")); err == nil || b.buf.Len() != 5 {
		t.Fatal("took more than its limit")
	}
}

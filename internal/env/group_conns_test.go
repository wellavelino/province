package env

import (
	"bytes"
	"context"
	"encoding/json"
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
	at := netip.MustParseAddrPort
	db := at("10.64.0.3:5432")
	want := []conn{{at("127.0.0.1:5432"), at("127.0.0.1:40000")}, {at("10.64.0.2:40001"), db}, {at("100.64.0.7:40003"), at("100.64.0.8:5432")}, {at("10.64.0.2:40004"), db}}
	if !slices.Equal(e.conns, want) || !e.tools || e.reserved != "1,2-3" {
		t.Fatalf("%+v; want %v", e, want)
	}
}

// probe is what connProbe prints in a machine with a connection for each of
// lines. The app was at 10.64.0.2 and the db at 10.64.0.3.
func probe(lines ...string) string { return "tools\n" + strings.Join(lines, "\n") + "\n" }

const (
	appToDB  = " 1: 0200400A:9C41 0300400A:1538 01 x"
	dbToApp  = " 1: 0300400A:1538 0200400A:9C41 01 x"
	halfOpen = " 2: 0300400A:1538 0200400A:9C49 01 x" // the app gave it up
)

// scripts answers the commands in machine id in turn.
func scripts(f *runtest.Fake, id, probe string) {
	f.On(vx("machine exec "+id+" --no-terminal --input -- timeout -k 1 5 bash -s"), runtest.Response{Stdout: probe})
}

func TestGroupForkKeepsConnections(t *testing.T) {
	r, f := newGroupRig(t, func(f *runtest.Fake) {
		scripts(f, "a1", probe(appToDB))
		scripts(f, "b1", probe("reserved 39000-39005", dbToApp, halfOpen))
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
echo '5432,39000-39005' | cat >/proc/sys/net/ipv4/ip_local_reserved_ports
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
		"no nft":   {strings.TrimPrefix(probe(appToDB), "tools\n"), probe(dbToApp), "nftables"},
		"too many": {probe(many("0200400A", "0300400A", false)...), probe(many("0300400A", "0200400A", true)...), "at most 500"},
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
			scripts(f, "a1", probe(appToDB))
			scripts(f, "b1", probe("reserved 7", dbToApp))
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
		for _, want := range []string{"a1", "b1", "ip addr del 10.64.0.2/32 dev lo", "ip addr del 10.64.0.3/32 dev lo", "echo '7' | cat >"} {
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

// A machine can say what it likes about its connections. That must not get it
// one of another machine's, nor one to a machine outside the group.
func TestPlanConnsIgnoresFalseClaims(t *testing.T) {
	var nets []connNet
	for i := range 3 {
		nets = append(nets, connNet{netip.AddrFrom4([4]byte{10, 64, 0, byte(i + 2)}), netip.AddrFrom4([4]byte{10, 64, 1, byte(i + 2)})})
	}
	const (
		appToOther = " 1: 0200400A:9C41 0900400A:1538 01 x"
		otherToApp = " 1: 0900400A:1538 0200400A:9C41 01 x"
	)
	plan := func(app, db, cache string) ([]connPlan, int) {
		plans, kept, reason := planConns(nets, []connEnd{parseConnProbe(app), parseConnProbe(db), parseConnProbe(cache)})
		if reason != "" {
			t.Fatal(reason)
		}
		return plans, kept
	}
	plans, kept := plan(probe(appToDB, appToOther), probe(dbToApp), probe(dbToApp, appToDB, otherToApp))
	if script := plans[0].outgoing(); kept != 1 || plans[2].kept || strings.Contains(script, "10.64.1.4") || strings.Contains(script, "10.64.0.9") {
		t.Fatalf("kept %d, app:\n%s", kept, script)
	}
	// The app no longer has its end.
	if _, kept := plan(probe(), probe(dbToApp), probe(appToDB)); kept != 0 {
		t.Fatalf("kept %d", kept)
	}
}

func TestConnNets(t *testing.T) {
	var list []virtax.Machine
	if err := json.Unmarshal([]byte(`[{"id":"m1","shape":{"devices":[{"kind":"block","name":"boot"},{"kind":"net","name":"eth0","address":"10.64.0.2"}]}},
		{"id":"a1","shape":{"devices":[{"kind":"net","name":"eth0","address":"10.64.1.2"}]}}, {"id":"b1"}]`), &list); err != nil {
		t.Fatal(err)
	}
	env := []*Metadata{{Name: "app", Instance: "m1"}}
	nets, err := connNets(list, env, &GroupCopy{Machines: []GroupMachine{{Instance: "a1"}}})
	if err != nil || fmt.Sprint(nets[0].old, nets[0].now) != "10.64.0.2 10.64.1.2" {
		t.Fatal(nets, err)
	}
	for _, id := range []string{"b1", "gone"} {
		if _, err := connNets(list, env, &GroupCopy{Machines: []GroupMachine{{Instance: id}}}); err == nil {
			t.Errorf("no error for %s", id)
		}
	}
}

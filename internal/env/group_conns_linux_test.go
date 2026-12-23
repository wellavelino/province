package env

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/virtax"
)

// netnsRunner runs a `vx machine exec <id>` in the network namespace pt-<id>.
// A script for machine fail that holds "chain outgoing" fails.
type netnsRunner struct {
	run.Runner
	fail string
}

func (r netnsRunner) Run(ctx context.Context, c run.Cmd) error {
	b, err := io.ReadAll(c.Stdin)
	if err != nil {
		return err
	}
	if c.Args[2] == r.fail && bytes.Contains(b, []byte("chain outgoing")) {
		return errors.New("failed on purpose")
	}
	c.Stdin = bytes.NewReader(b)
	args := append([]string{"netns", "exec", "pt-" + c.Args[2]}, c.Args[6:]...)
	cmd := exec.CommandContext(ctx, "ip", args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, os.Stderr
	return cmd.Run()
}

// inNetns runs f in the network namespace of machine id. Sockets it makes
// stay there.
func inNetns(t *testing.T, id string, f func() error) {
	t.Helper()
	done := make(chan error)
	go func() {
		runtime.LockOSThread() // and never unlock: the thread ends with f
		fd, err := unix.Open("/run/netns/pt-"+id, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			err = errors.Join(unix.Setns(fd, unix.CLONE_NEWNET), unix.Close(fd))
		}
		if err == nil {
			err = f()
		}
		done <- err
	}()
	if err := <-done; err != nil {
		t.Fatalf("in %s: %v", id, err)
	}
}

func sh(t *testing.T, script string) {
	t.Helper()
	if out, err := exec.Command("bash", "-ec", script).CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", script, err, out)
	}
}

// TestKeepConnectionsForReal gives three network namespaces new addresses
// while connections between them are in use, as a copy does. It needs root,
// ip and nft: PROVINCE_TEST_NETNS=1 go test ./internal/env -run ForReal
func TestKeepConnectionsForReal(t *testing.T) {
	if os.Getenv("PROVINCE_TEST_NETNS") == "" {
		t.Skip("PROVINCE_TEST_NETNS is not set")
	}
	ids := []string{"app", "db", "cache"}
	t.Cleanup(func() {
		for _, id := range append(ids, "net") {
			_ = exec.Command("ip", "netns", "del", "pt-"+id).Run()
		}
	})
	sh(t, "ip netns add pt-net; ip -n pt-net link add br0 type bridge; ip -n pt-net link set br0 up")
	for i, id := range ids {
		sh(t, fmt.Sprintf(`ip netns add pt-%[1]s
ip link add eth0 netns pt-%[1]s type veth peer name %[1]s netns pt-net
ip -n pt-net link set %[1]s master br0 up
ip -n pt-%[1]s link set lo up; ip -n pt-%[1]s link set eth0 up
ip -n pt-%[1]s addr add 10.64.0.%[2]d/24 dev eth0`, id, i+2))
	}
	// Few ports, so that new connections would soon get one in use.
	sh(t, "ip netns exec pt-app bash -c 'echo 40000 40099 >/proc/sys/net/ipv4/ip_local_port_range; echo 39000 >/proc/sys/net/ipv4/ip_local_reserved_ports'")

	echo := func(id string) {
		inNetns(t, id, func() error {
			l, err := net.Listen("tcp", ":5432") // on IPv6 too, as most servers
			if err != nil {
				return err
			}
			t.Cleanup(func() { _ = l.Close() })
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
				}
			}()
			return nil
		})
	}
	echo("db")
	echo("cache")
	dial := func(id, addr string) (c net.Conn) {
		inNetns(t, id, func() (err error) {
			c, err = net.DialTimeout("tcp", addr+":5432", 3*time.Second)
			return err
		})
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
	talk := func(c net.Conn, s string) error {
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := fmt.Fprintln(c, s); err != nil {
			return err
		}
		got, err := bufio.NewReader(c).ReadString('\n')
		if err == nil && got != s+"\n" {
			err = fmt.Errorf("got %q", got)
		}
		return err
	}
	var open []net.Conn
	for range 30 {
		open = append(open, dial("app", "10.64.0.3"))
	}
	// So many that the list of their ports is long.
	for i := range 250 {
		inNetns(t, "db", func() error {
			d := net.Dialer{LocalAddr: &net.TCPAddr{Port: 20000 + 7*i}, Timeout: 3 * time.Second}
			c, err := d.Dial("tcp", "10.64.0.4:5432")
			if err == nil {
				t.Cleanup(func() { _ = c.Close() })
				open = append(open, c)
			}
			return err
		})
	}
	open = append(open, dial("app", "10.64.0.4"), dial("db", "10.64.0.4"), dial("db", "10.64.0.3")) // the last to itself
	for _, c := range open {
		if err := talk(c, "before"); err != nil {
			t.Fatal(err)
		}
	}

	g := &GroupCopy{}
	var nets []connNet
	for i, id := range ids {
		g.Machines = append(g.Machines, GroupMachine{Env: id, Instance: id})
		nets = append(nets, connNet{netip.AddrFrom4([4]byte{10, 64, 0, byte(i + 2)}), netip.AddrFrom4([4]byte{10, 64, 1, byte(i + 2)})})
		// Like virtax, the network drops packets from any other address.
		sh(t, fmt.Sprintf(`ip -n pt-%[1]s addr flush dev eth0; ip -n pt-%[1]s addr add 10.64.1.%[2]d/24 dev eth0
ip -n pt-%[1]s route add default via 10.64.1.1
ip netns exec pt-net nft 'add table netdev g; add chain netdev g %[1]s { type filter hook ingress device %[1]s priority 0; }; add rule netdev g %[1]s ip saddr != 10.64.1.%[2]d drop'`, id, i+2))
	}
	sh(t, "ip -n pt-net addr add 10.64.1.1/24 dev br0; ip netns exec pt-net bash -c 'echo 1 >/proc/sys/net/ipv4/ip_forward'")
	// The programs run on, and send, before their connections are kept.
	answers := make(chan error)
	for i, c := range open {
		go func() { answers <- talk(c, fmt.Sprintf("after %d", i)) }()
	}
	time.Sleep(300 * time.Millisecond)

	m := &Manager{}
	state := func() string {
		out, err := exec.Command("bash", "-ec", `for id in app db cache; do ip netns exec pt-$id bash -ec '
			ip -4 -o addr show dev lo; cat /proc/sys/net/ipv4/ip_local_reserved_ports; nft list ruleset'; done`).CombinedOutput()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	was := state()
	// When it fails halfway, nothing of it stays, and it can be tried again.
	if kept, err := m.keepConnections(ctx, &virtax.Client{Runner: netnsRunner{fail: "db"}, Log: io.Discard}, g, nets); err == nil || kept != 0 || strings.Contains(err.Error(), "new copy") {
		t.Fatalf("kept %d, %v", kept, err)
	}
	if is := state(); is != was {
		t.Fatalf("before:\n%s\nafter it failed:\n%s", was, is)
	}
	kept, err := m.keepConnections(ctx, &virtax.Client{Runner: netnsRunner{}, Log: io.Discard}, g, nets)
	if err != nil || kept != len(open) {
		t.Fatalf("kept %d of %d: %v", kept, len(open), err)
	}
	for range open {
		if err := <-answers; err != nil {
			t.Error(err)
		}
	}
	// Big transfers, so that segmentation offload is in play.
	big := strings.Repeat("x", 1<<20)
	if err := talk(open[0], big); err != nil {
		t.Error(err)
	}
	// 69 ports are left: new connections get all of them and none in use.
	for range 60 {
		if err := talk(dial("app", "10.64.1.3"), "new"); err != nil {
			t.Fatal(err)
		}
	}
	reserved := func(id string) string {
		out, err := exec.Command("ip", "netns", "exec", "pt-"+id, "cat", reservedPorts).Output()
		if err != nil {
			t.Fatal(err)
		}
		return "," + strings.TrimSpace(string(out)) + ","
	}
	if got := reserved("app"); !strings.Contains(got, ",39000,") {
		t.Fatalf("app: %s", got)
	}
	db := reserved("db")
	for i := range 250 {
		if want := fmt.Sprintf(",%d,", 20000+7*i); !strings.Contains(db, want) {
			t.Errorf("port %s is not reserved", want)
		}
	}
	if n := strings.Count(db, ","); n != 252+1 { // the 250, 5432 and the one it reached the cache from
		t.Errorf("%d ports reserved: %s", n-1, db)
	}
	for _, c := range open {
		if err := talk(c, "still"); err != nil {
			t.Error(err)
		}
	}
}

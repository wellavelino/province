package env

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/virtax"
)

// A machine of a copy has a new address, but the programs in it hold
// connections between the old ones. keepConnections lets those go on: each
// machine gets its old address back on lo, where only its own programs see
// it, and translates the packets of exactly those connections between the old
// addresses, which the programs know, and the new ones, which the network
// takes. New connections use the new addresses and are not translated.

const (
	// maxKept is the most connections of one copy that are kept: their ports
	// must fit in one write to ip_local_reserved_ports, of a page at most.
	maxKept = 500
	// keepTimeout is how long keepConnections may take for one copy.
	keepTimeout = 20 * time.Second
)

// connProbe prints whether the tools are there, the machine's addresses and
// its connections.
const connProbe = `command -v ip >/dev/null && command -v nft >/dev/null && echo tools
ip -4 -o addr show 2>/dev/null | while read -r _ dev _ addr _; do echo "addr $dev ${addr%/*}"; done
cat /proc/net/tcp /proc/net/tcp6 2>/dev/null
true
`

// conn is a TCP connection as the machine on one end of it sees it.
type conn struct{ self, peer netip.AddrPort }

// connEnd is what connProbe found in a machine.
type connEnd struct {
	tools bool
	addrs []netip.Addr
	now   netip.Addr // on the copy's network; not valid if there is none, or several
	conns []conn
}

func parseConnProbe(out string) connEnd {
	var e connEnd
	eth0 := 0
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		switch {
		case len(f) == 1 && f[0] == "tools":
			e.tools = true
		case len(f) == 3 && f[0] == "addr":
			a, err := netip.ParseAddr(f[2])
			if err != nil {
				continue
			}
			e.addrs = append(e.addrs, a)
			if f[1] == "eth0" {
				eth0++
				e.now = a
			}
		case len(f) > 3 && strings.HasSuffix(f[0], ":"):
			self, ok1 := parseProcAddr(f[1])
			peer, ok2 := parseProcAddr(f[2])
			if ok1 && ok2 && openState(f[3]) {
				e.conns = append(e.conns, conn{self, peer})
			}
		}
	}
	if eth0 != 1 {
		e.now = netip.Addr{}
	}
	// Loopback, and addresses the machine still has, such as Tailscale's.
	e.conns = slices.DeleteFunc(e.conns, func(c conn) bool {
		return c.self.Addr().IsLoopback() || slices.Contains(e.addrs, c.self.Addr())
	})
	return e
}

// openState reports whether a state of /proc/net/tcp is one in which a
// connection can still carry data: not one that is being opened (02, 03),
// is over (06, 07, 0C) or only listens (0A).
func openState(s string) bool {
	return slices.Contains([]string{"01", "04", "05", "08", "09", "0B"}, s)
}

// parseProcAddr reads an address of /proc/net/tcp or tcp6, whose 32-bit words
// are in the machine's byte order. IPv4 in IPv6, as a program that listens
// on both has it, becomes IPv4. Other IPv6 is refused.
func parseProcAddr(s string) (netip.AddrPort, bool) {
	host, port, _ := strings.Cut(s, ":")
	b, err := hex.DecodeString(host)
	p, perr := strconv.ParseUint(port, 16, 16)
	if err != nil || perr != nil || len(b)%4 != 0 {
		return netip.AddrPort{}, false
	}
	for i := 0; i < len(b); i += 4 {
		binary.BigEndian.PutUint32(b[i:], binary.LittleEndian.Uint32(b[i:]))
	}
	a, ok := netip.AddrFromSlice(b)
	a = a.Unmap()
	return netip.AddrPortFrom(a, uint16(p)), ok && a.Is4()
}

// connPath is a pair of old addresses, and where the peer is now.
type connPath struct{ self, peer, peerNow netip.Addr }

// connPlan is what one machine needs to keep its connections.
type connPlan struct {
	old   map[netip.Addr]bool // its old addresses
	ports map[uint16]bool     // its own ports
	pairs map[connPath][]conn
}

// planConns finds the connections that both ends still have, and what each
// machine needs for them. The reason is not "" if there are some, but they
// can't be kept.
func planConns(ends []connEnd) (plans []connPlan, kept int, reason string) {
	at := map[conn]int{}
	for i, e := range ends {
		for _, c := range e.conns {
			at[c] = i
		}
	}
	plans = make([]connPlan, len(ends))
	for i, e := range ends {
		p := connPlan{old: map[netip.Addr]bool{}, ports: map[uint16]bool{}, pairs: map[connPath][]conn{}}
		for _, c := range e.conns {
			k, ok := at[conn{c.peer, c.self}]
			if !ok {
				continue
			}
			kept++
			p.old[c.self.Addr()] = true
			if k == i { // to itself, by its own address
				continue
			}
			p.ports[c.self.Port()] = true
			path := connPath{c.self.Addr(), c.peer.Addr(), ends[k].now}
			p.pairs[path] = append(p.pairs[path], c)
		}
		plans[i] = p
	}
	kept /= 2 // each was seen from both ends
	if kept == 0 {
		return nil, 0, ""
	}
	if kept > maxKept {
		return nil, 0, fmt.Sprintf("there are %d, and province keeps at most %d", kept, maxKept)
	}
	for i, p := range plans {
		if len(p.old) == 0 {
			continue
		}
		if !ends[i].tools {
			return nil, 0, "a machine lacks the ip or nft command: install iproute2 and nftables in the envs before you copy them"
		}
		if !ends[i].now.IsValid() {
			return nil, 0, "a machine does not have exactly one IPv4 address on eth0"
		}
		for _, e := range ends {
			if slices.ContainsFunc(e.addrs, func(a netip.Addr) bool { return p.old[a] }) {
				return nil, 0, "an address of an original is in use in the copy"
			}
		}
	}
	return plans, kept, ""
}

// incoming is the script that lets the machine, now at the address now, take
// the packets of its connections. The ports are reserved so that no new
// connection gets one: it would be translated too.
func (p connPlan) incoming(now netip.Addr) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	for _, a := range slices.SortedFunc(maps.Keys(p.old), netip.Addr.Compare) {
		fmt.Fprintf(&b, "ip addr replace %s/32 dev lo\n", a)
	}
	if len(p.pairs) == 0 {
		return b.String()
	}
	var ports []string
	for _, port := range slices.Sorted(maps.Keys(p.ports)) {
		ports = append(ports, strconv.Itoa(int(port)))
	}
	b.WriteString("f=/proc/sys/net/ipv4/ip_local_reserved_ports\nhad=$(cat $f)\n")
	fmt.Fprintf(&b, "echo \"${had:+$had,}%s\" >$f\n", strings.Join(ports, ","))
	b.WriteString("nft -f - <<'RULES'\ntable ip province_kept {\n\tchain incoming {\n\t\ttype filter hook prerouting priority -350;\n")
	for _, path := range p.paths() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } ip saddr set %s ip daddr set %s notrack\n",
			path.peerNow, now, portPairs(p.pairs[path], true), path.peer, path.self)
	}
	b.WriteString("\t}\n}\nRULES\n")
	return b.String()
}

// outgoing is the script that lets the machine send on its connections. It
// must run after incoming has run in all machines: one that gets a packet of a
// connection it doesn't know yet answers with a reset, which ends it.
func (p connPlan) outgoing(now netip.Addr) string {
	var b strings.Builder
	b.WriteString("nft -f - <<'RULES'\ntable ip province_kept {\n\tchain local {\n\t\ttype filter hook output priority -350;\n")
	for _, path := range p.paths() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } notrack\n",
			path.self, path.peer, portPairs(p.pairs[path], false))
	}
	b.WriteString("\t}\n\tchain outgoing {\n\t\ttype filter hook postrouting priority 300;\n")
	for _, path := range p.paths() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } ip saddr set %s ip daddr set %s\n",
			path.self, path.peer, portPairs(p.pairs[path], false), now, path.peerNow)
	}
	b.WriteString("\t}\n}\nRULES\n")
	return b.String()
}

func (p connPlan) paths() []connPath {
	return slices.SortedFunc(maps.Keys(p.pairs), func(a, b connPath) int {
		return cmp.Or(a.self.Compare(b.self), a.peer.Compare(b.peer))
	})
}

// portPairs lists the source and destination ports of conns' packets.
func portPairs(conns []conn, in bool) string {
	var out []string
	for _, c := range conns {
		from, to := c.self.Port(), c.peer.Port()
		if in {
			from, to = to, from
		}
		out = append(out, fmt.Sprintf("%d . %d", from, to))
	}
	slices.Sort(out)
	return strings.Join(out, ", ")
}

// keepConnections lets the connections that were open between the machines of
// copy g at the copy go on, and returns how many. With an error they are as
// without it: silent, until the programs give up on them.
func (m *Manager) keepConnections(ctx context.Context, c *virtax.Client, g *GroupCopy) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	script := func(i int, s string) (string, error) {
		var out bytes.Buffer
		err := c.Exec(ctx, g.Machines[i].Instance, strings.NewReader(s), &out, "bash", "-s")
		return out.String(), err
	}
	n := len(g.Machines)
	ends := make([]connEnd, n)
	if err := inParallel(n, func(i int) error {
		out, err := script(i, connProbe)
		ends[i] = parseConnProbe(out)
		return err
	}); err != nil {
		return 0, err
	}
	plans, kept, reason := planConns(ends)
	if reason != "" {
		return 0, fmt.Errorf("%s", reason)
	}
	if kept == 0 {
		return 0, nil
	}
	if err := inParallel(n, func(i int) error {
		if len(plans[i].old) == 0 {
			return nil
		}
		_, err := script(i, plans[i].incoming(ends[i].now))
		return err
	}); err != nil {
		return 0, err
	}
	if err := inParallel(n, func(i int) error {
		if len(plans[i].pairs) == 0 {
			return nil
		}
		_, err := script(i, plans[i].outgoing(ends[i].now))
		return err
	}); err != nil {
		return 0, err
	}
	return kept, nil
}

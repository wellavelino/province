package env

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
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
	// maxProbe is the most a machine may print: its programs are not trusted.
	maxProbe = 8 << 20

	reservedPorts = "/proc/sys/net/ipv4/ip_local_reserved_ports"
	// guestPath is the PATH that the bootstrap uses too.
	guestPath = "export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\n"
)

// connProbe prints whether the tools are there, the ports that new connections
// don't get, the machine's addresses and its connections.
const connProbe = guestPath + `command -v ip >/dev/null && command -v nft >/dev/null && echo tools
ip -4 -o addr show 2>/dev/null | while read -r _ dev _ addr _; do echo "addr $dev ${addr%/*}"; done
echo "reserved $(cat ` + reservedPorts + `)"
cat /proc/net/tcp /proc/net/tcp6 2>/dev/null
true
`

// conn is a TCP connection as the machine on one end of it sees it.
type conn struct{ self, peer netip.AddrPort }

// connEnd is what connProbe found in a machine.
type connEnd struct {
	tools bool
	// reserved is ip_local_reserved_ports, digits, commas and hyphens.
	reserved string
	addrs    []netip.Addr
	now      netip.Addr // on the copy's network; not valid if there is none, or several
	conns    []conn
}

func parseConnProbe(out string) connEnd {
	var e connEnd
	eth0 := 0
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		switch {
		case len(f) == 1 && f[0] == "tools":
			e.tools = true
		case len(f) == 2 && f[0] == "reserved" && strings.Trim(f[1], "0123456789,-") == "":
			e.reserved = f[1]
		case len(f) == 3 && f[0] == "addr":
			a, err := netip.ParseAddr(f[2])
			if err != nil || !a.Is4() {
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
	// The group's network has private addresses. A machine still has the ones
	// of its other networks.
	e.conns = slices.DeleteFunc(e.conns, func(c conn) bool {
		return !c.self.Addr().IsPrivate() || slices.Contains(e.addrs, c.self.Addr())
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
//
// What a machine says about itself may be false. So no two may say they had
// one address, or have one: else one could get another's connections.
func planConns(ends []connEnd) (plans []connPlan, kept int, reason string) {
	at := map[conn]int{}
	had, twice := map[netip.Addr]int{}, map[netip.Addr]bool{}
	for i, e := range ends {
		for _, c := range e.conns {
			at[c] = i
			a := c.self.Addr()
			if k, ok := had[a]; ok && k != i {
				twice[a] = true
			}
			had[a] = i
		}
	}
	claimed := false
	plans = make([]connPlan, len(ends))
	for i, e := range ends {
		p := connPlan{old: map[netip.Addr]bool{}, ports: map[uint16]bool{}, pairs: map[connPath][]conn{}}
		for _, c := range e.conns {
			k, ok := at[conn{c.peer, c.self}]
			if !ok {
				continue
			}
			kept++
			claimed = claimed || twice[c.self.Addr()] || twice[c.peer.Addr()]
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
	if claimed {
		return nil, 0, "two machines say they had the same address"
	}
	for i, p := range plans {
		if len(p.old) == 0 {
			continue
		}
		if len(p.old) > 1 {
			return nil, 0, "a machine says it had several addresses"
		}
		if !ends[i].tools {
			return nil, 0, "a machine lacks the ip or nft command: install iproute2 and nftables in the envs before you copy them"
		}
		if !ends[i].now.IsValid() {
			return nil, 0, "a machine does not have exactly one IPv4 address on eth0"
		}
		for k, e := range ends {
			if k != i && e.now == ends[i].now {
				return nil, 0, "two machines say they have the same address"
			}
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
func (p connPlan) incoming(e connEnd) string {
	now := e.now
	var b strings.Builder
	b.WriteString(guestPath + "set -e\n")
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
	if e.reserved != "" {
		ports = append(ports, e.reserved)
	}
	fmt.Fprintf(&b, "echo %s >"+reservedPorts+"\n", strings.Join(ports, ","))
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
	b.WriteString(guestPath + "nft -f - <<'RULES'\ntable ip province_kept {\n\tchain local {\n\t\ttype filter hook output priority -350;\n")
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

// undo is the script that takes back what incoming and outgoing did, or any
// part of it.
func (p connPlan) undo(e connEnd) string {
	var b strings.Builder
	b.WriteString(guestPath + "nft delete table ip province_kept 2>/dev/null\n")
	for a := range p.old {
		fmt.Fprintf(&b, "ip addr del %s/32 dev lo 2>/dev/null\n", a)
	}
	fmt.Fprintf(&b, "echo '%s' >"+reservedPorts+" || exit 1\n", e.reserved)
	b.WriteString("! nft list table ip province_kept >/dev/null 2>&1\n")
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

// limitedBuffer takes at most left more bytes.
type limitedBuffer struct {
	buf  bytes.Buffer
	left int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.left -= len(p); b.left < 0 {
		return 0, errors.New("the machine prints too much")
	}
	return b.buf.Write(p)
}

// keepConnections lets the connections that were open between the machines of
// copy g at the copy go on, and returns how many. With an error nothing of it
// stays: the connections are silent, until the programs give up on them.
func (m *Manager) keepConnections(ctx context.Context, c *virtax.Client, g *GroupCopy) (int, error) {
	work, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	n := len(g.Machines)
	ends := make([]connEnd, n)
	// each runs the script for each machine that has one.
	each := func(ctx context.Context, script func(i int) string, use func(i int, out string)) error {
		return inParallel(n, func(i int) error {
			s := script(i)
			if s == "" {
				return nil
			}
			out := limitedBuffer{left: maxProbe}
			if err := c.Exec(ctx, g.Machines[i].Instance, strings.NewReader(s), &out, "bash", "-s"); err != nil {
				return err
			}
			if use != nil {
				use(i, out.buf.String())
			}
			return nil
		})
	}
	if err := each(work, func(int) string { return connProbe }, func(i int, out string) { ends[i] = parseConnProbe(out) }); err != nil {
		return 0, err
	}
	plans, kept, reason := planConns(ends)
	if reason != "" {
		return 0, errors.New(reason)
	}
	if kept == 0 {
		return 0, nil
	}
	err := each(work, func(i int) string {
		if len(plans[i].old) == 0 {
			return ""
		}
		return plans[i].incoming(ends[i])
	}, nil)
	if err == nil {
		err = each(work, func(i int) string {
			if len(plans[i].pairs) == 0 {
				return ""
			}
			return plans[i].outgoing(ends[i].now)
		}, nil)
	}
	if err == nil {
		return kept, nil
	}
	if ctx.Err() != nil { // the copy is removed
		return 0, err
	}
	// Half of it would deliver what a program sends, but not the answer.
	clean, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	if uerr := each(clean, func(i int) string {
		if len(plans[i].old) == 0 {
			return ""
		}
		return plans[i].undo(ends[i])
	}, nil); uerr != nil {
		err = fmt.Errorf("%w; some of them may still work in one direction, so make a new copy: %w", err, uerr)
	}
	return 0, err
}

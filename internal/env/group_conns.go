package env

import (
	"bytes"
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
	// must fit in one write to reservedPorts, of a page at most.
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
// don't get, and the machine's connections.
const connProbe = guestPath + `command -v ip >/dev/null && command -v nft >/dev/null && echo tools
echo "reserved $(cat ` + reservedPorts + `)"
cat /proc/net/tcp /proc/net/tcp6 2>/dev/null
true
`

// conn is a TCP connection as the machine on one end of it sees it.
type conn struct{ self, peer netip.AddrPort }

// connNet is where a machine was on the group's network, and where its copy
// is. It comes from virtax: a machine could claim another's address, and get
// what is sent to it.
type connNet struct{ old, now netip.Addr }

// connNets finds the addresses of envs and of their copies in g in list, the
// cluster's machines.
func connNets(list []virtax.Machine, envs []*Metadata, g *GroupCopy) ([]connNet, error) {
	at := map[string]netip.Addr{}
	for _, v := range list {
		at[v.ID] = v.Address()
	}
	nets := make([]connNet, len(envs))
	for i, md := range envs {
		nets[i] = connNet{old: at[md.Instance], now: at[g.Machines[i].Instance]}
		if !nets[i].old.Is4() || !nets[i].now.Is4() {
			return nil, fmt.Errorf("virtax does not give an IPv4 address for env %s or its copy", md.Name)
		}
	}
	return nets, nil
}

// connEnd is what connProbe found in a machine.
type connEnd struct {
	tools bool
	// reserved is ip_local_reserved_ports, digits, commas and hyphens.
	reserved string
	conns    []conn
}

func parseConnProbe(out string) connEnd {
	var e connEnd
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		switch {
		case len(f) == 1 && f[0] == "tools":
			e.tools = true
		case len(f) == 2 && f[0] == "reserved" && strings.Trim(f[1], "0123456789,-") == "":
			e.reserved = f[1]
		case len(f) > 3 && strings.HasSuffix(f[0], ":"):
			self, ok1 := parseProcAddr(f[1])
			peer, ok2 := parseProcAddr(f[2])
			if ok1 && ok2 && openState(f[3]) {
				e.conns = append(e.conns, conn{self, peer})
			}
		}
	}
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

// connPlan is what one machine needs to keep its connections.
type connPlan struct {
	connNet
	kept     bool            // it has some
	reserved string          // as in connEnd
	ports    map[uint16]bool // its own ports
	peers    map[connNet][]conn
}

// planConns finds the connections that both ends still have, and what each
// machine needs for them. The reason is not "" if there are some, but they
// can't be kept.
func planConns(nets []connNet, ends []connEnd) (plans []connPlan, kept int, reason string) {
	at := map[netip.Addr]int{}
	has := make([]map[conn]bool, len(ends))
	for i, e := range ends {
		at[nets[i].old] = i
		has[i] = map[conn]bool{}
		for _, c := range e.conns {
			if c.self.Addr() == nets[i].old {
				has[i][c] = true
			}
		}
	}
	for i := range ends {
		p := connPlan{connNet: nets[i], reserved: ends[i].reserved, ports: map[uint16]bool{}, peers: map[connNet][]conn{}}
		for c := range has[i] {
			k, ok := at[c.peer.Addr()]
			if !ok || !has[k][conn{c.peer, c.self}] {
				continue
			}
			kept++
			p.kept = true
			if k != i { // to itself, by its own address, it needs no more
				p.ports[c.self.Port()] = true
				p.peers[nets[k]] = append(p.peers[nets[k]], c)
			}
		}
		if p.kept && !ends[i].tools {
			reason = "a machine lacks the ip or nft command: install iproute2 and nftables in the envs before you copy them"
		}
		plans = append(plans, p)
	}
	kept /= 2 // each was seen from both ends
	if kept > maxKept {
		reason = fmt.Sprintf("there are %d, and province keeps at most %d", kept, maxKept)
	}
	return plans, kept, reason
}

// reserve is the command that sets the ports that new connections don't get.
// cat writes them at once; bash's echo would split a long list, and the
// kernel then takes a port that is cut in two for two ports.
func reserve(ports string) string {
	return "echo '" + ports + "' | cat >" + reservedPorts + "\n"
}

// incoming is the script that lets the machine take the packets of its
// connections. The ports are reserved so that no new connection gets one: it
// would be translated too.
func (p connPlan) incoming() string {
	if !p.kept {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, guestPath+"set -e\nip addr replace %s/32 dev lo\n", p.old)
	if len(p.peers) == 0 {
		return b.String()
	}
	var ports []string
	for _, port := range slices.Sorted(maps.Keys(p.ports)) {
		ports = append(ports, strconv.Itoa(int(port)))
	}
	if p.reserved != "" {
		ports = append(ports, p.reserved)
	}
	b.WriteString(reserve(strings.Join(ports, ",")))
	b.WriteString("nft -f - <<'RULES'\ntable ip province_kept {\n\tchain incoming {\n\t\ttype filter hook prerouting priority -350;\n")
	for _, peer := range p.order() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } ip saddr set %s ip daddr set %s notrack\n",
			peer.now, p.now, portPairs(p.peers[peer], true), peer.old, p.old)
	}
	b.WriteString("\t}\n}\nRULES\n")
	return b.String()
}

// outgoing is the script that lets the machine send on its connections. It
// must run after incoming has run in all machines: one that gets a packet of a
// connection it doesn't know yet answers with a reset, which ends it.
func (p connPlan) outgoing() string {
	if len(p.peers) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(guestPath + "nft -f - <<'RULES'\ntable ip province_kept {\n\tchain local {\n\t\ttype filter hook output priority -350;\n")
	for _, peer := range p.order() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } notrack\n",
			p.old, peer.old, portPairs(p.peers[peer], false))
	}
	b.WriteString("\t}\n\tchain outgoing {\n\t\ttype filter hook postrouting priority 300;\n")
	for _, peer := range p.order() {
		fmt.Fprintf(&b, "\t\tip saddr %s ip daddr %s tcp sport . tcp dport { %s } ip saddr set %s ip daddr set %s\n",
			p.old, peer.old, portPairs(p.peers[peer], false), p.now, peer.now)
	}
	b.WriteString("\t}\n}\nRULES\n")
	return b.String()
}

// undo is the script that takes back what incoming and outgoing did, or any
// part of it.
func (p connPlan) undo() string {
	if !p.kept {
		return ""
	}
	return guestPath + "nft delete table ip province_kept 2>/dev/null\n" +
		"ip addr del " + p.old.String() + "/32 dev lo 2>/dev/null\n" +
		reserve(p.reserved) +
		"! nft list table ip province_kept >/dev/null 2>&1\n"
}

func (p connPlan) order() []connNet {
	return slices.SortedFunc(maps.Keys(p.peers), func(a, b connNet) int { return a.old.Compare(b.old) })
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
// copy g at the copy go on, and returns how many. nets has the addresses of
// each. With an error nothing of it stays: the connections are silent, until
// the programs give up on them.
func (m *Manager) keepConnections(ctx context.Context, c *virtax.Client, g *GroupCopy, nets []connNet) (int, error) {
	work, cancel := context.WithTimeout(ctx, keepTimeout)
	defer cancel()
	n := len(g.Machines)
	// each runs the script for each machine that has one. A script ends in
	// the machine before province gives up on it, so that undo is the last.
	each := func(ctx context.Context, script func(i int) string, use func(i int, out string)) error {
		return inParallel(n, func(i int) error {
			s := script(i)
			if s == "" {
				return nil
			}
			out := limitedBuffer{left: maxProbe}
			err := c.Exec(ctx, g.Machines[i].Instance, strings.NewReader(s), &out, "timeout", "-k", "1", "5", "bash", "-s")
			if err == nil && use != nil {
				use(i, out.buf.String())
			}
			return err
		})
	}
	ends := make([]connEnd, n)
	if err := each(work, func(int) string { return connProbe }, func(i int, out string) { ends[i] = parseConnProbe(out) }); err != nil {
		return 0, err
	}
	plans, kept, reason := planConns(nets, ends)
	if reason != "" {
		return 0, errors.New(reason)
	}
	if kept == 0 {
		return 0, nil
	}
	err := each(work, func(i int) string { return plans[i].incoming() }, nil)
	if err == nil {
		err = each(work, func(i int) string { return plans[i].outgoing() }, nil)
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
	if uerr := each(clean, func(i int) string { return plans[i].undo() }, nil); uerr != nil {
		err = fmt.Errorf("%w; what was set up for them could not be removed, so make a new copy: %w", err, uerr)
	}
	return 0, err
}

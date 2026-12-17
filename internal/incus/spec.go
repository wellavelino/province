package incus

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// freePageReporting is the raw.qemu.conf that turns free page reporting
// on for Incus' own balloon device (Incus has no config key for it).
const freePageReporting = "[device \"qemu_balloon\"]\nfree-page-reporting = \"on\"\n"

// ACLName is the name of env name's network ACL. Incus ACL names are at
// most 63 characters, so env names longer than 54 cannot be isolated.
func ACLName(name string) string { return "province-" + name }

// IsolatedLAN is what an isolated env cannot reach: private and
// link-local IPv4, unique-local and link-local IPv6 ranges. Link-local is
// in it because the Incus host answers on its fe80:: address on the
// bridge. IPv6 multicast (ff00::/8) stays reachable, for router
// solicitations and DHCPv6; neighbour solicitations and advertisements to
// link-local addresses still flow, because Incus accepts them on the NIC
// before any ACL rule.
var IsolatedLAN = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "fc00::/7", "fe80::/10"}

// TailnetRanges are the tailnet's addresses, which an isolated env cannot
// reach on eth0 either: on an Incus host that runs Tailscale, the host
// routes such a packet into its own tailnet connection, where it travels
// under the host's identity and grants, not the guest's.
var TailnetRanges = []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"}

// IsolatedSpecial are non-routable / special-purpose ranges that an isolated
// env should never send packets to (unspecified, loopback, IPv4 multicast and
// reserved, IPv6 unspecified/loopback/IPv4-mapped).
var IsolatedSpecial = []string{
	"0.0.0.0/8",
	"127.0.0.0/8",
	"224.0.0.0/4",
	"240.0.0.0/4",
	"::/128",
	"::1/128",
	"::ffff:0:0/96",
}

type ipSpan struct{ lo, hi netip.Addr }

func lastAddrOf(p netip.Prefix) netip.Addr {
	b := p.Masked().Addr().AsSlice()
	for i := p.Bits(); i < len(b)*8; i++ {
		b[i/8] |= 1 << (7 - i%8)
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

// AllowedDestinations computes the complement of IsolatedLAN, TailnetRanges,
// IsolatedSpecial, and any extra host addresses, formatted as Incus ACL
// destination entries (single IP or lo-hi range).
func AllowedDestinations(extraHosts []string) []string {
	return allowedDestinations(extraHosts, nil)
}

// ParseDeny parses one deny entry: an IPv4 or IPv6 address or CIDR, with
// no host bits set, no zone and no IPv4-mapped IPv6 form (the ACL already
// closes ::ffff:0:0/96, so such an entry would do nothing). The site config
// and the ACL builder both use it. Its errors read after the entry, as in
// `deny[0] "x" is not ...`.
func ParseDeny(s string) (netip.Prefix, error) {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		a, aerr := netip.ParseAddr(s)
		if aerr != nil || a.Zone() != "" {
			return netip.Prefix{}, errors.New("is not an IP address or CIDR, such as 203.0.113.7 or 203.0.113.0/24")
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	if m := p.Masked(); m.Addr().Is4In6() && m.Bits() >= 96 {
		return netip.Prefix{}, errors.New("is an IPv4-mapped IPv6 address: write it as IPv4")
	}
	if p != p.Masked() {
		return netip.Prefix{}, fmt.Errorf("has host bits set: use %s, or the address alone", p.Masked())
	}
	return p, nil
}

// DenyClosesInternet reports whether a valid deny list alone leaves an
// isolated env no internet destination at all.
func DenyClosesInternet(deny []string) bool {
	spans, err := denySpans(deny)
	return err == nil && len(allowedDestinations(nil, spans)) == 0
}

// denySpans parses deny entries into spans, refusing any it cannot parse:
// a skipped entry would leave its destination open.
func denySpans(deny []string) ([]ipSpan, error) {
	var out []ipSpan
	for _, d := range deny {
		p, err := ParseDeny(d)
		if err != nil {
			return nil, fmt.Errorf("incus: deny entry %q %v", d, err)
		}
		out = append(out, ipSpan{p.Addr(), lastAddrOf(p)})
	}
	return out, nil
}

func allowedDestinations(extraHosts []string, deny []ipSpan) []string {
	blocked := slices.Clone(deny)
	addPrefix := func(s string) {
		p := netip.MustParsePrefix(s).Masked()
		blocked = append(blocked, ipSpan{p.Addr(), lastAddrOf(p)})
	}
	for _, c := range IsolatedLAN {
		addPrefix(c)
	}
	for _, c := range TailnetRanges {
		addPrefix(c)
	}
	for _, c := range IsolatedSpecial {
		addPrefix(c)
	}
	for _, h := range extraHosts {
		if a, err := netip.ParseAddr(strings.TrimSpace(h)); err == nil {
			a = a.Unmap()
			blocked = append(blocked, ipSpan{a, a})
		}
	}
	out := subtractSpans(netip.MustParseAddr("0.0.0.0"), netip.MustParseAddr("255.255.255.255"), blocked, true)
	out = append(out, subtractSpans(netip.MustParseAddr("::"), netip.MustParseAddr("ffff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"), blocked, false)...)
	return out
}

func subtractSpans(first, last netip.Addr, blocked []ipSpan, wantV4 bool) []string {
	var in []ipSpan
	for _, s := range blocked {
		if s.lo.Is4() == wantV4 {
			in = append(in, s)
		}
	}
	slices.SortFunc(in, func(a, b ipSpan) int {
		if c := a.lo.Compare(b.lo); c != 0 {
			return c
		}
		return a.hi.Compare(b.hi)
	})
	var out []string
	cur := first
	for _, b := range in {
		if !cur.IsValid() || b.hi.Less(cur) {
			continue
		}
		if cur.Less(b.lo) {
			out = append(out, formatSpan(cur, b.lo.Prev()))
		}
		cur = b.hi.Next()
	}
	if cur.IsValid() && !last.Less(cur) {
		out = append(out, formatSpan(cur, last))
	}
	return out
}

func formatSpan(lo, hi netip.Addr) string {
	if lo == hi {
		return lo.String()
	}
	return lo.String() + "-" + hi.String()
}

// ACLRule is one Incus network ACL rule.
type ACLRule struct {
	Description     string `json:"description,omitempty"`
	Action          string `json:"action"`
	State           string `json:"state"`
	Protocol        string `json:"protocol,omitempty"`
	Source          string `json:"source,omitempty"`
	SourcePort      string `json:"source_port,omitempty"`
	Destination     string `json:"destination,omitempty"`
	DestinationPort string `json:"destination_port,omitempty"`
}

// ACLSpec describes an Incus network ACL to create or update.
type ACLSpec struct {
	Name        string    `json:"name"`
	Description string    `json:"description,omitempty"`
	Egress      []ACLRule `json:"egress"`
	Ingress     []ACLRule `json:"ingress"`
}

// BuildIsolatedACL returns the egress allowlist ACL for an isolated env:
// everything outside the LAN, tailnet, special-purpose ranges and the
// host's own public IPs, plus DNS and DHCP to the network's gateways (and
// DHCPv4 broadcast). Ingress defaults to drop on the NIC, except DHCPv4
// replies from the IPv4 gateways: an offer answers a discover sent to
// 255.255.255.255, so conntrack does not see it as a reply and the default
// drop would leave the env without an address. deny (the host's deny:
// setting, IPs or CIDRs) is carved out of the internet rule like the host's
// own addresses; the gateway rules do not use it.
func BuildIsolatedACL(name string, gateways, hostAddresses, deny []string) (ACLSpec, error) {
	if len(gateways) == 0 {
		return ACLSpec{}, errors.New("incus: an isolated env needs gateway addresses")
	}
	gw := strings.Join(gateways, ",")
	denied, err := denySpans(deny)
	if err != nil {
		return ACLSpec{}, err
	}
	allowed := allowedDestinations(hostAddresses, denied)
	if len(allowed) == 0 {
		// An allow rule without a destination would match everything.
		return ACLSpec{}, errors.New("incus: deny leaves no internet destination for an isolated env")
	}
	internet := "internet: everything outside LAN, special, tailnet and host addresses"
	if len(deny) > 0 {
		internet = "internet: everything outside LAN, special, tailnet, host and deny addresses"
	}
	var gw4 []string
	for _, g := range gateways {
		if a, err := netip.ParseAddr(g); err == nil && a.Is4() {
			gw4 = append(gw4, g)
		}
	}
	ingress := []ACLRule{}
	if len(gw4) > 0 {
		ingress = append(ingress, ACLRule{
			Description:     "DHCPv4 replies from the network's gateway",
			Action:          "allow",
			State:           "enabled",
			Protocol:        "udp",
			Source:          strings.Join(gw4, ","),
			SourcePort:      "67",
			DestinationPort: "68",
		})
	}
	return ACLSpec{
		Name:        ACLName(name),
		Description: "Managed by province: env " + name + " reaches the internet, not the LAN, host or tailnet through the host",
		Egress: []ACLRule{
			{
				Description: internet,
				Action:      "allow",
				State:       "enabled",
				Destination: strings.Join(allowed, ","),
			},
			{
				Description:     "DNS and DHCP to the network's gateway",
				Action:          "allow",
				State:           "enabled",
				Protocol:        "udp",
				Destination:     gw,
				DestinationPort: "53,67,547",
			},
			{
				Description:     "DHCPv4 broadcast discovery",
				Action:          "allow",
				State:           "enabled",
				Protocol:        "udp",
				Destination:     "255.255.255.255",
				DestinationPort: "67",
			},
			{
				Description:     "DNS over TCP to the network's gateway",
				Action:          "allow",
				State:           "enabled",
				Protocol:        "tcp",
				Destination:     gw,
				DestinationPort: "53",
			},
		},
		Ingress: ingress,
	}, nil
}

// InstanceSpec describes one Incus container or VM environment to create.
type InstanceSpec struct {
	Name              string
	Image             string // e.g. images:debian/13 or province/auto/...
	Pool              string // root disk storage pool
	Network           string // eth0 network; empty keeps default profile's NIC
	CPU               int    // vCPUs
	RAM               int    // MiB
	Disk              int    // GiB
	VM                bool
	Docker            bool
	TunDevice         bool
	Isolated          bool
	FreePageReporting bool
}

// InstanceSource is the "source" object in POST /1.0/instances.
type InstanceSource struct {
	Type     string `json:"type"`
	Mode     string `json:"mode,omitempty"`
	Server   string `json:"server,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Alias    string `json:"alias,omitempty"`
}

// InstancePost is the JSON body for POST /1.0/instances.
type InstancePost struct {
	Name        string                       `json:"name"`
	Description string                       `json:"description,omitempty"`
	Type        string                       `json:"type"`
	Config      map[string]string            `json:"config"`
	Devices     map[string]map[string]string `json:"devices"`
	// Profiles is nil (omitted: Incus applies the default profile) or
	// &[]string{} (for isolated envs: no profile, so no profile NIC can
	// bypass the ACL).
	Profiles *[]string      `json:"profiles,omitempty"`
	Source   InstanceSource `json:"source"`
}

// BuildInstancePost builds the Incus API payload for creating an instance
// from spec.
func BuildInstancePost(spec InstanceSpec, src InstanceSource) (InstancePost, error) {
	if spec.Isolated && spec.Network == "" {
		return InstancePost{}, errors.New("incus: an isolated env needs a network")
	}
	cfg := map[string]string{
		"boot.autostart": "true",
		"limits.cpu":     strconv.Itoa(spec.CPU),
		"limits.memory":  strconv.Itoa(spec.RAM) + "MiB",
		EnvKey:           spec.Name,
	}
	if spec.FreePageReporting && spec.VM {
		cfg["raw.qemu.conf"] = freePageReporting
	}
	if spec.Docker && !spec.VM {
		cfg["security.nesting"] = "true"
		cfg["security.syscalls.intercept.mknod"] = "true"
		cfg["security.syscalls.intercept.setxattr"] = "true"
	}
	devices := map[string]map[string]string{
		"root": {
			"type": "disk",
			"path": "/",
			"pool": spec.Pool,
			"size": strconv.Itoa(spec.Disk) + "GiB",
		},
	}
	if spec.Network != "" {
		nic := map[string]string{
			"type":    "nic",
			"name":    "eth0",
			"network": spec.Network,
		}
		if spec.Isolated {
			nic["security.acls"] = ACLName(spec.Name)
			nic["security.acls.default.egress.action"] = "drop"
			nic["security.acls.default.ingress.action"] = "drop"
		}
		devices["eth0"] = nic
	}
	if spec.TunDevice && !spec.VM {
		devices["tun"] = map[string]string{
			"type":   "unix-char",
			"source": "/dev/net/tun",
			"path":   "/dev/net/tun",
		}
	}
	var profiles *[]string
	if spec.Isolated {
		empty := []string{}
		profiles = &empty
	}
	typ := TypeContainer
	if spec.VM {
		typ = TypeVM
	}
	return InstancePost{
		Name:        spec.Name,
		Description: "Managed by province (env " + spec.Name + ")",
		Type:        typ,
		Config:      cfg,
		Devices:     devices,
		Profiles:    profiles,
		Source:      src,
	}, nil
}

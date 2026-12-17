package incus

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

// inRanges reports whether addr falls in one of the entries of an Incus ACL
// destination list: "a-b,c-d,e" where a bare entry is a single address.
func inRanges(t *testing.T, ranges, addr string) bool {
	t.Helper()
	a := netip.MustParseAddr(addr)
	for _, entry := range strings.Split(ranges, ",") {
		loS, hiS, ok := strings.Cut(entry, "-")
		if !ok {
			hiS = loS
		}
		lo, err := netip.ParseAddr(loS)
		if err != nil {
			t.Fatalf("bad range entry %q in %q: %v", entry, ranges, err)
		}
		hi, err := netip.ParseAddr(hiS)
		if err != nil {
			t.Fatalf("bad range entry %q in %q: %v", entry, ranges, err)
		}
		if a.Is4() == lo.Is4() && !a.Less(lo) && !hi.Less(a) {
			return true
		}
	}
	return false
}

func TestInRangesHelper(t *testing.T) {
	const r = "1.0.0.0-1.0.0.9,203.0.113.7,2001:db8::-2001:db8::ff"
	for addr, want := range map[string]bool{
		"1.0.0.0": true, "1.0.0.9": true, "1.0.0.10": false, "0.255.255.255": false,
		"203.0.113.7": true, "203.0.113.6": false, "203.0.113.8": false,
		"2001:db8::": true, "2001:db8::ff": true, "2001:db8::100": false, "2001:db7::1": false,
	} {
		if got := inRanges(t, r, addr); got != want {
			t.Errorf("inRanges(%s) = %v, want %v", addr, got, want)
		}
	}
}

func internetRule(t *testing.T, gateways, hosts, deny []string) string {
	t.Helper()
	acl, err := BuildIsolatedACL("demo", gateways, hosts, deny)
	if err != nil {
		t.Fatal(err)
	}
	if len(acl.Egress) == 0 || acl.Egress[0].Action != "allow" || acl.Egress[0].Destination == "" {
		t.Fatalf("first egress rule is not the internet allow rule: %+v", acl.Egress)
	}
	return acl.Egress[0].Destination
}

// A denied address is closed on the internet rule, its neighbours and the
// rest of the internet stay open.
func TestBuildIsolatedACLDenyClosesOnlyTheDeniedDestinations(t *testing.T) {
	gws := []string{"10.0.100.1", "fd42::1"}
	cases := []struct {
		name   string
		hosts  []string
		deny   []string
		closed []string
		open   []string
	}{
		{
			name:   "bare IPv4",
			deny:   []string{"203.0.113.7"},
			closed: []string{"203.0.113.7"},
			open:   []string{"203.0.113.6", "203.0.113.8", "203.0.113.0", "203.0.113.255", "8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"},
		},
		{
			name:   "IPv4 /24",
			deny:   []string{"198.51.100.0/24"},
			closed: []string{"198.51.100.0", "198.51.100.1", "198.51.100.128", "198.51.100.255"},
			open:   []string{"198.51.99.255", "198.51.101.0", "203.0.113.7", "8.8.8.8", "2606:4700:4700::1111"},
		},
		{
			name:   "IPv6 /48",
			deny:   []string{"2001:db8:42::/48"},
			closed: []string{"2001:db8:42::", "2001:db8:42::1", "2001:db8:42:ffff:ffff:ffff:ffff:ffff"},
			open:   []string{"2001:db8:41:ffff:ffff:ffff:ffff:ffff", "2001:db8:43::", "2606:4700:4700::1111", "8.8.8.8"},
		},
		{
			name:   "deny overlapping a host address",
			hosts:  []string{"203.0.113.100", "203.0.113.200"},
			deny:   []string{"203.0.113.0/25"},
			closed: []string{"203.0.113.0", "203.0.113.100", "203.0.113.127", "203.0.113.200"},
			open:   []string{"203.0.112.255", "203.0.113.128", "203.0.113.199", "203.0.113.201", "203.0.113.255", "8.8.8.8"},
		},
		{
			name:   "deny and host address are the same",
			hosts:  []string{"2001:db8::99"},
			deny:   []string{"2001:db8::99"},
			closed: []string{"2001:db8::99"},
			open:   []string{"2001:db8::98", "2001:db8::9a", "8.8.8.8"},
		},
		{
			name:   "several entries, one per family",
			deny:   []string{"203.0.113.7", "2001:db8:42::/48"},
			closed: []string{"203.0.113.7", "2001:db8:42::5"},
			open:   []string{"203.0.113.6", "203.0.113.8", "2001:db8:43::", "8.8.8.8"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dest := internetRule(t, gws, c.hosts, c.deny)
			for _, a := range c.closed {
				if inRanges(t, dest, a) {
					t.Errorf("%s is inside the internet allow rule, want it denied", a)
				}
			}
			for _, a := range c.open {
				if !inRanges(t, dest, a) {
					t.Errorf("%s is outside the internet allow rule, want it allowed", a)
				}
			}
			// What the ACL closed without deny stays closed with it.
			for _, a := range []string{"10.0.0.1", "192.168.1.1", "100.64.0.1", "127.0.0.1", "fc00::1", "fe80::1", "fd7a:115c:a1e0::1"} {
				if inRanges(t, dest, a) {
					t.Errorf("%s was closed before deny and is now allowed", a)
				}
			}
			for _, h := range c.hosts {
				if inRanges(t, dest, h) {
					t.Errorf("host address %s is allowed", h)
				}
			}
		})
	}
}

// With no deny list the internet rule is exactly what it was before the
// setting existed, and an empty list is the same as none.
func TestBuildIsolatedACLWithoutDenyIsUnchanged(t *testing.T) {
	hosts := []string{"203.0.113.42"}
	want := AllowedDestinations(hosts)
	for _, deny := range [][]string{nil, {}} {
		got := internetRule(t, []string{"10.0.100.1"}, hosts, deny)
		if got != strings.Join(want, ",") {
			t.Errorf("deny %#v: destination = %q, want %q", deny, got, strings.Join(want, ","))
		}
	}
}

// deny touches the internet rule only: the gateway DNS/DHCP rules, the
// DHCPv4 broadcast rule and the DHCPv4 ingress rule are the same with it.
func TestBuildIsolatedACLDenyLeavesGatewayRulesAlone(t *testing.T) {
	for _, gws := range [][]string{{"10.0.100.1"}, {"10.0.100.1", "fd42::1"}, {"fd42::1"}} {
		base, err := BuildIsolatedACL("demo", gws, []string{"203.0.113.42"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// A deny entry inside the gateway's own range must not close the
		// gateway rules either.
		for _, deny := range [][]string{
			{"203.0.113.7", "2001:db8:42::/48"},
			{"10.0.100.0/24", "fd42::/64"},
		} {
			with, err := BuildIsolatedACL("demo", gws, []string{"203.0.113.42"}, deny)
			if err != nil {
				t.Fatal(err)
			}
			if len(with.Egress) != len(base.Egress) {
				t.Fatalf("gateways %v: %d egress rules with deny, %d without", gws, len(with.Egress), len(base.Egress))
			}
			for i := 1; i < len(base.Egress); i++ { // rule 0 is the internet rule
				if !reflect.DeepEqual(with.Egress[i], base.Egress[i]) {
					t.Errorf("gateways %v, deny %v: egress[%d] = %+v, want %+v", gws, deny, i, with.Egress[i], base.Egress[i])
				}
			}
			if !reflect.DeepEqual(with.Ingress, base.Ingress) {
				t.Errorf("gateways %v, deny %v: ingress = %#v, want %#v", gws, deny, with.Ingress, base.Ingress)
			}
			if with.Name != base.Name {
				t.Errorf("name = %q, want %q", with.Name, base.Name)
			}
		}
	}
	// The rules are the ones the feature must not touch: pin which they are.
	acl, _ := BuildIsolatedACL("demo", []string{"10.0.100.1"}, nil, []string{"203.0.113.7"})
	if len(acl.Egress) != 4 || acl.Egress[1].Destination != "10.0.100.1" || acl.Egress[2].Destination != "255.255.255.255" ||
		acl.Egress[3].Destination != "10.0.100.1" || len(acl.Ingress) != 1 {
		t.Fatalf("acl = %+v", acl)
	}
}

// An allow rule with no destination matches everything, so a deny list
// that closes the whole internet is an error, never an open ACL.
func TestBuildIsolatedACLRefusesDenyThatLeavesNoInternet(t *testing.T) {
	for name, deny := range map[string][]string{
		"both default routes": {"0.0.0.0/0", "::/0"},
		"split halves":        {"0.0.0.0/1", "128.0.0.0/1", "::/1", "8000::/1"},
	} {
		acl, err := BuildIsolatedACL("demo", []string{"10.0.100.1", "fd42::1"}, nil, deny)
		if err == nil {
			t.Errorf("%s: no error, ACL = %+v", name, acl)
			continue
		}
		if !strings.Contains(err.Error(), "deny") {
			t.Errorf("%s: err = %v, want it to name deny", name, err)
		}
	}
	// One family alone leaves the other: that is allowed, and non-empty.
	dest := internetRule(t, []string{"10.0.100.1"}, nil, []string{"0.0.0.0/0"})
	if dest == "" || inRanges(t, dest, "8.8.8.8") || !inRanges(t, dest, "2606:4700:4700::1111") {
		t.Errorf("deny 0.0.0.0/0: destination = %q", dest)
	}
}

// An entry the ACL cannot read is an error: skipping it would leave that
// destination open.
func TestBuildIsolatedACLFailsClosedOnInvalidDeny(t *testing.T) {
	for name, entry := range map[string]string{
		"garbage":     "not-an-ip",
		"empty":       "",
		"scoped":      "fe80::1%eth0",
		"ipv4-mapped": "::ffff:203.0.113.7",
		"bad prefix":  "203.0.113.0/33",
		"range":       "203.0.113.1-203.0.113.9",
	} {
		// The bad entry among good ones: none of them may produce an ACL.
		acl, err := BuildIsolatedACL("demo", []string{"10.0.100.1"}, nil, []string{"203.0.113.7", entry})
		if err == nil {
			t.Errorf("%s: no error, ACL = %+v", name, acl)
			continue
		}
		if len(acl.Egress) != 0 {
			t.Errorf("%s: error with a partial ACL: %+v", name, acl)
		}
		if !strings.Contains(err.Error(), "deny") {
			t.Errorf("%s: err = %v, want it to name deny", name, err)
		}
	}
}

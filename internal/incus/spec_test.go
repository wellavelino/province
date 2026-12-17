package incus

import (
	"encoding/json"
	"net/netip"
	"strings"
	"testing"
)

func TestAllowedDestinationsExcludesPrivateSpecialTailnetAndHost(t *testing.T) {
	allowed := AllowedDestinations([]string{"203.0.113.42", "2001:db8::99"})
	contains := func(addr string) bool {
		a := netip.MustParseAddr(addr)
		for _, entry := range allowed {
			loS, hiS, ok := strings.Cut(entry, "-")
			if !ok {
				hiS = loS
			}
			lo, hi := netip.MustParseAddr(loS), netip.MustParseAddr(hiS)
			if a.Is4() == lo.Is4() && !a.Less(lo) && !hi.Less(a) {
				return true
			}
		}
		return false
	}
	for _, blocked := range []string{
		"0.0.0.1", "10.0.0.1", "100.64.0.1", "100.127.255.254", "127.0.0.1",
		"169.254.169.254", "172.16.0.1", "192.168.1.1", "224.0.0.1", "240.0.0.1", "255.255.255.255",
		"203.0.113.42",
		"::", "::1", "::ffff:10.0.0.1", "fc00::1", "fd7a:115c:a1e0::1", "fe80::1", "2001:db8::99",
	} {
		if contains(blocked) {
			t.Errorf("%s should be blocked by isolated ACL", blocked)
		}
	}
	for _, ok := range []string{
		"1.1.1.1", "8.8.8.8", "203.0.113.41", "203.0.113.43",
		"2001:db8::98", "2001:db8::9a", "2606:4700:4700::1111", "ff02::2",
	} {
		if !contains(ok) {
			t.Errorf("%s should be allowed by isolated ACL", ok)
		}
	}
}

func TestBuildIsolatedACL(t *testing.T) {
	if _, err := BuildIsolatedACL("demo", nil, nil, nil); err == nil {
		t.Fatal("expected error with no gateways")
	}
	acl, err := BuildIsolatedACL("demo", []string{"10.0.100.1"}, []string{"203.0.113.42"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if acl.Name != "province-demo" || len(acl.Egress) != 4 {
		t.Fatalf("acl = %+v", acl)
	}
	if acl.Egress[1].Destination != "10.0.100.1" || acl.Egress[1].DestinationPort != "53,67,547" {
		t.Fatalf("dns/dhcp rule = %+v", acl.Egress[1])
	}
	// Ingress defaults to drop, and a DHCPv4 offer does not match the
	// conntrack entry of a discover sent to 255.255.255.255: without this
	// rule an isolated env never gets an address. Only the gateway's server
	// port may answer, and only to the client port.
	if len(acl.Ingress) != 1 {
		t.Fatalf("ingress = %+v, want one DHCP reply rule", acl.Ingress)
	}
	in := acl.Ingress[0]
	if in.Action != "allow" || in.State != "enabled" || in.Protocol != "udp" ||
		in.Source != "10.0.100.1" || in.SourcePort != "67" || in.DestinationPort != "68" || in.Destination != "" {
		t.Fatalf("dhcp reply rule = %+v", in)
	}
	// The rule is DHCPv4 only: on a dual-stack network its source is the
	// IPv4 gateway, and an IPv6-only network gets no ingress rule at all.
	dual, err := BuildIsolatedACL("demo", []string{"10.0.100.1", "fd42::1"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(dual.Ingress) != 1 || dual.Ingress[0].Source != "10.0.100.1" {
		t.Fatalf("dual-stack ingress = %+v", dual.Ingress)
	}
	v6, err := BuildIsolatedACL("demo", []string{"fd42::1"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v6.Ingress == nil || len(v6.Ingress) != 0 {
		t.Fatalf("IPv6-only ingress = %#v, want an empty, non-nil list", v6.Ingress)
	}
}

func TestBuildInstancePost(t *testing.T) {
	post, err := BuildInstancePost(InstanceSpec{
		Name:              "agent1",
		Image:             "images:debian/13",
		Pool:              "default",
		Network:           "incusbr0",
		CPU:               2,
		RAM:               2048,
		Disk:              16,
		VM:                true,
		Isolated:          true,
		FreePageReporting: true,
	}, InstanceSource{Type: "image", Alias: "debian/13"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(post)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{
		`"type":"virtual-machine"`,
		`"profiles":[]`,
		`"security.acls":"province-agent1"`,
		`"security.acls.default.egress.action":"drop"`,
		`"security.acls.default.ingress.action":"drop"`,
		`"user.province.env":"agent1"`,
		`free-page-reporting = \"on\"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("JSON lacks %s:\n%s", want, s)
		}
	}
	// Non-isolated omits profiles so Incus applies the default profile.
	plain, err := BuildInstancePost(InstanceSpec{
		Name: "dev1", Pool: "default", CPU: 2, RAM: 2048, Disk: 16, Docker: true, TunDevice: true,
	}, InstanceSource{Type: "image", Alias: "debian/13"})
	if err != nil {
		t.Fatal(err)
	}
	pb, _ := json.Marshal(plain)
	ps := string(pb)
	if strings.Contains(ps, `"profiles"`) {
		t.Errorf("non-isolated set profiles:\n%s", ps)
	}
	for _, want := range []string{`"security.nesting":"true"`, `"source":"/dev/net/tun"`} {
		if !strings.Contains(ps, want) {
			t.Errorf("plain container lacks %s:\n%s", want, ps)
		}
	}
}

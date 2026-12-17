package env

import (
	"net/netip"
	"strings"
	"testing"
)

// destContains reports whether addr is in an Incus ACL destination list
// ("a-b,c-d,e"; a bare entry is a single address).
func destContains(t *testing.T, ranges, addr string) bool {
	t.Helper()
	a := netip.MustParseAddr(addr)
	for _, entry := range strings.Split(ranges, ",") {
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

// A host's deny list reaches the env's ACL: the denied addresses are not in
// the internet rule, while the rest of the internet is.
func TestIncusIsolatedCreateAppliesHostDeny(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	isolate(r, box)
	box.HostAddrs = []string{"203.0.113.7"}
	r.m.Cfg.Hosts[2].Deny = []string{"198.51.100.0/24", "2001:db8:42::/48"}

	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if len(box.CreatedACLs) != 1 {
		t.Fatalf("created ACLs = %+v", box.CreatedACLs)
	}
	acl := box.CreatedACLs[0]
	dest := acl.Egress[0].Destination
	for _, a := range []string{"198.51.100.0", "198.51.100.77", "198.51.100.255", "2001:db8:42::1", "2001:db8:42:ffff::1", "203.0.113.7"} {
		if destContains(t, dest, a) {
			t.Errorf("%s is allowed by the internet rule, want it denied", a)
		}
	}
	for _, a := range []string{"198.51.99.255", "198.51.101.0", "2001:db8:41:ffff::1", "2001:db8:43::1", "8.8.8.8", "2606:4700:4700::1111"} {
		if !destContains(t, dest, a) {
			t.Errorf("%s is denied by the internet rule, want it allowed", a)
		}
	}
	// The gateway rules do not depend on deny.
	if acl.Egress[1].Destination != "10.0.100.1,fd42::1" {
		t.Errorf("gateway rule = %+v", acl.Egress[1])
	}
}

// Without deny on the host, an address that would be denied is allowed.
func TestIncusIsolatedCreateWithoutDenyAllowsTheInternet(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	isolate(r, box)
	box.HostAddrs = []string{"203.0.113.7"}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if !destContains(t, box.CreatedACLs[0].Egress[0].Destination, "198.51.100.77") {
		t.Fatalf("198.51.100.77 is denied without a deny list: %+v", box.CreatedACLs[0].Egress[0])
	}
}

// A deny list that closes the whole internet stops the create before an ACL
// or an instance exists.
func TestIncusIsolatedCreateRefusesDenyThatLeavesNoInternet(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	isolate(r, box)
	box.HostAddrs = []string{"203.0.113.7"}
	r.m.Cfg.Hosts[2].Deny = []string{"0.0.0.0/0", "::/0"}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Apply: true}); err == nil || !strings.Contains(err.Error(), "deny") {
		t.Fatalf("err = %v, want a refusal naming deny", err)
	}
	if len(box.CreatedACLs) != 0 || len(box.Created) != 0 {
		t.Fatalf("created ACLs %+v, instances %+v", box.CreatedACLs, box.Created)
	}
}

// The plan says how many extra destinations are denied, and only when there
// are some.
func TestIncusIsolatedPlanMentionsDenyOnlyWhenSet(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	isolate(r, box)
	box.HostAddrs = []string{"203.0.113.7"}

	plain, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain.Plan, "deny") || !strings.Contains(plain.Plan, "ACL province-api") {
		t.Fatalf("plan without deny:\n%s", plain.Plan)
	}

	r.m.Cfg.Hosts[2].Deny = []string{"198.51.100.0/24", "2001:db8:42::/48"}
	with, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(with.Plan, "ACL province-api") || !strings.Contains(with.Plan, "deny: 2 entries") {
		t.Fatalf("plan with deny:\n%s", with.Plan)
	}
	// The plan does not list the addresses themselves.
	if strings.Contains(with.Plan, "198.51.100") || strings.Contains(with.Plan, "2001:db8") {
		t.Fatalf("plan names the denied addresses:\n%s", with.Plan)
	}
}

package config

import (
	"strings"
	"testing"
)

// deny only means something on an isolated host: on any other host the
// setting would look like a protection that is not there.
func TestDenyNeedsIsolatedHost(t *testing.T) {
	_, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, deny: [203.0.113.7] }", 1)))
	if err == nil || !strings.Contains(err.Error(), "deny") || !strings.Contains(err.Error(), "isolated") {
		t.Fatalf("err = %v, want a refusal that names deny and isolated", err)
	}
	// An isolated host with no deny list still loads, and the list is empty.
	c, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, network: incusbr0, isolated: true }", 1)))
	if err != nil || len(c.Hosts[0].Deny) != 0 {
		t.Fatalf("isolated without deny: %+v, %v", c, err)
	}
}

func denySite(entries string) string {
	return strings.Replace(incusSite, "remote: box }", "remote: box, network: incusbr0, isolated: true, deny: "+entries+" }", 1)
}

func TestDenyEntriesAreValidated(t *testing.T) {
	for _, ok := range []string{"203.0.113.7", "198.51.100.0/24", "2001:db8:42::/48", "2001:db8::7", "0.0.0.0/0"} {
		c, err := Load(writeYAML(t, denySite(`["`+ok+`"]`)))
		if err != nil {
			t.Errorf("%q refused: %v", ok, err)
			continue
		}
		if got := c.Hosts[0].Deny; len(got) != 1 || got[0] != ok {
			t.Errorf("%q: deny = %q", ok, got)
		}
	}
	// All three accepted kinds together.
	if _, err := Load(writeYAML(t, denySite(`[203.0.113.7, 198.51.100.0/24, "2001:db8:42::/48"]`))); err != nil {
		t.Errorf("mixed list refused: %v", err)
	}

	for name, entry := range map[string]string{
		"garbage":            "not-an-ip",
		"empty":              "",
		"scoped address":     "fe80::1%eth0",
		"host bits set":      "203.0.113.7/24",
		"v6 host bits set":   "2001:db8::1/48",
		"ipv4-mapped":        "::ffff:203.0.113.7",
		"ipv4-mapped CIDR":   "::ffff:203.0.113.0/120",
		"range":              "203.0.113.1-203.0.113.9",
		"hostname":           "example.com",
		"bad prefix length":  "203.0.113.0/33",
		"leading whitespace": " 203.0.113.7",
	} {
		_, err := Load(writeYAML(t, denySite(`["`+entry+`"]`)))
		if err == nil {
			t.Errorf("%s: %q was accepted", name, entry)
			continue
		}
		if !strings.Contains(err.Error(), "deny[0]") || !strings.Contains(err.Error(), entry) {
			t.Errorf("%s: err = %v, want it to name deny[0] and the entry", name, err)
		}
	}

	// The error points at the offending entry, not just the setting.
	_, err := Load(writeYAML(t, denySite(`[203.0.113.7, "not-an-ip"]`)))
	if err == nil || !strings.Contains(err.Error(), "deny[1]") || strings.Contains(err.Error(), "deny[0]") {
		t.Errorf("second entry bad: err = %v", err)
	}
}

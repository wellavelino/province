package config

import (
	"strings"
	"testing"
)

const virtaxHost = "backend: virtax, network: net_0123456789ab }"

func virtaxSite(host string) string {
	return strings.Replace(incusSite, "backend: incus, remote: box }", host, 1)
}

func TestVirtaxHost(t *testing.T) {
	if virtaxSite(virtaxHost) == incusSite {
		t.Fatal("incusSite no longer has the host line this test replaces")
	}
	c, err := Load(writeYAML(t, virtaxSite(virtaxHost)))
	if err != nil {
		t.Fatal(err)
	}
	h, err := c.HostByName("box")
	if err != nil || !h.IsVirtax() || h.IsIncus() || h.Image != DefaultVirtaxImage || h.StoragePool != "" {
		t.Fatalf("host = %+v, %v", h, err)
	}
}

func TestVirtaxHostRefusals(t *testing.T) {
	for _, c := range []struct{ host, want string }{
		{"backend: virtax }", "needs network"},
		{"backend: virtax, network: --json }", "needs network"},
		{"backend: virtax, network: n1, image: -x }", "not an OCI image name"},
		{"backend: virtax, network: n1, image: 'a b' }", "not an OCI image name"},
		{"backend: virtax, network: n1, remote: box }", "remote is for Incus hosts only"},
		{"backend: virtax, network: n1, project: p }", "project is for Incus hosts only"},
		{"backend: virtax, network: n1, storage_pool: p }", "storage_pool is for Incus hosts only"},
		{"backend: virtax, network: n1, isolated: true }", "isolated is for Incus hosts only"},
		{"backend: virtax, network: n1, untrusted: true }", "untrusted is for Incus hosts only"},
		{"backend: virtax, network: n1, bake: auto }", "bake is for Incus hosts only"},
		{"backend: virtax, network: n1, free_page_reporting: true }", "free_page_reporting is for Incus hosts only"},
		{"backend: other }", "backend must be incus or virtax"},
	} {
		if _, err := Load(writeYAML(t, virtaxSite(c.host))); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.host, err, c.want)
		}
	}
}

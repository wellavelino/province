package config

import (
	"strings"
	"testing"
)

// bake: auto is an Incus-only, opt-in host setting; any other value and
// any Proxmox host with it are refused when the config loads.
func TestBakeHost(t *testing.T) {
	c, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, bake: auto }", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := c.HostByName("box"); !h.AutoBake() {
		t.Fatalf("bake: auto not read: %+v", h)
	}
	if c, err := Load(writeYAML(t, incusSite)); err != nil || c.Hosts[0].AutoBake() {
		t.Fatalf("bake: auto is not the default: %+v, %v", c, err)
	}
	if _, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, bake: always }", 1))); err == nil || !strings.Contains(err.Error(), `bake must be auto or unset, got "always"`) {
		t.Fatalf("bake: always: err = %v", err)
	}
	proxmox := strings.Replace(mustRead(t, "testdata/site.yaml"), "ssh: pve1,", "ssh: pve1, bake: auto,", 1)
	if _, err := Load(writeYAML(t, proxmox)); err == nil || !strings.Contains(err.Error(), "bake is an incus setting") {
		t.Fatalf("proxmox: err = %v", err)
	}
}

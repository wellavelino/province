package config

import (
	"strings"
	"testing"
)

// bake: auto is an opt-in host setting; bake_disk and bake_ram customize
// the builder VM/container resources.
func TestBakeHost(t *testing.T) {
	c, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, bake: auto, bake_disk: 10, bake_ram: 4096 }", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := c.HostByName("box"); !h.AutoBake() || h.BakeDiskGiB() != 10 || h.BakeRAMMiB() != 4096 {
		t.Fatalf("bake settings not read: %+v", h)
	}
	if c, err := Load(writeYAML(t, incusSite)); err != nil || c.Hosts[0].AutoBake() || c.Hosts[0].BakeDiskGiB() != DefaultBakeDisk || c.Hosts[0].BakeRAMMiB() != DefaultBakeRAM {
		t.Fatalf("bake defaults: %+v, %v", c, err)
	}
	if _, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, bake: always }", 1))); err == nil || !strings.Contains(err.Error(), `bake must be auto or unset, got "always"`) {
		t.Fatalf("bake: always: err = %v", err)
	}
	if _, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, bake_disk: -1 }", 1))); err == nil || !strings.Contains(err.Error(), "bake_disk") {
		t.Fatalf("bake_disk -1: err = %v", err)
	}
	if _, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, bake_ram: 128 }", 1))); err == nil || !strings.Contains(err.Error(), "bake_ram") {
		t.Fatalf("bake_ram 128: err = %v", err)
	}
}

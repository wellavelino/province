package config

import (
	"strings"
	"testing"
)

// A site file from before the split fails with the Proxmox settings named
// and where they went, not only "field not found".
func TestOldProxmoxSiteFileNamesTheSplit(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{"user: dev\nvmid_start: 200\n", "vmid_start"},
		{"user: dev\ndefaults: {host: pve1, template: local:vztmpl/debian.tar.zst, storage: local-lvm, bridge: vmbr0, cpu: 1, ram: 512, disk: 4}\n", "defaults.template"},
		{"user: dev\nhosts:\n  - {name: pve1, node: pve1, endpoint: https://pve1.example:8006, ssh: pve1}\n", "hosts[0].node"},
		{"user: dev\nhosts:\n  - {name: box, backend: incus, remote: box}\n  - {name: pve1, token_env: PVE_TOKEN}\n", "hosts[1].token_env"},
	} {
		_, err := Load(writeYAML(t, c.body))
		if err == nil || !strings.Contains(err.Error(), "proxmox-transport") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err = %v, want it to name %s and proxmox-transport", c.body, err, c.want)
		}
	}
}

// backend: proxmox with no other Proxmox key still parses, and Validate
// points it at proxmox-transport.
func TestBackendProxmoxIsRefused(t *testing.T) {
	_, err := Load(writeYAML(t, "user: dev\nhosts:\n  - {name: pve1, backend: proxmox, remote: x}\n"))
	if err == nil || !strings.Contains(err.Error(), "proxmox-transport") {
		t.Fatalf("err = %v", err)
	}
}

// Unknown keys that are not Proxmox settings keep the plain error.
func TestUnknownKeyWithoutProxmoxHint(t *testing.T) {
	_, err := Load(writeYAML(t, "user: dev\nbogus: 1\n"))
	if err == nil || strings.Contains(err.Error(), "proxmox-transport") {
		t.Fatalf("err = %v", err)
	}
}

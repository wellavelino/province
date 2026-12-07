package tfgen

import (
	"regexp"
	"strings"
	"testing"
)

// Each lock pins exactly the provider version the generated config asks
// for, with tofu's own hashes: h1 (unpacked package, one per platform)
// so a cached package is accepted offline, and zh (the registry's zip
// sums, every platform) so a download is checked on any platform.
func TestLocksPinTheGeneratedVersions(t *testing.T) {
	for _, c := range []struct {
		lock    []byte
		source  string
		version string
	}{
		{IncusLock(), "registry.opentofu.org/lxc/incus", IncusProviderVersion},
		{ProxmoxLock(), "registry.opentofu.org/bpg/proxmox", ProxmoxProviderVersion},
	} {
		s := string(c.lock)
		if strings.Count(s, "provider \"") != 1 || !strings.Contains(s, "provider \""+c.source+"\" {\n") {
			t.Errorf("%s: lock is not for that provider alone:\n%s", c.source, s)
		}
		for _, want := range []string{`  version     = "` + c.version + `"`, `  constraints = "` + c.version + `"`} {
			if !strings.Contains(s, want+"\n") {
				t.Errorf("%s: lock lacks %s", c.source, want)
			}
		}
		// linux and darwin, amd64 and arm64.
		if h1 := len(regexp.MustCompile(`"h1:[A-Za-z0-9+/]{43}="`).FindAllString(s, -1)); h1 < 4 {
			t.Errorf("%s: %d h1 hashes, want one per platform at least", c.source, h1)
		}
		if zh := len(regexp.MustCompile(`"zh:[0-9a-f]{64}"`).FindAllString(s, -1)); zh < 4 {
			t.Errorf("%s: %d zh hashes", c.source, zh)
		}
	}
}

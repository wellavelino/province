package config

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeYAML(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "province.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadFullSite(t *testing.T) {
	t.Setenv("HOME", "/home/tester")
	c, err := Load("testdata/site.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.StateDir != "/home/tester/infra/province" {
		t.Errorf("state_dir = %q", c.StateDir)
	}
	if c.SSHPublicKeys[0] != "/home/tester/.ssh/id_ed25519.pub" || c.SSHPublicKeys[1] != "/etc/keys/ci.pub" {
		t.Errorf("ssh_public_keys = %q", c.SSHPublicKeys)
	}
	if c.User != "dev" || c.Tailscale.Tag != "tag:dev" || c.Tailscale.Tun != TunDevice {
		t.Errorf("user/tailscale = %q %+v", c.User, c.Tailscale)
	}
	if c.Defaults.CPU != 4 || c.Defaults.RAM != 4096 || c.Defaults.Disk != 32 {
		t.Errorf("defaults = %+v", c.Defaults)
	}
	h, err := c.HostByName("pve2")
	if err != nil {
		t.Fatal(err)
	}
	if !h.Sudo || h.Insecure || h.SSH != "admin@pve2.example" || h.DumpDir != "/mnt/dump" || h.TokenEnv != "PROVINCE_TOKEN_PVE2" {
		t.Errorf("pve2 = %+v", h)
	}
	d, err := c.DefaultHost()
	if err != nil || d.Name != "pve1" || !d.Insecure || d.TokenEnv != "PROXMOX_VE_API_TOKEN" {
		t.Errorf("DefaultHost = %+v, %v", d, err)
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	if u.Username == "root" {
		t.Skip("the OS user fallback refuses root by design")
	}
	c, err := Load("testdata/minimal.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c.User != u.Username {
		t.Errorf("user = %q, want OS user %q", c.User, u.Username)
	}
	if c.Tailscale.Tun != TunUserspace {
		t.Errorf("tun = %q", c.Tailscale.Tun)
	}
	if !c.Tailscale.SSHEnabled() {
		t.Error("tailscale.ssh must default to true")
	}
	if c.VMIDStart != 100 {
		t.Errorf("vmid_start default = %d", c.VMIDStart)
	}
	if len(c.GuestLocales) != 1 || c.GuestLocales[0] != "en_US.UTF-8" {
		t.Errorf("guest_locales default = %q", c.GuestLocales)
	}
	if c.Hosts[0].DumpDir != "/var/lib/vz/dump" {
		t.Errorf("dump_dir = %q", c.Hosts[0].DumpDir)
	}
	if c.Defaults.CPU != 2 || c.Defaults.RAM != 2048 || c.Defaults.Disk != 16 {
		t.Errorf("defaults = %+v", c.Defaults)
	}
	// A single host is the default host even without defaults.host.
	if h, err := c.DefaultHost(); err != nil || h.Name != "pve1" {
		t.Errorf("DefaultHost = %+v, %v", h, err)
	}
}

func TestLoadRejects(t *testing.T) {
	base, err := os.ReadFile("testdata/minimal.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]struct{ body, want string }{
		"unknown key":    {string(base) + "colour: blue\n", "colour"},
		"typo in host":   {strings.Replace(string(base), "ssh: pve1", "sshh: pve1", 1), "sshh"},
		"no hosts":       {strings.Split(string(base), "hosts:")[0], "hosts"},
		"no state_dir":   {strings.Replace(string(base), "state_dir: /srv/province\n", "", 1), "state_dir"},
		"bad tun":        {strings.Replace(string(base), `tag: "tag:dev"`, `tag: "tag:dev", tun: tap`, 1), "tun"},
		"http endpoint":  {strings.Replace(string(base), "https://", "http://", 1), "endpoint"},
		"bad token_env":  {strings.Replace(string(base), "ssh: pve1 }", "ssh: pve1, token_env: \"PVE-1 TOKEN\" }", 1), "token_env"},
		"low vmid_start": {"vmid_start: 99\n" + string(base), "vmid_start"},
		"bad locale":     {"guest_locales: [\"en_US.UTF-8; rm -rf /\"]\n" + string(base), "guest_locales"},
		"latin1 locale":  {"guest_locales: [de_DE.ISO-8859-1]\n" + string(base), "guest_locales"},
		"token_env $":    {strings.Replace(string(base), "ssh: pve1 }", "ssh: pve1, token_env: \"$X\" }", 1), "token_env"},
		"empty file":     {"", "state_dir"},
		"bad user":       {"user: \"dev; rm\"\n" + string(base), "user"},
		"root user":      {"user: root\n" + string(base), "user"},
	}
	for name, c := range cases {
		_, err := Load(writeYAML(t, c.body))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want mention of %q", name, err, c.want)
		}
	}
	if _, err := Load(""); err == nil || !strings.Contains(err.Error(), "PROVINCE_CONFIG") || !strings.Contains(err.Error(), "province init") {
		t.Errorf("empty path: %v", err)
	}
}

func TestValidTag(t *testing.T) {
	for tag, want := range map[string]bool{"tag:dev": true, "tag:ci-1": true, "dev": false, "tag:": false, "tag:a,tag:b": false, "": false} {
		if got := ValidTag(tag); got != want {
			t.Errorf("ValidTag(%q) = %v, want %v", tag, got, want)
		}
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"demo", "proj-x1", "a", strings.Repeat("a", 63)} {
		if err := ValidName(ok); err != nil {
			t.Errorf("ValidName(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "Demo", "../x", "a_b", "a.b", "-a", "a-", "1abc", "a b", strings.Repeat("a", 64)} {
		if ValidName(bad) == nil {
			t.Errorf("ValidName(%q) accepted", bad)
		}
	}
}

func TestHostLookupErrors(t *testing.T) {
	c := &Config{Hosts: []Host{{Name: "pve1"}, {Name: "pve2"}}}
	if _, err := c.HostByName("pve9"); err == nil || !strings.Contains(err.Error(), "pve9") {
		t.Errorf("HostByName unknown: %v", err)
	}
	if _, err := c.DefaultHost(); err == nil || !strings.Contains(err.Error(), "--host") {
		t.Errorf("DefaultHost ambiguous: %v", err)
	}
}

func TestOSUserFallbackThatIsInvalidSaysToSetUser(t *testing.T) {
	defer func(f func() (*user.User, error)) { currentUser = f }(currentUser)
	currentUser = func() (*user.User, error) { return &user.User{Username: "Alice"}, nil }
	_, err := Load("testdata/minimal.yaml")
	if err == nil || !strings.Contains(err.Error(), "OS user \"Alice\"") || !strings.Contains(err.Error(), "set user: in the site config") {
		t.Fatalf("err = %v", err)
	}
	// An explicit user is not blamed on the OS.
	base, _ := os.ReadFile("testdata/minimal.yaml")
	_, err = Load(writeYAML(t, "user: Alice\n"+string(base)))
	if err == nil || strings.Contains(err.Error(), "OS user") {
		t.Fatalf("explicit user: %v", err)
	}
}

func TestTailscaleSSHCanBeTurnedOff(t *testing.T) {
	base, _ := os.ReadFile("testdata/minimal.yaml")
	off := strings.Replace(string(base), `tag: "tag:dev"`, `tag: "tag:dev", ssh: false`, 1)
	c, err := Load(writeYAML(t, "user: dev\n"+off))
	if err != nil {
		t.Fatal(err)
	}
	if c.Tailscale.SSHEnabled() {
		t.Fatal("ssh: false ignored")
	}
	on := strings.Replace(string(base), `tag: "tag:dev"`, `tag: "tag:dev", ssh: true`, 1)
	if c, err = Load(writeYAML(t, "user: dev\n"+on)); err != nil || !c.Tailscale.SSHEnabled() {
		t.Fatalf("ssh: true: %v", err)
	}
}

func TestGuestLocalesExplicit(t *testing.T) {
	base, _ := os.ReadFile("testdata/minimal.yaml")
	c, err := Load(writeYAML(t, "user: dev\nguest_locales: [pt_BR.UTF-8, en_GB.UTF-8]\n"+string(base)))
	if err != nil || strings.Join(c.GuestLocales, ",") != "pt_BR.UTF-8,en_GB.UTF-8" {
		t.Fatalf("%q, %v", c.GuestLocales, err)
	}
	c, err = Load(writeYAML(t, "user: dev\nguest_locales: []\n"+string(base)))
	if err != nil || len(c.GuestLocales) != 0 {
		t.Fatalf("empty list: %q, %v", c.GuestLocales, err)
	}
}

func TestIsolatedHost(t *testing.T) {
	c, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, network: incusbr0, isolated: true }", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := c.HostByName("box"); !h.Isolated {
		t.Fatalf("isolated not read: %+v", h)
	}
	if c, err := Load(writeYAML(t, incusSite)); err != nil || c.Hosts[0].Isolated {
		t.Fatalf("isolated is not the default: %+v, %v", c, err)
	}
	cases := map[string]struct{ body, want string }{
		"incus without network": {strings.Replace(incusSite, "remote: box }", "remote: box, isolated: true }", 1), "isolated needs network"},
		"proxmox":               {strings.Replace(mustRead(t, "testdata/site.yaml"), "ssh: pve1,", "ssh: pve1, isolated: true,", 1), "isolated is not supported on proxmox hosts"},
	}
	for name, c := range cases {
		if _, err := Load(writeYAML(t, c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want mention of %q", name, err, c.want)
		}
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUntrustedHost(t *testing.T) {
	untrusted := func(extra string) string {
		return strings.Replace(incusSite, "remote: box }", "remote: box, network: incusbr0, isolated: true, untrusted: true"+extra+" }", 1)
	}
	c, err := Load(writeYAML(t, untrusted(`, tag: "tag:agent", max_ttl: 12h`)))
	if err != nil {
		t.Fatal(err)
	}
	h, _ := c.HostByName("box")
	if !h.Untrusted || c.TagFor(h) != "tag:agent" || h.TTLCap() != 12*time.Hour {
		t.Fatalf("host = %+v, tag %s, cap %s", h, c.TagFor(h), h.TTLCap())
	}
	// Defaults: a 24h cap; a host without its own tag gets the site tag.
	c, err = Load(writeYAML(t, untrusted("")))
	if err != nil {
		t.Fatal(err)
	}
	if h := c.Hosts[0]; h.TTLCap() != DefaultMaxTTL || DefaultMaxTTL != 24*time.Hour || c.TagFor(h) != "tag:dev" {
		t.Fatalf("defaults: cap %s, tag %s", h.TTLCap(), c.TagFor(h))
	}

	twoHosts := func(second string) string {
		return untrusted("") + "  - { name: other, backend: incus, remote: other" + second + " }\n"
	}
	cases := map[string]struct{ body, want string }{
		"not isolated":    {strings.Replace(incusSite, "remote: box }", "remote: box, untrusted: true }", 1), "untrusted needs isolated: true"},
		"proxmox":         {strings.Replace(mustRead(t, "testdata/site.yaml"), "ssh: pve1,", "ssh: pve1, untrusted: true,", 1), "untrusted is not supported on proxmox hosts"},
		"tun device":      {strings.Replace(untrusted(""), `tag: "tag:dev" }`, `tag: "tag:dev", tun: device }`, 1), "tailscale.tun: device"},
		"bad tag":         {untrusted(`, tag: agent`), "tag must look like tag:<name>"},
		"max_ttl trusted": {strings.Replace(incusSite, "remote: box }", "remote: box, max_ttl: 2h }", 1), "max_ttl is for untrusted hosts"},
		"max_ttl bad":     {untrusted(`, max_ttl: soon`), "max_ttl"},
		"max_ttl zero":    {untrusted(`, max_ttl: 0s`), "max_ttl"},
		"shared tag":      {twoHosts(""), "needs a tag of its own"},
		"tag list":        {untrusted(`, tag: "tag:agent,tag:dev"`), "tag must look like tag:<name>"},
		"site tag list":   {strings.Replace(untrusted(""), `tag: "tag:dev" }`, `tag: "tag:dev,tag:x" }`, 1), "tailscale.tag must look like tag:<name>"},
		"site tag reused": {twoHosts(`, tag: "tag:other"`), "needs a tag of its own"},
		"own = site tag":  {strings.Replace(twoHosts(`, tag: "tag:other"`), "untrusted: true", `untrusted: true, tag: "tag:dev"`, 1), "needs a tag of its own"},
		"trusted shares":  {strings.Replace(twoHosts(`, tag: "tag:x"`), "untrusted: true", `untrusted: true, tag: "tag:x"`, 1), "needs a tag of its own"},
	}
	for name, c := range cases {
		if _, err := Load(writeYAML(t, c.body)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want mention of %q", name, err, c.want)
		}
	}
	// Untrusted hosts only: the site tag is theirs, no host tag needed.
	allUntrusted := strings.Replace(twoHosts(""), "remote: other }", "remote: other, network: incusbr0, isolated: true, untrusted: true }", 1)
	if _, err := Load(writeYAML(t, allUntrusted)); err != nil {
		t.Fatalf("untrusted-only site: %v", err)
	}
	// Distinct tags and auth keys: the untrusted host has its own.
	if _, err := Load(writeYAML(t, strings.Replace(twoHosts(""), "untrusted: true", `untrusted: true, tag: "tag:agent", auth_key_env: TS_AUTHKEY_AGENT`, 1))); err != nil {
		t.Fatalf("distinct tags: %v", err)
	}
}

func TestAuthKeyEnv(t *testing.T) {
	two := func(first, second string) string {
		return strings.Replace(incusSite, "remote: box }", "remote: box"+first+" }", 1) +
			"  - { name: other, backend: incus, remote: other" + second + " }\n"
	}
	// Any tag name, each host with its own key variable; unset is TS_AUTHKEY.
	c, err := Load(writeYAML(t, two(`, tag: "tag:ci-runner-7", auth_key_env: TS_AUTHKEY_CI_RUNNER_7`, `, tag: "tag:lxc"`)))
	if err != nil {
		t.Fatal(err)
	}
	if h := c.Hosts[0]; h.AuthKeyVar() != "TS_AUTHKEY_CI_RUNNER_7" || c.TagFor(h) != "tag:ci-runner-7" {
		t.Errorf("host 0: key %s, tag %s", h.AuthKeyVar(), c.TagFor(h))
	}
	if h := c.Hosts[1]; h.AuthKeyVar() != "TS_AUTHKEY" || h.AuthKeyVar() != DefaultAuthKeyEnv {
		t.Errorf("host 1: key %s", h.AuthKeyVar())
	}
	// A Proxmox host takes it too.
	if _, err := Load(writeYAML(t, strings.Replace(mustRead(t, "testdata/site.yaml"), "ssh: pve1,", "ssh: pve1, auth_key_env: TS_AUTHKEY_PVE,", 1))); err != nil {
		t.Errorf("proxmox auth_key_env: %v", err)
	}

	// The suffix may hold _ anywhere, as documented.
	for _, good := range []string{"TS_AUTHKEY_TEAM__CI", "TS_AUTHKEY_TEAM_", "TS_AUTHKEY__CI"} {
		if _, err := Load(writeYAML(t, two(", auth_key_env: "+good, ""))); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
	for _, bad := range []string{"PATH", "TS_API_KEY", "TS_AUTHKEYX", "TS_AUTHKEY_", "TS_AUTHKEY__", "TS_AUTHKEY_a", "TS_AUTHKEY_lower", "ts_authkey", "TS_AUTHKEY_A-B", "PROXMOX_VE_API_TOKEN"} {
		if _, err := Load(writeYAML(t, two(", auth_key_env: "+bad, ""))); err == nil || !strings.Contains(err.Error(), "auth_key_env") {
			t.Errorf("%s: err = %v, want an auth_key_env refusal", bad, err)
		}
	}

	// An untrusted host must not share a trusted host's auth key: the key
	// is handed to the guest, and could join nodes with the trusted tag.
	untrusted := ", network: incusbr0, isolated: true, untrusted: true, tag: \"tag:agent\""
	for name, body := range map[string]string{
		"both default":    two(untrusted, ""),
		"same named key":  two(untrusted+", auth_key_env: TS_AUTHKEY_A", ", auth_key_env: TS_AUTHKEY_A"),
		"default spelled": two(untrusted+", auth_key_env: TS_AUTHKEY", ""),
	} {
		if _, err := Load(writeYAML(t, body)); err == nil || !strings.Contains(err.Error(), "auth key of its own") {
			t.Errorf("%s: err = %v, want an auth key refusal", name, err)
		}
	}
	if _, err := Load(writeYAML(t, two(untrusted+", auth_key_env: TS_AUTHKEY_A", ""))); err != nil {
		t.Errorf("own key: %v", err)
	}
	// Untrusted hosts only: sharing among them is fine.
	if _, err := Load(writeYAML(t, two(untrusted, untrusted))); err != nil {
		t.Errorf("untrusted-only site: %v", err)
	}
}

func TestParseTTL(t *testing.T) {
	for s, want := range map[string]time.Duration{"30m": 30 * time.Minute, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour} {
		if d, err := ParseTTL(s); err != nil || d != want {
			t.Errorf("%s: %s, %v", s, d, err)
		}
	}
	for _, s := range []string{"", "0s", "-1h", "soon", "0d", "1.5d"} {
		if _, err := ParseTTL(s); err == nil {
			t.Errorf("%q: no error", s)
		}
	}
}

// free_page_reporting is an Incus-only, opt-in host setting.
func TestFreePageReportingHost(t *testing.T) {
	c, err := Load(writeYAML(t, strings.Replace(incusSite, "remote: box }", "remote: box, free_page_reporting: true }", 1)))
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := c.HostByName("box"); !h.FreePageReporting {
		t.Fatalf("free_page_reporting not read: %+v", h)
	}
	if c, err := Load(writeYAML(t, incusSite)); err != nil || c.Hosts[0].FreePageReporting {
		t.Fatalf("free_page_reporting is not the default: %+v, %v", c, err)
	}
	proxmox := strings.Replace(mustRead(t, "testdata/site.yaml"), "ssh: pve1,", "ssh: pve1, free_page_reporting: true,", 1)
	if _, err := Load(writeYAML(t, proxmox)); err == nil || !strings.Contains(err.Error(), "free_page_reporting is an incus setting") {
		t.Fatalf("proxmox: err = %v", err)
	}
}

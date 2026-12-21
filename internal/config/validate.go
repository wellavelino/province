package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var (
	nameRE   = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$`)
	userRE   = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
	localeRE = regexp.MustCompile(`^[a-z]{2,3}(_[A-Z]{2})?\.UTF-8$`)
	// Debian package names, optionally pinned: name or name=version.
	packageRE = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+(=[A-Za-z0-9.+:~-]+)?$`)
	// mise tool names, plain (go) or with a backend (npm:prettier, aqua:cli/cli).
	toolRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(:[A-Za-z0-9@._/-]+)?$`)
	versionRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_-]*$`)
	// Incus remote, project, pool and network names.
	incusNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	// virtax network ids, such as net_0123456789ab.
	virtaxNetRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	recipeRE    = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
)

// ValidName checks an environment name: a DNS label of lowercase letters,
// digits and hyphens, starting with a letter, at most 63 characters. It is
// used as the guest hostname, the tailnet hostname and a state directory.
func ValidName(s string) error {
	if !nameRE.MatchString(s) {
		return fmt.Errorf("invalid name %q: use 1-63 lowercase letters, digits or '-', starting with a letter and not ending with '-'", s)
	}
	return nil
}

// Validate checks the loaded config.
func (c *Config) Validate() error {
	var problems []string
	add := func(format string, a ...any) { problems = append(problems, fmt.Sprintf(format, a...)) }

	if c.StateDir == "" {
		add("state_dir is required")
	}
	if !userRE.MatchString(c.User) || c.User == "root" {
		if c.userFromOS {
			add("user is not set and the OS user %q is not a valid guest user name (lowercase, not root): set user: in the site config", c.User)
		} else {
			add("user %q must be a plain Linux user name (not root)", c.User)
		}
	}
	for _, l := range c.GuestLocales {
		if !localeRE.MatchString(l) {
			add("guest_locales: %q is not a UTF-8 locale like en_US.UTF-8", l)
		}
	}
	if len(c.SSHPublicKeys) == 0 {
		add("ssh_public_keys needs at least one public key file")
	}
	if !tagRE.MatchString(c.Tailscale.Tag) {
		add("tailscale.tag must look like tag:<name>, got %q", c.Tailscale.Tag)
	}
	if c.Tailscale.Tun != TunUserspace && c.Tailscale.Tun != TunDevice {
		add("tailscale.tun must be %s or %s, got %q", TunUserspace, TunDevice, c.Tailscale.Tun)
	}
	c.validateUntrusted(add)
	if c.Defaults.CPU < 1 || c.Defaults.RAM < 64 || c.Defaults.Disk < 1 {
		add("defaults.cpu, defaults.ram and defaults.disk must be positive")
	}
	if len(c.Hosts) == 0 {
		add("hosts needs at least one host")
	}
	seen := map[string]bool{}
	for i, h := range c.Hosts {
		where := fmt.Sprintf("hosts[%d]", i)
		if h.Name == "" {
			add("%s: name is required", where)
		} else if seen[h.Name] {
			add("%s: duplicate name %q", where, h.Name)
		}
		seen[h.Name] = true
		switch h.Backend {
		case BackendIncus:
			validateIncusHost(h, where, add)
		case BackendVirtax:
			validateVirtaxHost(h, where, add)
		case "proxmox":
			add("%s: proxmox support moved to proxmox-transport; province manages Incus hosts only", where)
		default:
			add("%s: backend must be %s or %s, got %q", where, BackendIncus, BackendVirtax, h.Backend)
		}
	}
	if c.Defaults.Host != "" && !seen[c.Defaults.Host] {
		add("defaults.host %q is not in hosts", c.Defaults.Host)
	}
	c.validateRecipes(add)
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func validateIncusHost(h Host, where string, add func(string, ...any)) {
	if h.Remote == "" {
		add("%s: remote is required for an incus host (an Incus remote set up with `incus remote add`)", where)
	}
	for k, v := range map[string]string{"remote": h.Remote, "project": h.Project, "storage_pool": h.StoragePool, "network": h.Network} {
		if v != "" && !incusNameRE.MatchString(v) {
			add("%s: %s %q is not a valid Incus name", where, k, v)
		}
	}
	if h.Untrusted && !h.Isolated {
		add("%s: untrusted needs isolated: true (and network), so its envs cannot reach the LAN", where)
	}
	if h.Isolated && h.Network == "" {
		add("%s: isolated needs network: the Incus bridge network eth0 is attached to (e.g. incusbr0), so the ACL can be set on that NIC", where)
	}
	if h.Bake != "" && h.Bake != BakeAuto {
		add("%s: bake must be %s or unset, got %q", where, BakeAuto, h.Bake)
	}
	if h.BakeDisk < 0 {
		add("%s: bake_disk must be positive, got %d", where, h.BakeDisk)
	}
	if h.BakeRAM < 0 || (h.BakeRAM > 0 && h.BakeRAM < 256) {
		add("%s: bake_ram must be at least 256 MiB, got %d", where, h.BakeRAM)
	}
	if strings.ContainsAny(h.Image, " \t\n") {
		add("%s: image %q must not contain spaces", where, h.Image)
	}
}

// validateVirtaxHost refuses the settings only Incus hosts have, so that none
// is silently ignored: isolated and untrusted promise a protection that the
// virtax backend does not give.
func validateVirtaxHost(h Host, where string, add func(string, ...any)) {
	if !virtaxNetRE.MatchString(h.Network) {
		add("%s: a virtax host needs network, the id of a virtax network (see `vx network list`), got %q", where, h.Network)
	}
	if h.Image == "" || strings.HasPrefix(h.Image, "-") || strings.ContainsAny(h.Image, " \t\n") {
		add("%s: image %q is not an OCI image name", where, h.Image)
	}
	for _, f := range []struct {
		key string
		set bool
	}{
		{"remote", h.Remote != ""},
		{"project", h.Project != ""},
		{"storage_pool", h.StoragePool != ""},
		{"free_page_reporting", h.FreePageReporting},
		{"bake", h.Bake != ""},
		{"bake_disk", h.BakeDisk != 0},
		{"bake_ram", h.BakeRAM != 0},
		{"isolated", h.Isolated},
		{"untrusted", h.Untrusted},
		{"max_ttl", h.MaxTTL != ""},
	} {
		if f.set {
			add("%s: %s is for Incus hosts only, not virtax", where, f.key)
		}
	}
}

func (c *Config) validateRecipes(add func(string, ...any)) {
	for _, name := range c.recipeNames() {
		r := c.Recipes[name]
		where := "recipes." + name
		if !recipeRE.MatchString(name) || name == RecipeNone {
			add("%s: recipe names are lowercase letters, digits, '-' or '_', starting with a letter, and not %q", where, RecipeNone)
		}
		for _, p := range r.Packages {
			if !packageRE.MatchString(p) {
				add("%s: package %q is not a Debian package name", where, p)
			}
		}
		for t, v := range r.Tools {
			if !toolRE.MatchString(t) {
				add("%s: tool %q is not a mise tool name", where, t)
			}
			if !versionRE.MatchString(v) {
				add("%s: tool %s has version %q; use a version like 1.24, lts or latest", where, t, v)
			}
		}
		if r.Dotfiles != "" {
			if u, err := url.Parse(r.Dotfiles); err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
				add("%s: dotfiles must be an https git URL without credentials, got %q", where, r.Dotfiles)
			}
		}
		for i, cmd := range r.Run {
			if strings.TrimSpace(cmd) == "" {
				add("%s: run[%d] is empty", where, i)
			}
		}
		if _, err := c.ResolveRecipe(name); err != nil {
			add("%s: %v", where, err)
		}
	}
	if d := c.Defaults.Recipe; d != "" && d != RecipeNone {
		if _, ok := c.Recipes[d]; !ok {
			add("defaults.recipe %q is not in recipes", d)
		}
	}
}

// authKeyEnvRE is an auth_key_env: TS_AUTHKEY or TS_AUTHKEY_<SUFFIX>, so
// it cannot name an unrelated variable. The suffix is A-Z, 0-9 and _, with
// at least one letter or digit.
var authKeyEnvRE = regexp.MustCompile(`^TS_AUTHKEY(_[A-Z0-9_]*[A-Z0-9][A-Z0-9_]*)?$`)

// tagRE is one tailnet tag; a comma list would advertise several.
var tagRE = regexp.MustCompile(`^tag:[A-Za-z0-9][A-Za-z0-9-]*$`)

// ValidTag reports whether tag is one tailnet tag, tag:<name>.
func ValidTag(tag string) bool { return tagRE.MatchString(tag) }

// validateUntrusted checks what holds across hosts for untrusted ones:
// their tag, max_ttl, and that their envs can be VMs.
func (c *Config) validateUntrusted(add func(string, ...any)) {
	tags := map[string][]string{} // effective tag -> host names
	var untrusted []Host
	for i, h := range c.Hosts {
		where := fmt.Sprintf("hosts[%d]", i)
		if h.Tag != "" && !tagRE.MatchString(h.Tag) {
			add("%s: tag must look like tag:<name>, got %q", where, h.Tag)
		}
		if h.AuthKeyEnv != "" && !authKeyEnvRE.MatchString(h.AuthKeyEnv) {
			add("%s: auth_key_env must be TS_AUTHKEY or TS_AUTHKEY_<SUFFIX> (A-Z, 0-9, _; at least one letter or digit), got %q", where, h.AuthKeyEnv)
		}
		if h.MaxTTL != "" {
			if !h.Untrusted {
				add("%s: max_ttl is for untrusted hosts", where)
			} else if _, err := ParseTTL(h.MaxTTL); err != nil {
				add("%s: max_ttl: %v", where, err)
			}
		}
		tags[c.TagFor(h)] = append(tags[c.TagFor(h)], h.Name)
		if h.Untrusted {
			untrusted = append(untrusted, h)
		}
	}
	trusted := len(untrusted) < len(c.Hosts)
	for _, h := range untrusted {
		if !trusted {
			break // an untrusted-only site: the site tag is theirs
		}
		tag := c.TagFor(h)
		shared := h.Tag == "" || h.Tag == c.Tailscale.Tag
		for _, other := range tags[tag] {
			if o, _ := c.HostByName(other); other != h.Name && !o.Untrusted {
				shared = true
			}
		}
		if shared {
			add("untrusted host %s needs a tag of its own (tag: on the host, not tailscale.tag %s nor a trusted host's), one the tailnet policy grants nothing and no funnel", h.Name, c.Tailscale.Tag)
		}
		// The auth key is handed to the guest; a trusted host's key there
		// could join other nodes with the trusted tag.
		for _, o := range c.Hosts {
			if !o.Untrusted && o.AuthKeyVar() == h.AuthKeyVar() {
				add("untrusted host %s needs an auth key of its own (auth_key_env, a key tagged with its tag only), not %s, which trusted host %s uses", h.Name, h.AuthKeyVar(), o.Name)
				break
			}
		}
	}
}

// Package config loads the site file (province.yaml), which lives in the
// user's private repo, never in this one.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Config is the site file.
type Config struct {
	StateDir      string    `yaml:"state_dir"`
	User          string    `yaml:"user"`
	SSHPublicKeys []string  `yaml:"ssh_public_keys"`
	Tailscale     Tailscale `yaml:"tailscale"`
	Defaults      Defaults  `yaml:"defaults"`
	Hosts         []Host    `yaml:"hosts"`
	// GuestLocales are generated in each guest so locales forwarded by
	// ssh clients work. Default [en_US.UTF-8]; [] generates none.
	GuestLocales []string `yaml:"guest_locales"`
	// Recipes say what an env has inside, by name (see Recipe).
	Recipes map[string]Recipe `yaml:"recipes"`

	userFromOS bool // User was not set and came from the OS user
}

// currentUser is user.Current, replaceable in tests.
var currentUser = user.Current

// Tailscale configures how guests join the tailnet.
type Tailscale struct {
	Tag string `yaml:"tag"` // e.g. "tag:dev"
	Tun string `yaml:"tun"` // userspace (default) | device
	// SSH turns on Tailscale SSH in each guest (tailnet policy decides who
	// logs in). Default true; the user's authorized_keys are installed
	// either way as the LAN fallback.
	SSH *bool `yaml:"ssh"`
}

// SSHEnabled reports whether Tailscale SSH is on (the default).
func (t Tailscale) SSHEnabled() bool { return t.SSH == nil || *t.SSH }

// Defaults for env create.
type Defaults struct {
	Host string `yaml:"host"`
	CPU  int    `yaml:"cpu"`
	RAM  int    `yaml:"ram"`  // MiB
	Disk int    `yaml:"disk"` // GiB
	// Recipe applied by env create when --recipe is not given; empty or
	// "none" applies none.
	Recipe string `yaml:"recipe"`
}

// Recipe is what an env should have inside, applied after bootstrap and
// again by env provision. Every step is safe to repeat.
type Recipe struct {
	// Include names recipes applied first; this recipe's values win.
	Include []string `yaml:"include"`
	// Packages are installed with apt-get.
	Packages []string `yaml:"packages"`
	// Tools maps a mise tool name to its version, e.g. go: "1.24".
	Tools map[string]string `yaml:"tools"`
	// Dotfiles is an https git URL cloned into ~/.dotfiles; its
	// install.sh, if any, runs as the user.
	Dotfiles string `yaml:"dotfiles"`
	// Run holds commands run as root after everything else.
	Run []string `yaml:"run"`
}

// Host is one Incus server or virtax cluster where envs run.
type Host struct {
	Name string `yaml:"name"`
	// Backend is incus (the default) or virtax. A virtax host takes only
	// name, network (a network id), image (an OCI image), tag and
	// auth_key_env; vx finds the cluster by itself.
	Backend string `yaml:"backend"`

	// Remote names an Incus remote already set up with `incus remote add`
	// (or the built-in "local" remote); province authenticates through it.
	Remote      string `yaml:"remote"`
	Project     string `yaml:"project"`      // default: the remote's default project
	StoragePool string `yaml:"storage_pool"` // root disk pool (default "default")
	Network     string `yaml:"network"`      // eth0 network; empty keeps the profile's NIC
	Image       string `yaml:"image"`        // default images:debian/13
	// FreePageReporting turns on virtio-balloon free page reporting in
	// VMs on this host, so the host gets memory the guest frees back. It
	// sets raw.qemu.conf, which a restricted project refuses unless it
	// sets restricted.virtual-machines.lowlevel=allow.
	FreePageReporting bool `yaml:"free_page_reporting"`
	// Bake: auto makes env create use an image baked for the env's recipe
	// (its packages and tools on top of image:), baking it the first time
	// a recipe's content is seen. Works for both VMs and containers.
	Bake string `yaml:"bake"`
	// BakeDisk is the builder root disk size in GiB for auto-baked and
	// manual images on this host (default 4). For VMs, envs created from
	// the image must have --disk >= bake_disk.
	BakeDisk int `yaml:"bake_disk"`
	// BakeRAM is the builder memory limit in MiB (default 2048).
	BakeRAM int `yaml:"bake_ram"`

	// Isolated: envs on this host reach the internet but not the LAN
	// (private and link-local ranges, the host included) or the tailnet
	// ranges through the host, enforced on the host. Incus hosts only for now; needs network.
	Isolated bool `yaml:"isolated"`

	// Untrusted: for code nobody vouches for, such as AI agents. Envs on
	// this host are VMs, isolated, with a TTL of at most MaxTTL, and are
	// never published (Funnel). Incus hosts only; needs isolated.
	Untrusted bool `yaml:"untrusted"`
	// Tag is the tailnet tag of envs on this host; empty means
	// tailscale.tag. An untrusted host needs a tag of its own when the
	// site has other hosts.
	Tag string `yaml:"tag"`
	// AuthKeyEnv names the env var holding the Tailscale auth key for envs
	// on this host, TS_AUTHKEY or TS_AUTHKEY_<SUFFIX>; default TS_AUTHKEY.
	// A key carries its own tags, so hosts with different tags each name
	// their own key. The key itself never goes in the config.
	AuthKeyEnv string `yaml:"auth_key_env"`
	// MaxTTL (untrusted hosts) is both the default and the longest --ttl
	// of an env on this host: a Go duration or whole days, such as 24h or
	// 7d. Default 24h.
	MaxTTL string `yaml:"max_ttl"`
}

// DefaultMaxTTL is an untrusted host's max_ttl when unset.
const DefaultMaxTTL = 24 * time.Hour

// TTLCap is h's max_ttl, DefaultMaxTTL when unset or invalid (Validate
// refuses an invalid one).
func (h Host) TTLCap() time.Duration {
	if d, err := ParseTTL(h.MaxTTL); err == nil {
		return d
	}
	return DefaultMaxTTL
}

// AuthKeyVar is the env var holding h's Tailscale auth key.
func (h Host) AuthKeyVar() string {
	if h.AuthKeyEnv == "" {
		return DefaultAuthKeyEnv
	}
	return h.AuthKeyEnv
}

// TagFor is the tailnet tag of envs on host h.
func (c *Config) TagFor(h Host) string {
	if h.Tag != "" {
		return h.Tag
	}
	return c.Tailscale.Tag
}

// ParseTTL reads a time to live: a Go duration (90m, 24h) or a whole
// number of days (7d); it must be positive.
func ParseTTL(s string) (time.Duration, error) {
	d, err := time.ParseDuration(s)
	if n, found := strings.CutSuffix(s, "d"); err != nil && found {
		if days, aerr := strconv.Atoi(n); aerr == nil && days > 0 && days <= 100000 {
			d, err = time.Duration(days)*24*time.Hour, nil
		}
	}
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("want a positive duration such as 30m, 24h or 7d, got %q", s)
	}
	return d, nil
}

// BackendName is h's backend, incus unless set.
func (h Host) BackendName() string {
	if h.Backend == "" {
		return BackendIncus
	}
	return h.Backend
}

// BakeAuto is the only value of a host's bake: setting.
const (
	BakeAuto        = "auto"
	DefaultBakeDisk = 4    // GiB
	DefaultBakeRAM  = 2048 // MiB
)

// AutoBake reports whether env create bakes and uses an image per recipe
// on h (bake: auto).
func (h Host) AutoBake() bool { return h.Bake == BakeAuto }

// BakeDiskGiB returns h's builder disk size in GiB (default 4).
func (h Host) BakeDiskGiB() int {
	if h.BakeDisk > 0 {
		return h.BakeDisk
	}
	return DefaultBakeDisk
}

// BakeRAMMiB returns h's builder memory limit in MiB (default 2048).
func (h Host) BakeRAMMiB() int {
	if h.BakeRAM > 0 {
		return h.BakeRAM
	}
	return DefaultBakeRAM
}

// IsIncus reports whether h is an Incus host.
func (h Host) IsIncus() bool { return h.BackendName() == BackendIncus }

// IsVirtax reports whether h is a virtax cluster.
func (h Host) IsVirtax() bool { return h.BackendName() == BackendVirtax }

const (
	BackendIncus  = "incus"
	BackendVirtax = "virtax"
	// RecipeNone on the command line or in defaults.recipe applies no recipe.
	RecipeNone = "none"
	// DefaultIncusImage and DefaultIncusPool apply to incus hosts.
	DefaultIncusImage = "images:debian/13"
	DefaultIncusPool  = "default"
	// DefaultVirtaxImage is the OCI image virtax envs start from.
	DefaultVirtaxImage = "docker.io/library/debian:13"

	TunUserspace = "userspace"
	TunDevice    = "device"
	// DefaultAuthKeyEnv is the auth key variable of hosts without auth_key_env.
	DefaultAuthKeyEnv = "TS_AUTHKEY"
)

// Load reads, defaults and validates the site file at path.
func Load(path string) (*Config, error) {
	if path == "" {
		return nil, errors.New("no site config: pass --config, set PROVINCE_CONFIG, or run `province init`, which writes the file read by default")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("site config: %w", err)
	}
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		if keys := proxmoxKeys(b); len(keys) > 0 {
			return nil, fmt.Errorf("site config %s: %s are Proxmox settings: Proxmox hosts and guest move/prune moved to proxmox-transport, which takes its own config; province manages Incus hosts only, so remove them here: %w",
				path, strings.Join(keys, ", "), err)
		}
		return nil, fmt.Errorf("site config %s: %w", path, err)
	}
	if err := c.applyDefaults(); err != nil {
		return nil, err
	}
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("site config %s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) applyDefaults() error {
	var err error
	if c.StateDir, err = expandHome(c.StateDir); err != nil {
		return err
	}
	for i, k := range c.SSHPublicKeys {
		if c.SSHPublicKeys[i], err = expandHome(k); err != nil {
			return err
		}
	}
	if c.User == "" {
		u, err := currentUser()
		if err != nil {
			return fmt.Errorf("site config: no user set and the OS user is unknown: %w", err)
		}
		c.User, c.userFromOS = u.Username, true
	}
	if c.GuestLocales == nil {
		c.GuestLocales = []string{"en_US.UTF-8"}
	}
	if c.Tailscale.Tun == "" {
		c.Tailscale.Tun = TunUserspace
	}
	if c.Defaults.CPU == 0 {
		c.Defaults.CPU = 2
	}
	if c.Defaults.RAM == 0 {
		c.Defaults.RAM = 2048
	}
	if c.Defaults.Disk == 0 {
		c.Defaults.Disk = 16
	}
	for i := range c.Hosts {
		h := &c.Hosts[i]
		if h.Backend == "" {
			h.Backend = BackendIncus
		}
		if h.Backend == BackendIncus {
			if h.Image == "" {
				h.Image = DefaultIncusImage
			}
			if h.StoragePool == "" {
				h.StoragePool = DefaultIncusPool
			}
		}
		if h.Backend == BackendVirtax && h.Image == "" {
			h.Image = DefaultVirtaxImage
		}
	}
	return nil
}

// expandHome replaces a leading "~" or "~/" with the user's home directory.
func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("expand %s: %w", p, err)
	}
	return filepath.Join(home, strings.TrimPrefix(p, "~")), nil
}

// HostByName returns the host called name.
func (c *Config) HostByName(name string) (Host, error) {
	for _, h := range c.Hosts {
		if h.Name == name {
			return h, nil
		}
	}
	names := make([]string, len(c.Hosts))
	for i, h := range c.Hosts {
		names[i] = h.Name
	}
	return Host{}, fmt.Errorf("unknown host %q (configured: %s)", name, strings.Join(names, ", "))
}

// DefaultHost returns defaults.host, or the only host when there is one.
func (c *Config) DefaultHost() (Host, error) {
	if c.Defaults.Host != "" {
		return c.HostByName(c.Defaults.Host)
	}
	if len(c.Hosts) == 1 {
		return c.Hosts[0], nil
	}
	return Host{}, errors.New("several hosts configured and no defaults.host: pass --host")
}

// UserFromOS says user: was not set in the site config, so User is the
// OS user that ran province.
func (c *Config) UserFromOS() bool { return c.userFromOS }

// RecipeName picks the recipe for an env: the flag, else the recorded one,
// else defaults.recipe. "none" anywhere first in that order means no recipe
// and returns "".
func (c *Config) RecipeName(flag, recorded string) string {
	for _, n := range []string{flag, recorded, c.Defaults.Recipe} {
		if n == RecipeNone {
			return ""
		}
		if n != "" {
			return n
		}
	}
	return ""
}

// ResolveRecipe returns recipe name with its includes merged in: includes
// first, in order, then the recipe itself. Packages and run commands
// accumulate (a package once), tools and dotfiles from later recipes win.
func (c *Config) ResolveRecipe(name string) (Recipe, error) {
	var out Recipe
	seenPkg := map[string]bool{}
	done := map[string]bool{}
	var walk func(n string, stack []string) error
	walk = func(n string, stack []string) error {
		if slices.Contains(stack, n) {
			return fmt.Errorf("recipe %s includes itself (%s)", n, strings.Join(append(stack, n), " -> "))
		}
		r, ok := c.Recipes[n]
		if !ok {
			if len(stack) == 0 && len(c.Recipes) == 0 {
				return fmt.Errorf("unknown recipe %q: the site config has no recipes", n)
			}
			if len(stack) == 0 {
				return fmt.Errorf("unknown recipe %q (configured: %s)", n, strings.Join(c.recipeNames(), ", "))
			}
			return fmt.Errorf("recipe %s includes unknown recipe %q", stack[len(stack)-1], n)
		}
		if done[n] {
			return nil
		}
		for _, inc := range r.Include {
			if err := walk(inc, append(stack, n)); err != nil {
				return err
			}
		}
		done[n] = true
		for _, p := range r.Packages {
			if !seenPkg[p] {
				seenPkg[p] = true
				out.Packages = append(out.Packages, p)
			}
		}
		for t, v := range r.Tools {
			if out.Tools == nil {
				out.Tools = map[string]string{}
			}
			out.Tools[t] = v
		}
		if r.Dotfiles != "" {
			out.Dotfiles = r.Dotfiles
		}
		out.Run = append(out.Run, r.Run...)
		return nil
	}
	if err := walk(name, nil); err != nil {
		return Recipe{}, err
	}
	return out, nil
}

func (c *Config) recipeNames() []string {
	names := make([]string, 0, len(c.Recipes))
	for n := range c.Recipes {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Settings that only Proxmox hosts used, before Proxmox support moved to
// proxmox-transport.
var (
	proxmoxTopKeys      = []string{"vmid_start"}
	proxmoxDefaultsKeys = []string{"storage", "bridge", "template"}
	proxmoxHostKeys     = []string{"node", "endpoint", "insecure", "ssh", "sudo", "dump_dir", "token_env"}
)

// proxmoxKeys lists the Proxmox-only settings in site file b, for an error
// that says where they went rather than only that they are unknown. A file
// that does not parse as a mapping has none.
func proxmoxKeys(b []byte) []string {
	var raw struct {
		Top      map[string]any   `yaml:",inline"`
		Defaults map[string]any   `yaml:"defaults"`
		Hosts    []map[string]any `yaml:"hosts"`
	}
	if yaml.Unmarshal(b, &raw) != nil {
		return nil
	}
	var keys []string
	for _, k := range proxmoxTopKeys {
		if _, ok := raw.Top[k]; ok {
			keys = append(keys, k)
		}
	}
	for _, k := range proxmoxDefaultsKeys {
		if _, ok := raw.Defaults[k]; ok {
			keys = append(keys, "defaults."+k)
		}
	}
	for i, h := range raw.Hosts {
		if b, _ := h["backend"].(string); b == "proxmox" {
			keys = append(keys, fmt.Sprintf("hosts[%d].backend: proxmox", i))
		}
		for _, k := range proxmoxHostKeys {
			if _, ok := h[k]; ok {
				keys = append(keys, fmt.Sprintf("hosts[%d].%s", i, k))
			}
		}
	}
	return keys
}

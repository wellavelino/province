// Package bake builds the image a host with bake: auto creates an env's VM
// from: the host's image plus a recipe's packages and tools, as
// scripts/incus-bake-image.sh --recipe bakes it. It renders the same
// phases from the same embedded scripts, so a guest from either image
// looks the same.
//
// NO SECRETS IN AN IMAGE. Every env created from it gets a copy of
// everything the bake wrote. The phases carry only the recipe's packages,
// tools and the site's user name; never an auth key, a token or tailnet
// state, and the seal refuses a builder that is on the tailnet.
package bake

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/sshx"
)

const (
	// Prefix starts the alias of every image province bakes by itself;
	// image prune touches nothing else.
	Prefix = "province/auto/"
	// DiskGiB is the baked image's disk: an env from it needs at least
	// this much --disk, and its guest grows into a larger one at boot.
	DiskGiB = 4
	// hashLen is how many hex digits of the hash the alias carries.
	hashLen = 12
	// DefaultAgentTimeout bounds the wait for the builder's agent.
	DefaultAgentTimeout = 2 * time.Minute
	hookdir             = "/run/province-bake"
	// version changes when what the hash covers changes meaning, or how
	// the image is published, not when a script changes: the scripts are
	// hashed themselves. 2: published uncompressed. 3: boots on one
	// vCPU and env create checks every vCPU is online. 4: kernel tun on
	// VMs, ed25519-only host keygen, GRUB timeout 0, boot timers disabled.
	version = "province-auto-bake/4"
)

// Spec is what goes into one auto-baked image.
type Spec struct {
	Base    string        // the host's image:, as configured
	Remote  string        // the host's remote, for a Base without one
	Recipe  string        // the recipe's name (in the alias, not the hash)
	User    string        // the site's user, who owns the tools
	Content config.Recipe // the recipe, includes merged
	Locales []string      // guest_locales
	Docker  bool          // Docker installed, disabled
}

// Phase is one `bash -s` the builder runs.
type Phase struct {
	Name   string
	Script []byte
}

const mainline = `main "$@" </dev/null`

// bootCPUs is the boot-cpus phase: the image boots on CPU 0 alone and
// brings its other vCPUs online once the incus agent is up.
//
//go:embed boot-cpus.sh
var bootCPUs []byte

// Phases renders what the builder runs, in order: install (bootstrap's
// install functions, no key, no user, no join), recipe (its packages and
// tools only, for a bare user), boot-cpus and seal.
func (s Spec) Phases() ([]Phase, error) {
	boot := strings.TrimRight(string(bootstrap.Script()), "\n")
	if !strings.HasSuffix(boot, "\n"+mainline) {
		return nil, errors.New("bake: bootstrap.sh no longer ends with its main line")
	}
	var in bytes.Buffer
	in.WriteString("# province bake: install\n")
	in.WriteString(strings.TrimSuffix(boot, mainline) + "\n")
	in.WriteString("# province bake steps\n")
	in.WriteString("P_TUN=device\n")
	fmt.Fprintf(&in, "P_LOCALES=%s\n", sshx.Quote(strings.Join(s.Locales, "\n")))
	in.WriteString("bake() {\nwait_network\ninstall_base\nsetup_locales\ninstall_tailscale\n")
	if s.Docker {
		in.WriteString("docker_package\nsystemctl disable --now docker.service docker.socket containerd.service\n")
	}
	in.WriteString("}\nbake </dev/null\n")

	vars, err := bootstrap.RecipeAssignments(bootstrap.BakeParams(s.User, s.Content))
	if err != nil {
		return nil, err
	}
	var rc bytes.Buffer
	rc.WriteString("# province bake: recipe\n")
	rc.Write(vars)
	rc.WriteString(`id -u "$P_USER" >/dev/null 2>&1 || /usr/sbin/useradd -m -s /bin/bash "$P_USER" </dev/null || exit 1` + "\n")
	rc.Write(bootstrap.RecipeScript())

	return []Phase{{"install", in.Bytes()}, {"recipe", rc.Bytes()}, {"boot-cpus", bytes.Clone(bootCPUs)}, {"seal", []byte(sealPayload)}}, nil
}

// sealPayload is the script's seal phase: clones get their own machine-id,
// SSH host keys (made at first boot, before ssh starts, by a oneshot unit)
// and Tailscale node, and the image no stale apt lists.
const sealPayload = `# province bake: seal
set -euo pipefail
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
log() { printf 'province-bake: %s\n' "$*" >&2; }
seal() {
if tailscale ip -4 >/dev/null 2>&1; then
  log "the builder is on the tailnet: refusing to seal the image"
  exit 1
fi
log "sealing the image"
systemctl stop tailscaled
rm -rf /var/lib/tailscale/*
rm -rf ` + hookdir + `
apt-get clean
rm -rf /var/lib/apt/lists/*
rm -f /etc/ssh/ssh_host_*
cat >/etc/systemd/system/province-ssh-hostkeys.service <<'UNIT'
[Unit]
Description=Generate this machine's SSH host keys before ssh starts
ConditionPathExists=!/etc/ssh/ssh_host_ed25519_key
Before=ssh.service sshd@.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/ssh-keygen -t ed25519 -f /etc/ssh/ssh_host_ed25519_key -N ""

[Install]
WantedBy=ssh.service ssh.socket
UNIT
systemctl enable province-ssh-hostkeys.service
systemctl disable --now systemd-networkd-wait-online.service apt-daily.timer apt-daily-upgrade.timer man-db.timer e2scrub_all.timer >/dev/null 2>&1 || true
: >/etc/machine-id
rm -f /var/lib/dbus/machine-id
journalctl --rotate >/dev/null 2>&1 || true
journalctl --vacuum-time=1s >/dev/null 2>&1 || true
fstrim -a >/dev/null 2>&1 || true
sync
df -h / >&2
}
seal </dev/null
`

// Hash is the image's identity: a sha256 over the base image, the disk
// size and every byte the builder runs, so a change to the recipe's
// packages or tools, the user, the locales, Docker or the bake's own
// scripts makes a new image, and nothing else does.
func (s Spec) Hash() (string, error) {
	ph, err := s.Phases()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	field := func(b []byte) { fmt.Fprintf(h, "%d:", len(b)); h.Write(b) }
	field([]byte(version))
	field([]byte(s.Base))
	field([]byte(strconv.Itoa(DiskGiB)))
	for _, p := range ph {
		field([]byte(p.Name))
		field(p.Script)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Alias is the image's alias: Prefix, the recipe's name and the start of
// its hash.
func (s Spec) Alias() (string, error) {
	h, err := s.Hash()
	if err != nil {
		return "", err
	}
	return Prefix + s.Recipe + "-" + h[:hashLen], nil
}

var aliasRE = regexp.MustCompile(`^` + regexp.QuoteMeta(Prefix) + `([a-z][a-z0-9_-]*)-([0-9a-f]{` + strconv.Itoa(hashLen) + `})$`)

// ParseAlias splits an auto alias into its recipe and short hash; ok is
// false for any other alias.
func ParseAlias(alias string) (recipe, hash string, ok bool) {
	m := aliasRE.FindStringSubmatch(alias)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// LaunchRef is image as `incus launch` takes it: with no remote of its
// own, it is on the host's.
func LaunchRef(remote, image string) string {
	if strings.Contains(image, ":") {
		return image
	}
	return remote + ":" + image
}

// HasAlias reports whether one of images has alias.
func HasAlias(images []incus.Image, alias string) bool {
	for _, img := range images {
		for _, a := range img.Aliases {
			if a == alias {
				return true
			}
		}
	}
	return false
}

// Removal is one stale auto alias image prune removes: with DeleteImage
// the image itself, else only the alias (the image has others).
type Removal struct {
	Alias       string
	Fingerprint string
	DeleteImage bool
}

// Stale lists the auto aliases in images that are not in current, the
// aliases a create would use now: a renamed recipe's old alias is stale
// though its hash is the same. An image goes only when all its aliases
// are stale auto ones.
func Stale(images []incus.Image, current map[string]bool) []Removal {
	var out []Removal
	for _, img := range images {
		var stale []string
		for _, a := range img.Aliases {
			if _, _, ok := ParseAlias(a); ok && !current[a] {
				stale = append(stale, a)
			}
		}
		for _, a := range stale {
			out = append(out, Removal{Alias: a, Fingerprint: img.Fingerprint, DeleteImage: len(stale) == len(img.Aliases)})
		}
	}
	return out
}

// Client is what a bake needs of the host.
type Client interface {
	incus.ImageStore
	Exec(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, argv ...string) error
	Ping(ctx context.Context, name string) error
}

// Builder bakes images on one host.
type Builder struct {
	C            Client
	Logf         func(format string, a ...any)
	Now          func() time.Time
	Sleep        func(ctx context.Context, d time.Duration) error
	AgentTimeout time.Duration // default DefaultAgentTimeout
	// Name is the builder VM's name; empty picks province-bake-<random>.
	Name string
	// Pool and Network are the host's storage_pool and network: the
	// builder's root disk and NIC, as an env's guest gets them. Not in
	// the image's hash: they do not change what the image holds.
	Pool, Network string
}

// Build launches a builder VM from s.Base, runs s's phases in it, then
// publishes it as alias and deletes it. A failed phase publishes nothing.
// The builder is deleted whatever happens, even after ctx ended.
func (b Builder) Build(ctx context.Context, s Spec, alias string) (err error) {
	phases, err := s.Phases()
	if err != nil {
		return err
	}
	name := b.Name
	if name == "" {
		r := make([]byte, 4)
		_, _ = rand.Read(r)
		name = "province-bake-" + hex.EncodeToString(r)
	}
	base := LaunchRef(s.Remote, s.Base)
	b.Logf("bake: launching builder VM %s from %s", name, base)
	launched := false
	defer func() {
		// The command's context may be gone; the builder must not stay.
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		// A launch that failed may have left an instance, or none to delete.
		if derr := b.C.DeleteInstance(dctx, name); derr != nil && launched {
			err = errors.Join(err, fmt.Errorf("delete builder %s (delete it with `incus delete --force %s:%s`): %w", name, s.Remote, name, derr))
		}
	}()
	if err := b.C.LaunchVM(ctx, base, name, DiskGiB, b.Pool, b.Network); err != nil {
		return fmt.Errorf("bake: launch builder: %w", err)
	}
	launched = true
	if err := b.waitAgent(ctx, name); err != nil {
		return err
	}
	for _, p := range phases {
		b.Logf("bake: %s", p.Name)
		if err := b.C.Exec(ctx, name, bytes.NewReader(p.Script), nil, "bash", "-s"); err != nil {
			return fmt.Errorf("bake: %s phase failed in builder %s: %w", p.Name, name, err)
		}
	}
	if err := b.C.Stop(ctx, name); err != nil {
		return fmt.Errorf("bake: stop builder: %w", err)
	}
	b.Logf("bake: publishing %s", alias)
	if err := b.C.Publish(ctx, name, alias); err != nil {
		return fmt.Errorf("bake: publish %s: %w", alias, err)
	}
	return nil
}

// waitAgent pings the builder until its agent answers.
func (b Builder) waitAgent(ctx context.Context, name string) error {
	timeout := b.AgentTimeout
	if timeout <= 0 {
		timeout = DefaultAgentTimeout
	}
	deadline := b.Now().Add(timeout)
	for {
		err := b.C.Ping(ctx, name)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !b.Now().Before(deadline) {
			return fmt.Errorf("bake: the builder's agent did not answer within %s: %w", timeout, err)
		}
		if err := b.Sleep(ctx, time.Second); err != nil {
			return err
		}
	}
}

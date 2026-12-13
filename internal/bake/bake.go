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
	"os"
	"path/filepath"
	"regexp"
	"slices"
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
	// 5: container auto-bake, configurable disk size, base image fingerprint.
	version = "province-auto-bake/5"
)

// Spec is what goes into one baked image.
type Spec struct {
	Base            string        // the host's image:, as configured
	BaseFingerprint string        // resolved fingerprint of Base when known (for freshness)
	Remote          string        // the host's remote, for a Base without one
	Kind            string        // "" or "vm" (default) | "lxc"
	Recipe          string        // the recipe's name (in the alias, not the hash)
	User            string        // the site's user, who owns the tools
	Content         config.Recipe // the recipe, includes merged
	Locales         []string      // guest_locales
	Docker          bool          // Docker installed, disabled
	DiskGiB         int           // builder root disk size in GiB (0 -> DiskGiB)
	Tun             string        // container tailscale tun mode (VMs always use device)
	ScriptPath      string        // optional host hook script path (for manual bake)
	Inputs          []string      // optional host input files pushed to /run/province-bake
}

// IsVM reports whether s builds a VM image (true) or container image (false).
func (s Spec) IsVM() bool { return s.Kind != "lxc" }

// EffectiveDiskGiB returns the root disk size in GiB used for the builder.
func (s Spec) EffectiveDiskGiB() int {
	if s.DiskGiB > 0 {
		return s.DiskGiB
	}
	return DiskGiB
}

// EffectiveTun returns the tailscale.tun mode baked into the image.
func (s Spec) EffectiveTun() string {
	if s.IsVM() {
		return config.TunDevice
	}
	if s.Tun != "" {
		return s.Tun
	}
	return config.TunUserspace
}

func (s Spec) hasRecipePhase() bool {
	return s.Recipe != "" || len(s.Content.Packages) > 0 || len(s.Content.Tools) > 0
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
// install functions, no key, no user, no join), recipe (when a recipe or
// packages/tools are set), script (when ScriptPath is set), boot-cpus
// (VMs only), and seal.
func (s Spec) Phases() ([]Phase, error) {
	boot := strings.TrimRight(string(bootstrap.Script()), "\n")
	if !strings.HasSuffix(boot, "\n"+mainline) {
		return nil, errors.New("bake: bootstrap.sh no longer ends with its main line")
	}
	var in bytes.Buffer
	in.WriteString("# province bake: install\n")
	in.WriteString(strings.TrimSuffix(boot, mainline) + "\n")
	in.WriteString("# province bake steps\n")
	fmt.Fprintf(&in, "P_TUN=%s\n", sshx.Quote(s.EffectiveTun()))
	fmt.Fprintf(&in, "P_LOCALES=%s\n", sshx.Quote(strings.Join(s.Locales, "\n")))
	in.WriteString("bake() {\nwait_network\ninstall_base\nsetup_locales\ninstall_tailscale\n")
	if s.Docker {
		in.WriteString("docker_package\nsystemctl disable --now docker.service docker.socket containerd.service\n")
	}
	in.WriteString("}\nbake </dev/null\n")

	phases := []Phase{{Name: "install", Script: in.Bytes()}}
	if s.hasRecipePhase() {
		vars, err := bootstrap.RecipeAssignments(bootstrap.BakeParams(s.User, s.Content))
		if err != nil {
			return nil, err
		}
		var rc bytes.Buffer
		rc.WriteString("# province bake: recipe\n")
		rc.Write(vars)
		rc.WriteString(`id -u "$P_USER" >/dev/null 2>&1 || /usr/sbin/useradd -m -s /bin/bash "$P_USER" </dev/null || exit 1` + "\n")
		rc.Write(bootstrap.RecipeScript())
		phases = append(phases, Phase{Name: "recipe", Script: rc.Bytes()})
	}
	if s.ScriptPath != "" {
		var sc bytes.Buffer
		sc.WriteString("# province bake: script\nset -euo pipefail\ncd " + hookdir + "\n")
		if s.User != "" {
			fmt.Fprintf(&sc, "export P_USER=%s\n", sshx.Quote(s.User))
		}
		sc.WriteString("bash " + hookdir + "/script </dev/null\n")
		phases = append(phases, Phase{Name: "script", Script: sc.Bytes()})
	}
	if s.IsVM() {
		phases = append(phases, Phase{Name: "boot-cpus", Script: bytes.Clone(bootCPUs)})
	}
	phases = append(phases, Phase{Name: "seal", Script: []byte(sealPayload)})
	return phases, nil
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

// Hash is the image's identity: a sha256 over the kind, base image (and
// its fingerprint when known), the disk size and every byte the builder
// runs, so a change to the recipe's packages or tools, the base image,
// the user, the locales, Docker or the bake's own scripts makes a new
// image, and nothing else does.
func (s Spec) Hash() (string, error) {
	ph, err := s.Phases()
	if err != nil {
		return "", err
	}
	h := sha256.New()
	field := func(b []byte) { fmt.Fprintf(h, "%d:", len(b)); h.Write(b) }
	kind := "vm"
	if !s.IsVM() {
		kind = "lxc"
	}
	field([]byte(version))
	field([]byte(kind))
	field([]byte(s.Base))
	field([]byte(s.BaseFingerprint))
	field([]byte(strconv.Itoa(s.EffectiveDiskGiB())))
	for _, p := range ph {
		field([]byte(p.Name))
		field(p.Script)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ResolveBaseFingerprint returns the fingerprint of base in images when it
// is known locally: a local alias match (no ":" in base) or Incus's newest
// cached image matching remote:alias and the target type (VM vs container).
// Returns "" when the base image is not cached locally yet.
func ResolveBaseFingerprint(images []incus.Image, base string, vm bool) string {
	wantType := incus.TypeContainer
	if vm {
		wantType = incus.TypeVM
	}
	typeMatches := func(t string) bool { return t == "" || t == wantType }
	if !strings.Contains(base, ":") {
		for _, img := range images {
			if typeMatches(img.Type) && slices.Contains(img.Aliases, base) {
				return img.Fingerprint
			}
		}
		return ""
	}
	_, alias, _ := strings.Cut(base, ":")
	var best *incus.Image
	for i := range images {
		img := &images[i]
		if !img.Cached || img.UpdateSourceAlias != alias || !typeMatches(img.Type) {
			continue
		}
		if best == nil || img.CreatedAt.After(best.CreatedAt) {
			best = img
		}
	}
	if best != nil {
		return best.Fingerprint
	}
	return ""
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
	// Name is the builder instance's name; empty picks province-bake-<random>.
	Name string
	// Pool and Network are the host's storage_pool and network: the
	// builder's root disk and NIC, as an env's guest gets them. Not in
	// the image's hash: they do not change what the image holds.
	Pool, Network string
	// CPU and RAMMiB size the builder instance (defaults: 2 vCPU, 2048 MiB).
	CPU, RAMMiB int
	// Reuse allows Publish to atomically replace an existing alias.
	Reuse bool
}

type hookFile struct {
	src  string
	dest string // filename inside hookdir
}

func validateHookFiles(scriptPath string, inputs []string) ([]hookFile, error) {
	if scriptPath == "" {
		if len(inputs) > 0 {
			return nil, errors.New("bake: --input requires --script")
		}
		return nil, nil
	}
	check := func(p, label string) error {
		fi, err := os.Stat(p)
		if err != nil {
			return fmt.Errorf("bake: %s %s: %w", label, p, err)
		}
		if !fi.Mode().IsRegular() {
			return fmt.Errorf("bake: %s %s is not a regular file", label, p)
		}
		return nil
	}
	if err := check(scriptPath, "--script"); err != nil {
		return nil, err
	}
	files := []hookFile{{src: scriptPath, dest: "script"}}
	seen := map[string]bool{"script": true}
	for _, in := range inputs {
		if err := check(in, "--input"); err != nil {
			return nil, err
		}
		base := filepath.Base(in)
		if base == "." || base == ".." || base == "/" {
			return nil, fmt.Errorf("bake: invalid --input filename %q", in)
		}
		if seen[base] {
			return nil, fmt.Errorf("bake: duplicate hook filename %q (cannot reuse \"script\" or repeat an input basename)", base)
		}
		seen[base] = true
		files = append(files, hookFile{src: in, dest: base})
	}
	return files, nil
}

// Build launches a builder VM or container from s.Base, runs s's phases in
// it, then publishes it as alias and deletes it. A failed phase publishes
// nothing. The builder is deleted whatever happens, even after ctx ended.
func (b Builder) Build(ctx context.Context, s Spec, alias string) (err error) {
	hooks, err := validateHookFiles(s.ScriptPath, s.Inputs)
	if err != nil {
		return err
	}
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
	noun := "VM"
	if !s.IsVM() {
		noun = "container"
	}
	b.Logf("bake: launching builder %s %s from %s", noun, name, base)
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
	opts := incus.BuilderOpts{
		Image:   base,
		Name:    name,
		VM:      s.IsVM(),
		CPU:     b.CPU,
		RAMMiB:  b.RAMMiB,
		DiskGiB: s.EffectiveDiskGiB(),
		Pool:    b.Pool,
		Network: b.Network,
	}
	if err := b.C.LaunchBuilder(ctx, opts); err != nil {
		return fmt.Errorf("bake: launch builder: %w", err)
	}
	launched = true
	if err := b.waitAgent(ctx, name); err != nil {
		return err
	}
	for _, p := range phases {
		if p.Name == "script" {
			if err := b.copyHookFiles(ctx, name, hooks); err != nil {
				return err
			}
		}
		b.Logf("bake: %s", p.Name)
		if err := b.C.Exec(ctx, name, bytes.NewReader(p.Script), nil, "bash", "-s"); err != nil {
			return fmt.Errorf("bake: %s phase failed in builder %s: %w", p.Name, name, err)
		}
	}
	if err := b.C.Stop(ctx, name); err != nil {
		return fmt.Errorf("bake: stop builder: %w", err)
	}
	b.Logf("bake: publishing %s", alias)
	if err := b.C.Publish(ctx, name, alias, b.Reuse); err != nil {
		return fmt.Errorf("bake: publish %s: %w", alias, err)
	}
	return nil
}

func (b Builder) copyHookFiles(ctx context.Context, name string, hooks []hookFile) error {
	for _, h := range hooks {
		data, err := os.ReadFile(h.src)
		if err != nil {
			return fmt.Errorf("bake: read hook file %s: %w", h.src, err)
		}
		cmd := "umask 077 && mkdir -p " + hookdir + " && chmod 700 " + hookdir + " && cat > " + hookdir + "/" + sshx.Quote(h.dest)
		if err := b.C.Exec(ctx, name, bytes.NewReader(data), nil, "sh", "-c", cmd); err != nil {
			return fmt.Errorf("bake: copy %s into builder %s: %w", h.dest, name, err)
		}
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

package env

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/tfgen"
	"github.com/wellavelino/province/internal/tofu"
)

// CreateOpts are the env create flags. Zero sizes fall back to the
// environment's recorded sizes, then to the site defaults.
type CreateOpts struct {
	Name string
	Host string
	// Kind is the guest kind, KindLXC or KindVM (Incus hosts only); empty
	// keeps the recorded one, else lxc.
	Kind   string
	CPU    int
	RAM    int
	Disk   int
	Docker bool
	Expose int // port published through Tailscale Funnel; 0 keeps the recorded one
	// Recipe to apply after bootstrap; empty keeps the recorded one, else
	// defaults.recipe; "none" applies none.
	Recipe string
	Apply  bool
	// TTL > 0 records a time to live, counted from when --apply has made
	// the env ready (see lifetime);
	// Protect marks the env protected. Neither clears what is recorded.
	TTL     time.Duration
	Protect bool
	// Yes confirms publishing a port through Tailscale Funnel: --expose,
	// or with Apply a port an earlier plan recorded.
	Yes bool
}

// CreateResult is the outcome of env create.
type CreateResult struct {
	Name        string   `json:"name"`
	Host        string   `json:"host"`
	Status      Status   `json:"status"`
	Backend     string   `json:"backend"`
	Kind        string   `json:"kind"`
	VMID        int      `json:"vmid,omitempty"`
	Instance    string   `json:"instance,omitempty"`
	Recipe      *Recipe  `json:"recipe,omitempty"`
	TailscaleIP string   `json:"tailscale_ip,omitempty"`
	ExposePort  int      `json:"expose_port,omitempty"`
	PublicURL   string   `json:"public_url,omitempty"`
	SSH         string   `json:"ssh,omitempty"`
	Changes     bool     `json:"changes"`
	Plan        string   `json:"plan,omitempty"`
	Dir         string   `json:"state_dir"`
	Warnings    []string `json:"warnings"`
	// Image is the auto-baked image the env is created from (bake: auto).
	Image *ImageResult `json:"image,omitempty"`
	// Timings is how long each phase that ran took, in milliseconds:
	// tofu_init, tofu_plan (plan only), tofu_apply, prepare (VM agent
	// wait on Incus; keyctl/tun and reboot on Proxmox), bake (bake: auto:
	// finding or baking the image), bootstrap, funnel,
	// recipe; total is the whole command, preflight and record writes
	// included.
	Timings map[string]int64 `json:"timings_ms"`
	// Docker, TTL and Protected are the env's recorded choices; ExpiresAt,
	// set once --apply has started the ttl's clock, is when `env gc --yes`
	// may destroy it.
	Docker    bool      `json:"docker"`
	TTL       string    `json:"ttl,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	Protected bool      `json:"protected"`
}

// createPhases and destroyPhases are the orders timings are logged in.
var (
	createPhases  = []string{"bake", "tofu_init", "tofu_plan", "tofu_apply", "prepare", "bootstrap", "funnel", "recipe", "total"}
	destroyPhases = []string{"logout", "revoke", "stop", "tofu_init", "tofu_destroy", "total"}
)

// timed runs fn and records how long it took as phase in t.
func (m *Manager) timed(t map[string]int64, phase string, fn func() error) error {
	start := m.Now()
	err := fn()
	t[phase] = m.Now().Sub(start).Milliseconds()
	return err
}

// logTimings logs the phases in t on one line after label, in the order
// given.
func (m *Manager) logTimings(label string, t map[string]int64, order []string) {
	var parts []string
	for _, p := range order {
		if ms, ok := t[p]; ok {
			parts = append(parts, fmt.Sprintf("%s %s", p, time.Duration(ms)*time.Millisecond))
		}
	}
	if len(parts) > 0 {
		m.logf("%s: %s", label, strings.Join(parts, ", "))
	}
}

func pick(vals ...int) int {
	for _, v := range vals {
		if v != 0 {
			return v
		}
	}
	return 0
}

// Create plans an environment, or with Apply creates and bootstraps it.
// When the env is bootstrapped but its port could not be published or its
// recipe failed, it returns both the result and the error.
func (m *Manager) Create(ctx context.Context, o CreateOpts) (*CreateResult, error) {
	start := m.Now()
	if err := config.ValidName(o.Name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	if o.CPU < 0 || o.RAM < 0 || o.Disk < 0 {
		return nil, errs.Refusedf("--cpu, --ram and --disk must be positive")
	}
	if o.TTL < 0 {
		return nil, errs.Refusedf("--ttl must be positive")
	}
	if o.Expose != 0 {
		if err := validPort(o.Expose); err != nil {
			return nil, err
		}
		if !o.Yes {
			return nil, errs.Refusedf("env create %s --expose %d publishes port %d to the public internet (Tailscale Funnel): pass --yes", o.Name, o.Expose, o.Expose)
		}
	}
	unlock, err := m.lock(o.Name, true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, host, recipe, err := m.resolve(o)
	if err != nil {
		return nil, err
	}
	if v := host.AuthKeyVar(); o.Apply && m.Secrets.AuthKeyFor(v) == "" {
		return nil, errs.Refusedf("%s is not set: --apply needs a Tailscale auth key for the new guest on host %s (its auth_key_env)", v, host.Name)
	}
	b := m.backendFor(host)
	dir := m.dir(o.Name)
	tf, p, keys, err := m.writePlan(ctx, b, md, host, dir)
	if err != nil {
		return nil, err
	}
	// Logged on failure too; the result shares the map, so it has total.
	timings := map[string]int64{}
	defer func() {
		timings["total"] = m.Now().Sub(start).Milliseconds()
		m.logTimings("timings", timings, createPhases)
	}()
	res := &CreateResult{Timings: timings, Name: o.Name, Host: host.Name, Backend: host.BackendName(), Kind: md.Kind, Dir: dir, VMID: p.VMID, Recipe: recipe,
		ExposePort: md.ExposePort, Warnings: append([]string{}, p.Warnings...)}

	if res.Image, err = m.imageStatus(ctx, host, md, recipe, o.Apply, timings); err != nil {
		return nil, err
	}
	if err := m.timed(timings, "tofu_init", func() error { return tf.Init(ctx, dir) }); err != nil {
		return nil, err
	}
	if !o.Apply {
		var text string
		var changes bool
		err := m.timed(timings, "tofu_plan", func() (err error) {
			text, changes, err = tf.Plan(ctx, dir)
			return err
		})
		if err != nil {
			return nil, err
		}
		res.Status, res.Changes, res.Plan = md.Status, changes, text
		res.options(md)
		return res, nil
	}

	ip, devCh, err := m.applyAndBootstrap(ctx, tf, b, host, md, keys, o.Name, dir, res)
	if err != nil {
		return nil, err
	}
	perr := m.postBootstrap(ctx, b, host, md, recipe, o.Name, dir, ip, timings)
	if devCh != nil {
		dl := <-devCh
		if dl.warn != "" {
			m.logf("warning: %s", dl.warn)
			res.Warnings = append(res.Warnings, dl.warn)
		}
		if dl.id != "" {
			md.TailscaleDeviceID = dl.id
			if werr := m.writeMetadata(dir, md); werr != nil {
				perr = errors.Join(perr, werr)
			}
		}
	}
	res.Status, res.VMID, res.Instance, res.TailscaleIP, res.PublicURL, res.Changes = md.Status, md.VMID, md.Instance, ip, md.PublicURL, true
	res.SSH = m.sshHintFor(md)
	res.options(md)
	// A failed publish or recipe leaves a bootstrapped, usable env: the
	// result comes with the error.
	return res, perr
}

// options copies env md's docker, ttl, expiry and protection to res.
func (res *CreateResult) options(md *Metadata) {
	res.Docker, res.TTL, res.ExpiresAt, res.Protected = md.Docker, md.TTL, md.ExpiresAt, md.Protected
}

// resolve merges the flags o with env o.Name's record, if any, and the
// site defaults into the record create works on, with its host and
// recipe. It refuses what the record or the host does not allow. Nothing
// is written.
func (m *Manager) resolve(o CreateOpts) (*Metadata, config.Host, *Recipe, error) {
	md, err := readMetadata(m.dir(o.Name))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		md = nil
	case err != nil:
		return nil, config.Host{}, nil, err
	case o.Apply && md.TofuOutOfSync:
		// The recorded guest moved but tofu still tracks the old one.
		return nil, config.Host{}, nil, md.refuseOutOfSync("tofu apply")
	case md.Status == StatusBootstrapped:
		return nil, config.Host{}, nil, errs.Refusedf("env %s already exists on %s (%s); destroy it first", o.Name, md.Host, md.guestLabel())
	}
	if o.Apply && md != nil && md.ExposePort != 0 && !o.Yes {
		return nil, config.Host{}, nil, errs.Refusedf("env %s has port %d recorded for publishing; --apply publishes it to the public internet (Tailscale Funnel): pass --yes, or run `province env destroy %s --yes` and plan again without --expose", o.Name, md.ExposePort, o.Name)
	}

	host, err := m.createHost(o, md)
	if err != nil {
		return nil, config.Host{}, nil, err
	}
	if md != nil && md.backend() != host.BackendName() {
		return nil, config.Host{}, nil, errs.Refusedf("env %s was planned on %s as a %s guest, but host %s is now configured with backend %s; destroy it first",
			o.Name, md.Host, md.backend(), host.Name, host.BackendName())
	}
	kind, err := m.createKind(o, md, host)
	if err != nil {
		return nil, config.Host{}, nil, err
	}
	recorded := ""
	if md != nil {
		recorded = md.Recipe
	}
	recipe, err := m.recipe(o.Recipe, recorded)
	if err != nil {
		return nil, config.Host{}, nil, err
	}
	if md == nil {
		md = &Metadata{Name: o.Name, Status: StatusPlanned, CreatedAt: m.Now().UTC()}
	}
	md.Backend, md.Kind = host.BackendName(), kind
	if o.Recipe != "" {
		md.Recipe = o.Recipe
	} else if md.Recipe == "" && recipe != nil {
		md.Recipe = recipe.Name
	}
	md.Host, md.Node = host.Name, host.Node
	md.CPU = pick(o.CPU, md.CPU, m.Cfg.Defaults.CPU)
	md.RAM = pick(o.RAM, md.RAM, m.Cfg.Defaults.RAM)
	md.Disk = pick(o.Disk, md.Disk, m.Cfg.Defaults.Disk)
	md.Docker = o.Docker || md.Docker
	md.ExposePort = pick(o.Expose, md.ExposePort)
	md.Tun = m.Cfg.Tailscale.Tun
	if md.vm() {
		// VMs have their own kernel and native /dev/net/tun; no host
		// passthrough is needed and kernel TUN is faster than userspace.
		md.Tun = config.TunDevice
	}
	if md.Status == StatusPlanned {
		md.Tag = m.Cfg.TagFor(host)
		md.FreePageReporting = host.FreePageReporting
	}
	if err := m.untrustedRules(&o, md, host); err != nil {
		return nil, config.Host{}, nil, err
	}
	if md.Status == StatusPlanned {
		// Fixed once the guest exists: a new image would replace it.
		// While planned it follows the recipe: a planned env was never
		// bootstrapped (StatusApplied is written before bootstrap), so a
		// guest left by a failed apply has no user, tailnet node or data,
		// and replacing it, as a --cpu or --ram change would, loses nothing.
		if md.Image, err = m.autoImage(host, md, recipe); err != nil {
			return nil, config.Host{}, nil, err
		}
	}
	md.lifetime(o, m.Now())
	md.Isolated = host.Isolated
	md.Untrusted = host.Untrusted
	return md, host, recipe, nil
}

// writePlan runs the read-only preflight (credentials, keys, the recorded
// guest, the host's plan), then writes the env's tofu config and record.
// It returns what the later phases need: tofu for the host, the plan and
// the public keys.
func (m *Manager) writePlan(ctx context.Context, b backend, md *Metadata, host config.Host, dir string) (tofu.Tofu, planned, []string, error) {
	if err := b.check(); err != nil {
		return nil, planned{}, nil, err
	}
	tf, err := m.Tofu(host)
	if err != nil {
		return nil, planned{}, nil, err
	}
	keys, err := m.readKeys()
	if err != nil {
		return nil, planned{}, nil, err
	}
	if md.created() && md.Status != StatusPlanned {
		// tofu apply and the bootstrap act on the recorded guest.
		if _, err := verify(ctx, b, md); err != nil {
			return nil, planned{}, nil, err
		}
	}
	p, err := b.plan(ctx, md)
	if err != nil {
		return nil, planned{}, nil, err
	}
	for _, s := range p.Warnings {
		m.logf("warning: %s", s)
	}

	if err := mkdirAll(dir); err != nil {
		return nil, planned{}, nil, err
	}
	if err := m.writeMainTF(dir, md, host, p, keys); err != nil {
		return nil, planned{}, nil, err
	}
	if err := writeFileAtomic(filepath.Join(dir, ".gitignore"), []byte(".terraform/\n")); err != nil {
		return nil, planned{}, nil, err
	}
	if err := m.writeMetadata(dir, md); err != nil {
		return nil, planned{}, nil, err
	}
	return tf, p, keys, nil
}

type deviceLookup struct {
	id   string
	warn string
}

// applyAndBootstrap runs tofu apply, records the guest it made, then
// bootstraps it and starts the tailnet device lookup concurrently so it
// overlaps with postBootstrap (recipe/funnel).
func (m *Manager) applyAndBootstrap(ctx context.Context, tf tofu.Tofu, b backend, host config.Host, md *Metadata, keys []string, name, dir string, res *CreateResult) (string, <-chan deviceLookup, error) {
	timings := res.Timings
	// A planned env's guest comes from this apply (or one that failed
	// before it was recorded): province never bootstrapped it, so it has
	// not joined the tailnet.
	fresh := md.Status == StatusPlanned
	m.logf("applying %s on %s", name, host.Name)
	if err := m.timed(timings, "tofu_apply", func() error { return tf.Apply(ctx, dir) }); err != nil {
		return "", nil, fmt.Errorf("%w; fix the cause and re-run `province env create %s --apply`", err, name)
	}
	outputs := func() (map[string]json.RawMessage, error) { return tf.Output(ctx, dir) }
	if err := b.adopt(outputs, md); err != nil {
		return "", nil, err
	}
	md.Status, md.TailscaleIP, md.TailscaleDNS, md.TailscaleDeviceID = StatusApplied, "", "", ""
	if err := m.writeMetadata(dir, md); err != nil {
		return "", nil, err
	}

	ip, dns, err := m.bootstrap(ctx, host, md, keys, fresh, timings)
	if err != nil {
		md.Status = StatusBootstrapFailed
		if werr := m.writeMetadata(dir, md); werr != nil {
			err = errors.Join(err, werr)
		}
		return "", nil, fmt.Errorf("bootstrap of %s (%s on %s) failed: %w; the %s and %s are kept: fix the cause and re-run `province env create %s --apply`",
			name, md.guestLabel(), host.Name, err, md.guestNoun(), dir, name)
	}
	md.Status, md.TailscaleIP, md.PublicURL = StatusBootstrapped, ip, ""
	if dns != "" && ownTSNetName(dns, md.Name) == nil {
		md.TailscaleDNS = dns
	}
	if md.clockSet {
		// The ttl counts from now, when the env is ready.
		md.startClock(m.Now())
	}
	var devCh chan deviceLookup
	if m.Tailnet != nil {
		devCh = make(chan deviceLookup, 1)
		devName, devIP, devTag := md.Name, md.TailscaleIP, m.tagOf(md)
		go func() {
			id, warn := m.lookupDevice(ctx, devName, devIP, devTag)
			devCh <- deviceLookup{id: id, warn: warn}
		}()
	}
	if err := m.writeMetadata(dir, md); err != nil {
		if devCh != nil {
			<-devCh
		}
		return "", nil, err
	}
	return ip, devCh, nil
}

// postBootstrap publishes the env's recorded port, if any, then applies
// its recipe, if any. A failure here leaves a bootstrapped, recorded env;
// the error names the command that retries the step.
func (m *Manager) postBootstrap(ctx context.Context, b backend, host config.Host, md *Metadata, recipe *Recipe, name, dir, ip string, timings map[string]int64) error {
	g, err := b.guest(md)
	if err != nil {
		return err
	}
	if md.ExposePort != 0 {
		// The env is bootstrapped and recorded as such; a Funnel failure
		// only leaves it unpublished. `tailscale funnel --bg` is idempotent.
		m.logf("publishing %s port %d through Tailscale Funnel", name, md.ExposePort)
		var url string
		err := m.timed(timings, "funnel", func() (err error) {
			url, err = m.funnelOn(ctx, g, md, md.ExposePort)
			return err
		})
		if err != nil {
			// The guest exists, so this is a failure after changes, whatever
			// the cause; env expose is the retry.
			return &errs.Error{Kind: errs.Failed, Err: fmt.Errorf("created %s (%s on %s, tailnet IP %s) but did not publish port %d (retry with `province env expose %s --port %d --yes`): %w",
				name, md.guestLabel(), host.Name, ip, md.ExposePort, name, md.ExposePort, err)}
		}
		md.PublicURL = url
		if err := m.writeMetadata(dir, md); err != nil {
			return err
		}
	}
	if recipe != nil {
		if err := m.timed(timings, "recipe", func() error { return m.applyRecipe(ctx, g, md, recipe) }); err != nil {
			// The env is bootstrapped and usable; env provision is the retry.
			return &errs.Error{Kind: errs.Failed, Err: fmt.Errorf("created %s (%s on %s, tailnet IP %s) but %w",
				name, md.guestLabel(), host.Name, ip, err)}
		}
	}
	return nil
}

// lookupDevice looks the env's node up in the Tailscale API (name, tag and
// the address bootstrap reported must agree) and returns its ID or a warning.
func (m *Manager) lookupDevice(ctx context.Context, name, ip, tag string) (string, string) {
	if m.Tailnet == nil {
		return "", ""
	}
	id, err := m.Tailnet.FindDevice(ctx, name, ip, tag)
	switch {
	case err != nil:
		return "", fmt.Sprintf("tailnet device ID of %s not recorded: %v; destroy will delete its node only if the device named %s holds %s", name, err, name, ip)
	case id == "":
		return "", fmt.Sprintf("no tailnet device named %s with tag %s holds %s, so its ID is not recorded; destroy will delete its node only if one does then", name, tag, ip)
	}
	return id, ""
}

// createKind picks env o.Name's guest kind: --kind, else the recorded
// one, else lxc. A VM needs an Incus host and kernel tun in the guest.
func (m *Manager) createKind(o CreateOpts, md *Metadata, h config.Host) (string, error) {
	kind := o.Kind
	if h.Untrusted && kind == KindLXC {
		return "", errs.Refusedf("untrusted host %s creates VMs only: drop --kind lxc", h.Name)
	}
	switch {
	case md != nil && kind != "" && kind != md.kind():
		return "", errs.Refusedf("env %s was planned as a %s guest, not %s; destroy it first to change its kind", o.Name, md.kind(), kind)
	case md != nil && kind == "":
		kind = md.kind()
	case kind == "" && h.Untrusted:
		kind = KindVM
	case kind == "":
		kind = KindLXC
	}
	if h.Untrusted && kind != KindVM {
		return "", errs.Refusedf("untrusted host %s creates VMs only, and env %s would be a container (--kind lxc): drop --kind, or destroy the env and plan it again", h.Name, o.Name)
	}
	switch kind {
	case KindLXC:
	case KindVM:
		if !h.IsIncus() {
			return "", errs.Refusedf("--kind vm works on Incus hosts only; %s is a Proxmox host, where a VM needs a cloud-init template with qemu-guest-agent (planned): use --kind lxc there, or an Incus host", h.Name)
		}
	default:
		return "", CheckKind(kind)
	}
	return kind, nil
}

// CheckKind refuses a --kind other than lxc, vm or empty (the default).
func CheckKind(kind string) error {
	switch kind {
	case "", KindLXC, KindVM:
		return nil
	}
	return errs.Refusedf("--kind must be lxc or vm, got %q", kind)
}

func (m *Manager) createHost(o CreateOpts, md *Metadata) (config.Host, error) {
	name := o.Host
	if md != nil {
		if name != "" && name != md.Host {
			return config.Host{}, errs.Refusedf("env %s is recorded on host %s, not %s", o.Name, md.Host, name)
		}
		name = md.Host
	}
	var h config.Host
	var err error
	if name != "" {
		h, err = m.Cfg.HostByName(name)
	} else {
		h, err = m.Cfg.DefaultHost()
	}
	if err != nil {
		return config.Host{}, &errs.Error{Kind: errs.Refused, Err: err}
	}
	return h, nil
}

// readKeys returns the public key lines of every configured key file.
// Every non-blank, non-comment line must be a public key line; an error
// names the file and line but never quotes it (it may be a private key).
func (m *Manager) readKeys() ([]string, error) {
	var keys []string
	for _, p := range m.Cfg.SSHPublicKeys {
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, errs.Preflightf("ssh public key: %v", err)
		}
		for n, line := range strings.Split(string(b), "\n") {
			if line = strings.TrimSpace(line); line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if err := config.CheckPublicKey(line); err != nil {
				return nil, errs.Preflightf("ssh public key %s line %d: %v", p, n+1, err)
			}
			keys = append(keys, line)
		}
	}
	if len(keys) == 0 {
		return nil, errs.Preflightf("ssh_public_keys files hold no key")
	}
	return keys, nil
}

// bootstrap applies what tofu could not set, then runs the bootstrap
// script in the guest. The auth key travels only on the script's stdin,
// and only to a guest that has not joined the tailnet yet: a re-run on a
// joined guest (one whose bootstrap failed after `tailscale up`) sends
// none. A fresh guest, never bootstrapped, is not probed.
func (m *Manager) bootstrap(ctx context.Context, h config.Host, md *Metadata, keys []string, fresh bool, timings map[string]int64) (string, string, error) {
	b := m.backendFor(h)
	if err := m.timed(timings, "prepare", func() error { return b.prepare(ctx, md) }); err != nil {
		return "", "", err
	}
	start := m.Now()
	defer func() { timings["bootstrap"] = m.Now().Sub(start).Milliseconds() }()
	g, err := b.guest(md)
	if err != nil {
		return "", "", err
	}
	// No address (no tailscale yet, not logged in) or a failed exec, which
	// the bootstrap itself will then report, means not joined: send the key.
	var probe strings.Builder
	joined := !fresh && g.Exec(ctx, nil, &probe, bootstrap.ProbeArgv()...) == nil && bootstrap.Joined(probe.String())
	authKey := m.Secrets.AuthKeyFor(h.AuthKeyVar())
	if joined {
		m.logf("%s is already on the tailnet; not sending the auth key again", md.Name)
		authKey = ""
	}
	payload, err := bootstrap.Payload(bootstrap.Params{
		User: m.Cfg.User, Keys: keys, Hostname: md.Name, Tag: m.tagOf(md),
		Tun: md.Tun, Docker: md.Docker, VM: md.vm(), TSSSH: m.Cfg.Tailscale.SSHEnabled(), Locales: m.Cfg.GuestLocales,
		AuthKey: authKey, Joined: joined,
	})
	if err != nil {
		return "", "", err
	}
	more := ""
	if md.Docker {
		more = "; Docker adds a few minutes"
	}
	m.logf("bootstrapping %s (%s); on a stock image this installs packages and takes a minute or more%s", md.Name, md.guestRef(h), more)
	var out bytes.Buffer
	if err := g.Exec(ctx, bytes.NewReader(payload), &out, "bash", "-s"); err != nil {
		return "", "", err
	}
	ip, err := bootstrap.ParseResult(out.String())
	if err != nil {
		return "", "", err
	}
	dns := bootstrap.ParseDNS(out.String())
	if c, ok := b.(cpuChecker); ok {
		if err := c.checkCPUs(ctx, g, md); err != nil {
			return "", "", err
		}
	}
	return ip, dns, nil
}

// DefaultAgentTimeout is how long create waits, by default, for a new VM's
// guest agent; agentPoll is the pause between tries.
const (
	DefaultAgentTimeout = 2 * time.Minute
	agentPoll           = 250 * time.Millisecond
)

// waitAgent runs `true` in g until it succeeds: a VM's agent, which every
// exec goes through, answers some seconds after the VM boots. It gives up
// m.AgentTimeout after it started, exec time included, with the last exec
// error; each exec gets only the time left.
func (m *Manager) waitAgent(ctx context.Context, g guest, md *Metadata, h config.Host) error {
	timeout := m.AgentTimeout
	if timeout <= 0 {
		timeout = DefaultAgentTimeout
	}
	// An Incus guest probes quietly: a booting VM fails many tries, and
	// each would print the same error.
	probe := func(ctx context.Context) error { return g.Exec(ctx, nil, nil, "true") }
	if p, ok := g.(agentPinger); ok {
		probe = p.ping
	}
	deadline := m.Now().Add(timeout)
	m.logf("waiting for the guest agent in %s (%s)", md.Name, md.guestRef(h))
	// No exec starts at or after the deadline, and each one may run only
	// for the time left, so the wait ends within timeout.
	last := ""
	for {
		execCtx, cancel := context.WithTimeout(ctx, deadline.Sub(m.Now()))
		err := probe(execCtx)
		cancel()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The probe is quiet, so say why once, and again when it changes
		// (a VM that stopped, a certificate the remote refuses).
		why := errs.GuestOutput(err)
		if why == "" {
			why = err.Error()
		}
		if why != last {
			m.logf("the guest agent in %s does not answer yet: %s", md.Name, why)
			last = why
		}
		left := deadline.Sub(m.Now())
		if left > 0 {
			if err := m.sleep(ctx, min(agentPoll, left)); err != nil {
				return err
			}
			left = deadline.Sub(m.Now())
		}
		if left <= 0 {
			return fmt.Errorf("the guest agent in VM %s did not answer within %s (is it running? see `incus info %s:%s`): %w", md.Name, timeout, h.Remote, md.Name, err)
		}
	}
}

// agentPinger is a guest with a quiet agent probe (incusGuest).
type agentPinger interface{ ping(context.Context) error }

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// writeMainTF renders the env's tofu config for host from what plan
// decided and, if the directory has none yet, its provider lock file: with
// it, tofu init takes the provider from the plugin cache without asking
// the registry, and checks it against the pinned hashes. An existing lock
// file is tofu's (it may have added another platform's hashes) and stays.
func (m *Manager) writeMainTF(dir string, md *Metadata, host config.Host, p planned, keys []string) error {
	b := m.backendFor(host)
	mainTF, err := b.mainTF(md, keys, p)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(dir, "main.tf.json"), mainTF); err != nil {
		return err
	}
	lock := filepath.Join(dir, tfgen.LockFile)
	if _, err := os.Lstat(lock); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return writeFileAtomic(lock, b.lockFile())
}

// untrustedRules enforces an untrusted host's rules on env md, as merged
// from the flags o and its record, before anything is written: isolated
// on Incus, never published, never protected at create, and a TTL no
// longer than the host's max_ttl, which is also the default.
func (m *Manager) untrustedRules(o *CreateOpts, md *Metadata, h config.Host) error {
	if !h.Untrusted {
		return nil
	}
	refuse := func(format string, a ...any) error {
		return errs.Refusedf("untrusted host %s: "+format, append([]any{h.Name}, a...)...)
	}
	switch {
	case !h.IsIncus() || !h.Isolated:
		return refuse("needs an Incus host with isolated: true")
	case md.ExposePort != 0:
		return refuse("env %s would publish port %d to the internet (Tailscale Funnel), which untrusted envs never do: plan it without --expose (destroy it first if the port is recorded)", md.Name, md.ExposePort)
	case o.Protect || md.Protected:
		return refuse("env %s would be protected, which keeps it past its TTL; untrusted envs are disposable (run `province env protect %s --off`, or plan without --protect)", md.Name, md.Name)
	case m.tagOf(md) != m.Cfg.TagFor(h):
		return refuse("env %s is recorded with tailnet tag %s, not the host's %s: destroy it and plan it again", md.Name, m.tagOf(md), m.Cfg.TagFor(h))
	case !md.ExpiresAt.IsZero() && o.TTL != 0:
		return refuse("env %s's ttl is already counting until %s; it cannot be renewed: create a new env instead", md.Name, md.ExpiresAt.Format(time.RFC3339))
	}
	limit := h.TTLCap()
	ttl := o.TTL
	if ttl == 0 && md.TTL != "" {
		ttl, _ = time.ParseDuration(md.TTL)
	}
	switch {
	case ttl > limit && !md.ExpiresAt.IsZero():
		return refuse("env %s's ttl %s is longer than its max_ttl %s and already counting: destroy it and plan it again", md.Name, ttl, limit)
	case ttl > limit:
		return refuse("ttl %s is longer than its max_ttl %s: pass a shorter --ttl", ttl, limit)
	case ttl == 0:
		o.TTL = limit
	}
	return nil
}

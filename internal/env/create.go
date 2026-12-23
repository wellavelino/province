package env

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/bake"
	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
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
	// bake (bake: auto: finding or baking the image), provision (creating
	// the Incus ACL and instance), prepare (VM agent wait), bootstrap,
	// funnel, recipe; total is the whole command, preflight and record
	// writes included.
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
	createPhases  = []string{"bake", "provision", "prepare", "bootstrap", "funnel", "recipe", "total"}
	destroyPhases = []string{"logout", "revoke", "stop", "delete", "total"}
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
	if o.Apply {
		unlock, err := m.lock(o.Name, true)
		if err != nil {
			return nil, err
		}
		defer unlock()
	}
	md, host, recipe, err := m.resolve(o)
	if err != nil {
		return nil, err
	}
	if v := host.AuthKeyVar(); o.Apply && m.Secrets.AuthKeyFor(v) == "" {
		return nil, errs.Refusedf("%s is not set: --apply needs a Tailscale auth key for the new guest on host %s (its auth_key_env)", v, host.Name)
	}
	b := m.backendFor(host)
	dir := m.dir(o.Name)
	var (
		autoSpec bake.Spec
		autoImgs []incus.Image
	)
	if md.Status == StatusPlanned && host.AutoBake() && recipe != nil {
		autoSpec, autoImgs, err = m.resolveAutoImage(ctx, host, md, recipe)
		if err != nil {
			return nil, err
		}
	}
	p, keys, liveStatus, err := m.preflight(ctx, b, md)
	if err != nil {
		return nil, err
	}
	// Logged on failure too; the result shares the map, so it has total.
	timings := map[string]int64{}
	defer func() {
		timings["total"] = m.Now().Sub(start).Milliseconds()
		m.logTimings("timings", timings, createPhases)
	}()
	res := &CreateResult{Timings: timings, Name: o.Name, Host: host.Name, Backend: host.BackendName(), Kind: md.Kind, Dir: dir, Recipe: recipe,
		ExposePort: md.ExposePort, Warnings: append([]string{}, p.Warnings...)}

	if res.Image, err = m.imageStatus(ctx, host, md, recipe, autoSpec, autoImgs, o.Apply, timings); err != nil {
		return nil, err
	}
	if !o.Apply {
		res.Status = md.Status
		res.Changes = true
		res.Plan = formatPlan(md, host, recipe, res.Image)
		res.options(md)
		return res, nil
	}

	ip, devCh, err := m.applyAndBootstrap(ctx, b, host, md, p, keys, liveStatus, o.Name, dir, res)
	if err != nil {
		return nil, err
	}
	perr := m.postBootstrap(ctx, b, host, md, recipe, o.Name, dir, ip, timings)
	perr = errors.Join(perr, m.recordDevice(devCh, dir, md, res))
	res.Status, res.Instance, res.TailscaleIP, res.PublicURL, res.Changes = md.Status, md.Instance, ip, md.PublicURL, true
	res.SSH = m.sshHintFor(md)
	res.options(md)
	// A failed publish or recipe leaves a bootstrapped, usable env: the
	// result comes with the error.
	return res, perr
}

// recordDevice records the tailnet device that the lookup started by
// applyAndBootstrap finds, if it started one.
func (m *Manager) recordDevice(devCh <-chan deviceLookup, dir string, md *Metadata, res *CreateResult) error {
	if devCh == nil {
		return nil
	}
	dl := <-devCh
	if dl.warn != "" {
		m.logf("warning: %s", dl.warn)
		res.Warnings = append(res.Warnings, dl.warn)
	}
	if dl.id == "" {
		return nil
	}
	md.TailscaleDeviceID = dl.id
	return m.writeMetadata(dir, md)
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
	md.Host = host.Name
	md.CPU = pick(o.CPU, md.CPU, m.Cfg.Defaults.CPU)
	md.RAM = pick(o.RAM, md.RAM, m.Cfg.Defaults.RAM)
	md.Disk = pick(o.Disk, md.Disk, m.Cfg.Defaults.Disk)
	md.Docker = o.Docker || md.Docker
	md.ExposePort = pick(o.Expose, md.ExposePort)
	if host.IsVirtax() {
		switch {
		case md.Docker:
			return nil, config.Host{}, nil, errs.Refusedf("host %s is a virtax host, where --docker is not supported yet", host.Name)
		case md.ExposePort != 0:
			return nil, config.Host{}, nil, errs.Refusedf("host %s is a virtax host, where --expose is not supported yet", host.Name)
		}
	}
	md.Tun = m.Cfg.Tailscale.Tun
	if md.vm() && host.IsIncus() {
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
		if err := m.autoImageCheck(host, md, recipe); err != nil {
			return nil, config.Host{}, nil, err
		}
	}
	md.lifetime(o, m.Now())
	md.Isolated = host.Isolated
	md.Untrusted = host.Untrusted
	return md, host, recipe, nil
}

// preflight runs read-only checks (client wiring, SSH public keys, existing
// guest ownership if already created, and host capacity/ACL support).
// Nothing is written to state_dir.
func (m *Manager) preflight(ctx context.Context, b backend, md *Metadata) (planned, []string, string, error) {
	if err := b.check(); err != nil {
		return planned{}, nil, LiveMissing, err
	}
	keys, err := m.readKeys()
	if err != nil {
		return planned{}, nil, LiveMissing, err
	}
	liveStatus := LiveMissing
	if md.created() && md.Status != StatusPlanned {
		// Re-run after applied / bootstrap_failed: verify the existing guest is ours.
		liveStatus, err = verify(ctx, b, md)
		if err != nil {
			return planned{}, nil, LiveMissing, err
		}
	}
	p, err := b.plan(ctx, md)
	if err != nil {
		return planned{}, nil, LiveMissing, err
	}
	for _, s := range p.Warnings {
		m.logf("warning: %s", s)
	}
	return p, keys, liveStatus, nil
}

// formatPlan renders a human-readable summary of what env create --apply
// would create without mutating state_dir or the Incus host.
func formatPlan(md *Metadata, host config.Host, recipe *Recipe, img *ImageResult) string {
	var b strings.Builder
	image := host.Image
	if md.Image != "" {
		image = md.Image
	}
	where, pool := "remote "+host.Remote, " (pool "+host.StoragePool+")"
	if host.IsVirtax() {
		where, pool = "virtax", ""
	}
	fmt.Fprintf(&b, "Create %s %s on %s (%s", md.guestNoun(), md.Name, host.Name, where)
	if host.Project != "" && host.Project != "default" {
		fmt.Fprintf(&b, ", project %s", host.Project)
	}
	b.WriteString(")\n")
	fmt.Fprintf(&b, "  image:   %s", image)
	if img != nil {
		fmt.Fprintf(&b, " (%s)", img.Action)
	}
	b.WriteByte('\n')
	fmt.Fprintf(&b, "  size:    %d vCPU, %d MiB RAM, %d GiB disk%s\n", md.CPU, md.RAM, md.Disk, pool)
	if host.Network != "" {
		fmt.Fprintf(&b, "  network: %s", host.Network)
		if md.Isolated {
			fmt.Fprintf(&b, " (isolated, ACL %s)", incus.ACLName(md.Name))
		}
		b.WriteByte('\n')
	}
	if md.Docker {
		b.WriteString("  docker:  enabled\n")
	}
	if md.ExposePort != 0 {
		fmt.Fprintf(&b, "  expose:  port %d (Tailscale Funnel)\n", md.ExposePort)
	}
	if recipe != nil {
		fmt.Fprintf(&b, "  recipe:  %s\n", recipe.Name)
	}
	if md.TTL != "" {
		fmt.Fprintf(&b, "  ttl:     %s\n", md.TTL)
	}
	if md.Protected {
		b.WriteString("  protect: true\n")
	}
	if md.Untrusted {
		fmt.Fprintf(&b, "  trust:   untrusted (tag %s)\n", md.Tag)
	}
	return b.String()
}

type deviceLookup struct {
	id   string
	warn string
}

// applyAndBootstrap provisions the guest directly on Incus, records its
// state in province.json, then bootstraps it and starts the tailnet device
// lookup concurrently so it overlaps with postBootstrap (recipe/funnel).
func (m *Manager) applyAndBootstrap(ctx context.Context, b backend, host config.Host, md *Metadata, p planned, keys []string, liveStatus, name, dir string, res *CreateResult) (string, <-chan deviceLookup, error) {
	timings := res.Timings
	// A fresh env's guest comes from this provision: province never
	// bootstrapped it, so it has not joined the tailnet.
	fresh := md.Status == StatusPlanned
	retry := "province env create " + name + " --apply"
	if f, ok := b.(forkBackend); ok {
		retry = "province env fork " + f.from.Name + " " + name
	}
	m.logf("provisioning %s on %s", name, host.Name)
	if err := m.timed(timings, "provision", func() error { return b.provision(ctx, md, p, liveStatus) }); err != nil {
		return "", nil, fmt.Errorf("%w; fix the cause and re-run `%s`", err, retry)
	}
	if err := mkdirAll(dir); err != nil {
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
	if h.IsVirtax() {
		if kind == KindLXC {
			return "", errs.Refusedf("virtax host %s creates VMs only: drop --kind lxc", h.Name)
		}
		return KindVM, nil
	}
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
	case KindLXC, KindVM:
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

// bootstrap waits for the guest agent if needed, then runs the bootstrap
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
		Tun: md.Tun, Docker: md.Docker, VM: md.vm(), Virtax: h.IsVirtax(), TSSSH: m.Cfg.Tailscale.SSHEnabled(), Locales: m.Cfg.GuestLocales,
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
// guest agent; agentPoll is the pause between tries. Why the agent does not
// answer is logged only after agentQuiet.
const (
	DefaultAgentTimeout = 2 * time.Minute
	agentPoll           = 250 * time.Millisecond
	virtaxPoll          = 50 * time.Millisecond // a copy answers sooner
	agentQuiet          = 5 * time.Second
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
	poll := agentPoll
	if h.IsVirtax() {
		poll = virtaxPoll
	}
	start := m.Now()
	deadline := start.Add(timeout)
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
		// (a VM that stopped, a certificate the remote refuses). In the first
		// seconds a VM is just booting.
		why := errs.GuestOutput(err)
		if why == "" {
			why = err.Error()
		}
		if why != last && m.Now().Sub(start) >= agentQuiet {
			m.logf("the guest agent in %s does not answer yet: %s", md.Name, why)
			last = why
		}
		left := deadline.Sub(m.Now())
		if left > 0 {
			if err := m.sleep(ctx, min(poll, left)); err != nil {
				return err
			}
			left = deadline.Sub(m.Now())
		}
		if left <= 0 {
			see := fmt.Sprintf("incus info %s:%s", h.Remote, md.Name)
			if h.IsVirtax() {
				see = "vx machine get " + md.Instance
			}
			return fmt.Errorf("the guest agent in VM %s did not answer within %s (is it running? see `%s`): %w", md.Name, timeout, see, err)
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

package env

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
)

// backend is everything the env lifecycle does differently per host
// platform. The lifecycle itself (create, list, show, destroy, expose,
// provision) is written once against it; this file is the only place in
// package env that knows which platforms exist.
type backend interface {
	// check fails when the host's credential or client is missing. No I/O.
	check() error
	// plan checks, read-only, that the host can take env md, and picks
	// what a new guest needs before provisioning.
	plan(ctx context.Context, md *Metadata) (planned, error)
	// provision creates (or ensures) the env's network ACL and guest, and
	// records md.Instance. liveStatus is the guest's verified live status
	// (LiveMissing for a fresh env).
	provision(ctx context.Context, md *Metadata, p planned, liveStatus string) error
	// destroy removes the env's guest and any network ACL it owns.
	destroy(ctx context.Context, md *Metadata) error
	// prepare waits for the guest to accept exec before bootstrap runs.
	prepare(ctx context.Context, md *Metadata) error
	// guest returns the env's guest for exec.
	guest(md *Metadata) (guest, error)
	// halt returns how to stop env md's running guest at once before
	// deleting it, or nil if delete alone is as fast.
	halt(md *Metadata) func(context.Context) error
	// lookup lists the host's guests, with one call, and returns how to
	// find a created env's guest in that listing.
	lookup(ctx context.Context) (func(md *Metadata) found, error)
}

// found is what one listing shows at env md's recorded address (its
// instance name).
type found struct {
	Present  bool   // a guest is there
	SameType bool   // it is of the env's kind (container or VM)
	Status   string // its status (running, stopped, ...)
	Err      error  // set when it is not the env's guest
}

// live is what a host reports for one env's guest. Err is set (and Status
// is LiveUnknown) when the guest there is not the env's.
type live struct {
	Status string
	Err    error
}

// verify checks, read-only, that the guest at env md's recorded address
// is the env's own, and returns its live status: LiveMissing when nothing
// is there; another guest there is a Preflight error naming it.
func verify(ctx context.Context, b backend, md *Metadata) (string, error) {
	find, err := b.lookup(ctx)
	if err != nil {
		return "", &errs.Error{Kind: errs.Preflight, Err: err}
	}
	switch f := find(md); {
	case !f.Present:
		return LiveMissing, nil
	case f.Err != nil:
		return "", f.Err
	default:
		return f.Status, nil
	}
}

// statuses is the live status of several created envs on b's host, in
// order, with one listing call. A guest of another kind counts as missing.
func statuses(ctx context.Context, b backend, mds []*Metadata) ([]live, error) {
	find, err := b.lookup(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]live, len(mds))
	for i, md := range mds {
		switch f := find(md); {
		case !f.Present, !f.SameType: // the env's guest is gone
			out[i] = live{Status: LiveMissing}
		case f.Err != nil:
			out[i] = live{Status: LiveUnknown, Err: f.Err}
		default:
			out[i] = live{Status: f.Status}
		}
	}
	return out, nil
}

// status is one created env's live status, or LiveMissing.
func status(ctx context.Context, b backend, md *Metadata) (live, error) {
	st, err := statuses(ctx, b, []*Metadata{md})
	if err != nil {
		return live{}, err
	}
	return st[0], nil
}

// notOurs is the error for a guest that sits where env md's guest should
// be but is not it.
func notOurs(md *Metadata, h config.Host, found, fix string) error {
	return errs.Preflightf("%s on %s is %s, not env %s's %s: province leaves it alone; %s",
		md.guestLabel(), h.Name, found, md.Name, md.guestNoun(), fix)
}

// planned is what plan decided for a guest that does not exist yet.
type planned struct {
	Warnings []string
	// Gateways: Incus, isolated envs: the network's own addresses, which
	// keep serving DNS and DHCP to the env.
	Gateways []string
	// HostAddresses: Incus, isolated envs: the host's own public/global IP
	// addresses to exclude from the egress allowlist.
	HostAddresses []string
}

// backendFor returns host h's backend (Incus).
func (m *Manager) backendFor(h config.Host) backend {
	return incusBackend{m: m, h: h}
}

// hostOf returns the configured host env md is recorded on, refusing when
// the host is gone or the env was recorded on another backend.
func (m *Manager) hostOf(md *Metadata) (config.Host, error) {
	h, err := m.Cfg.HostByName(md.Host)
	if err != nil {
		return config.Host{}, &errs.Error{Kind: errs.Refused, Err: err}
	}
	if h.BackendName() != md.backend() {
		return config.Host{}, errs.Refusedf("env %s was created on %s as a %s guest, but host %s is configured with backend %s",
			md.Name, md.Host, md.backend(), h.Name, h.BackendName())
	}
	return h, nil
}

// incusBackend is an Incus server reached through the Incus API / CLI.
type incusBackend struct {
	m *Manager
	h config.Host
}

func (b incusBackend) client() (incus.Client, error) {
	if b.m.Incus == nil {
		return nil, errors.New("incus backend is not wired")
	}
	return b.m.Incus(b.h), nil
}

func (b incusBackend) check() error {
	_, err := b.client()
	return err
}

// plan checks that the remote answers and has the pool and the network,
// for a VM that the server has QEMU, and, for an isolated host, that it
// can enforce the env's network ACL. Independent read-only queries run
// concurrently, and isolated hosts skip the redundant HasNetwork call.
func (b incusBackend) plan(ctx context.Context, md *Metadata) (planned, error) {
	c, err := b.client()
	if err != nil {
		return planned{}, err
	}
	h := b.h
	if h.Isolated {
		if n := incus.ACLName(md.Name); len(n) > 63 {
			return planned{}, errs.Preflightf("host %s is isolated, and env %s's network ACL name %s would be over the 63 characters Incus allows: use an env name of at most 54 characters", h.Name, md.Name, n)
		}
	}

	var (
		poolOK    bool
		poolErr   error
		netOK     bool
		netErr    error
		netInfo   incus.Network
		srv       incus.Server
		srvErr    error
		hostAddrs []string
		// hostAddrsErr fails an isolated plan: without the host's own
		// public addresses the ACL would let the env reach the host.
		hostAddrsErr error
		wg           sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		poolOK, poolErr = c.HasStoragePool(ctx, h.StoragePool)
	}()
	if h.Isolated {
		wg.Add(1)
		go func() {
			defer wg.Done()
			netInfo, netErr = c.Network(ctx, h.Network)
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			hostAddrs, hostAddrsErr = c.HostAddresses(ctx)
		}()
	} else if h.Network != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			netOK, netErr = c.HasNetwork(ctx, h.Network)
		}()
	}
	if md.vm() || h.Isolated {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv, srvErr = c.Server(ctx)
		}()
	}
	wg.Wait()

	if poolErr != nil {
		return planned{}, errs.Preflightf("incus remote %s (host %s) did not answer: %v; check `incus remote list` and `incus info %s:`", h.Remote, h.Name, poolErr, h.Remote)
	}
	if !poolOK {
		return planned{}, errs.Preflightf("storage pool %s not found on incus remote %s (see `incus storage list %s:`)", h.StoragePool, h.Remote, h.Remote)
	}
	if !h.Isolated && h.Network != "" {
		if netErr != nil {
			return planned{}, &errs.Error{Kind: errs.Preflight, Err: netErr}
		}
		if !netOK {
			return planned{}, errs.Preflightf("network %s not found on incus remote %s (see `incus network list %s:`)", h.Network, h.Remote, h.Remote)
		}
	}
	if !md.vm() && !h.Isolated {
		return planned{}, nil
	}
	if srvErr != nil {
		return planned{}, &errs.Error{Kind: errs.Preflight, Err: srvErr}
	}
	if md.vm() && !srv.VMs() {
		return planned{}, errs.Preflightf("host %s cannot run VMs: incus remote %s reports instance drivers %q, without qemu. "+
			"Install QEMU on the server (Ubuntu/Debian: sudo apt install qemu-system) and check that it has /dev/kvm, "+
			"then restart Incus, which looks for QEMU only when it starts (sudo systemctl restart incus); "+
			"`incus info %s:` then lists qemu under driver", h.Name, h.Remote, srv.Driver, h.Remote)
	}
	if !h.Isolated {
		return planned{}, nil
	}
	gws, err := b.checkIsolated(srv, netInfo, netErr)
	if err != nil {
		return planned{}, err
	}
	if hostAddrsErr != nil {
		return planned{}, errs.Preflightf("host %s is isolated, but province could not read incus remote %s's own addresses, which the network ACL must block: %v (see `incus query %s:/1.0/resources`)", h.Name, h.Remote, hostAddrsErr, h.Remote)
	}
	// Build the ACL now, so a deny list it cannot use stops the plan, not
	// the --apply.
	if _, err := incus.BuildIsolatedACL(md.Name, gws, hostAddrs, h.Deny); err != nil {
		return planned{}, errs.Preflightf("host %s is isolated, but env %s's network ACL cannot be built: %v; fix or remove the host's deny entries", h.Name, md.Name, err)
	}
	return planned{Gateways: gws, HostAddresses: hostAddrs}, nil
}

// checkIsolated validates server ACL support and extracts gateway addresses
// from the already-fetched network document.
func (b incusBackend) checkIsolated(s incus.Server, n incus.Network, netErr error) ([]string, error) {
	h := b.h
	if !slices.Contains(s.Extensions, incus.ExtBridgeACLDevices) {
		return nil, errs.Preflightf("host %s is isolated, but incus remote %s lacks API extension %s (network ACLs on a bridge NIC): upgrade Incus to 6.0.4 or later", h.Name, h.Remote, incus.ExtBridgeACLDevices)
	}
	if s.Firewall != "nftables" {
		return nil, errs.Preflightf("host %s is isolated, but incus remote %s uses the %q firewall driver; network ACLs on a bridge NIC need nftables (install nftables on the server and restart Incus; `incus info %s:` shows the driver)", h.Name, h.Remote, s.Firewall, h.Remote)
	}
	if h.Project != "" && h.Project != "default" && !s.NICACLsUseNetworkProject() {
		return nil, errs.Preflightf("host %s is isolated and uses project %s, but incus remote %s runs Incus %q, which looks a NIC's network ACL up in the instance's project, so the env would fail to start with \"Network ACL not found\" (lxc/incus#2918): upgrade Incus to 6.0.6 or later (6.22 or later outside the 6.0 LTS), or remove project: from host %s so its envs go in the default project", h.Name, h.Project, h.Remote, s.Version, h.Name)
	}
	if netErr != nil {
		return nil, &errs.Error{Kind: errs.Preflight, Err: netErr}
	}
	if n.Type != "bridge" || !n.Managed {
		return nil, errs.Preflightf("host %s is isolated, but network %s on incus remote %s is a %s network (managed: %v); isolation needs a managed bridge network such as incusbr0", h.Name, h.Network, h.Remote, n.Type, n.Managed)
	}
	var gws []string
	for _, k := range []string{"ipv4.address", "ipv6.address"} {
		v := n.Config[k]
		if v == "" || v == "none" {
			continue
		}
		p, err := netip.ParsePrefix(v)
		if err != nil {
			return nil, errs.Preflightf("network %s on incus remote %s has %s %q, not an address with a prefix length", h.Network, h.Remote, k, v)
		}
		gws = append(gws, p.Addr().String())
	}
	if len(gws) == 0 {
		return nil, errs.Preflightf("host %s is isolated, but network %s on incus remote %s has no ipv4.address or ipv6.address: the env would have no DHCP or DNS server it may reach", h.Name, h.Network, h.Remote)
	}
	return gws, nil
}

// provision creates the env's isolated network ACL (if any) and Incus
// instance, then starts it. On a re-run after bootstrap_failed where the
// instance is already running, it ensures the ACL and skips creation.
func (b incusBackend) provision(ctx context.Context, md *Metadata, p planned, liveStatus string) error {
	c, err := b.client()
	if err != nil {
		return err
	}
	var aclName string
	if md.Isolated {
		acl, err := incus.BuildIsolatedACL(md.Name, p.Gateways, p.HostAddresses, b.h.Deny)
		if err != nil {
			return err
		}
		if err := c.CreateACL(ctx, acl); err != nil {
			return err
		}
		aclName = acl.Name
	}
	if liveStatus != LiveMissing {
		if liveStatus != "running" {
			return fmt.Errorf("%s on %s is %s; start it or destroy and recreate the env", md.guestLabel(), b.h.Name, liveStatus)
		}
		md.Instance = md.Name
		return nil
	}
	image := b.h.Image
	if md.Image != "" {
		image = md.Image // bake: auto
	}
	spec := incus.InstanceSpec{
		Name:              md.Name,
		Image:             image,
		Pool:              b.h.StoragePool,
		Network:           b.h.Network,
		CPU:               md.CPU,
		RAM:               md.RAM,
		Disk:              md.Disk,
		VM:                md.vm(),
		Docker:            md.Docker,
		TunDevice:         !md.vm() && md.Tun == config.TunDevice,
		Isolated:          md.Isolated,
		FreePageReporting: md.FreePageReporting,
	}
	if err := c.CreateInstance(ctx, spec); err != nil {
		if aclName != "" {
			_ = c.DeleteACL(ctx, aclName)
		}
		return err
	}
	md.Instance = md.Name
	return nil
}

// destroy deletes the env's Incus instance and, if isolated, its network ACL.
func (b incusBackend) destroy(ctx context.Context, md *Metadata) error {
	c, err := b.client()
	if err != nil {
		return err
	}
	if md.created() {
		if err := c.DeleteInstance(ctx, md.Instance); err != nil {
			return err
		}
	}
	if md.Isolated {
		if err := c.DeleteACL(ctx, incus.ACLName(md.Name)); err != nil {
			return err
		}
	}
	return nil
}

// halt force-stops the instance immediately before deletion.
func (b incusBackend) halt(md *Metadata) func(context.Context) error {
	return func(ctx context.Context) error {
		c, err := b.client()
		if err != nil {
			return err
		}
		return c.ForceStop(ctx, md.Instance)
	}
}

// prepare waits for a VM's incus-agent, which `incus exec` needs and which
// comes up some seconds after boot. A container needs nothing.
func (b incusBackend) prepare(ctx context.Context, md *Metadata) error {
	if !md.vm() {
		return nil
	}
	g, err := b.guest(md)
	if err != nil {
		return err
	}
	return b.m.waitAgent(ctx, g, md, b.h)
}

// cpuChecker is a backend that checks, after the bootstrap, that the
// guest has the CPUs the env asked for.
type cpuChecker interface {
	checkCPUs(ctx context.Context, g guest, md *Metadata) error
}

// cpuOnlineTimeout bounds the wait for a VM's late vCPUs.
const cpuOnlineTimeout = 30 * time.Second

// checkCPUs waits until a VM with more than one vCPU has them all online.
// A baked image (internal/bake) boots on CPU 0 alone, which is much
// faster on a nested-KVM host, and brings the others online once the
// incus agent is up; this catches an image where that never happens.
// The bootstrap runs first, so the vCPUs are normally online already.
func (b incusBackend) checkCPUs(ctx context.Context, g guest, md *Metadata) error {
	if !md.vm() || md.CPU <= 1 {
		return nil
	}
	deadline := b.m.Now().Add(cpuOnlineTimeout)
	n := -1 // the last count, none yet
	// Each nproc may run only for the time left, so an agent that stalls
	// after the bootstrap cannot hang the create (as in waitAgent).
	timedOut := func(err error) error {
		have := "an unknown number"
		if n >= 0 {
			have = strconv.Itoa(n)
		}
		msg := fmt.Sprintf("VM %s has %s of its %d vCPUs online after %s (see `incus exec %s:%s -- cat /sys/devices/system/cpu/online`)", md.Name, have, md.CPU, cpuOnlineTimeout, b.h.Remote, md.Name)
		if err != nil {
			msg += fmt.Sprintf("; nproc: %v", err)
		}
		return errors.New(msg)
	}
	for {
		left := deadline.Sub(b.m.Now())
		if left <= 0 {
			return timedOut(nil)
		}
		execCtx, cancel := context.WithTimeout(ctx, left)
		var out strings.Builder
		err := g.Exec(execCtx, nil, &out, "nproc")
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !b.m.Now().Before(deadline) || errors.Is(err, context.DeadlineExceeded) {
				return timedOut(err)
			}
			return fmt.Errorf("count the online vCPUs of VM %s: %w", md.Name, err)
		}
		if n, err = strconv.Atoi(strings.TrimSpace(out.String())); err != nil {
			return fmt.Errorf("count the online vCPUs of VM %s: nproc printed %q", md.Name, out.String())
		}
		if n >= md.CPU {
			return nil
		}
		if !b.m.Now().Before(deadline) {
			return timedOut(nil)
		}
		if err := b.m.sleep(ctx, min(agentPoll, deadline.Sub(b.m.Now()))); err != nil {
			return err
		}
	}
}

func (b incusBackend) guest(md *Metadata) (guest, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	return incusGuest{c: c, remote: b.h.Remote, name: md.Name}, nil
}

// identify finds env md's instance in list by name. It is not the env's
// unless it is of the env's recorded kind (container or VM) and carries
// the env's name in user.province.env.
func (b incusBackend) identify(list []incus.Instance, md *Metadata) found {
	i := slices.IndexFunc(list, func(in incus.Instance) bool { return in.Name == md.Name })
	if i < 0 {
		return found{}
	}
	in := list[i]
	f := found{Present: true, SameType: in.Type == incusType(md), Status: in.Status}
	if f.SameType && in.Env == md.Name {
		return f
	}
	f.Err = notOurs(md, b.h, fmt.Sprintf("a %s with %s=%q", in.Type, incus.EnvKey, in.Env),
		fmt.Sprintf("if %s's %s is gone, remove %s by hand", md.Name, md.guestNoun(), b.m.dir(md.Name)))
	return f
}

// incusType is the Incus instance type of env md's guest.
func incusType(md *Metadata) string {
	if md.vm() {
		return incus.TypeVM
	}
	return incus.TypeContainer
}

func (b incusBackend) lookup(ctx context.Context) (func(*Metadata) found, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	list, err := c.Instances(ctx)
	if err != nil {
		return nil, err
	}
	return func(md *Metadata) found { return b.identify(list, md) }, nil
}

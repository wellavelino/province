package env

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/wellavelino/province/internal/errs"
)

// DestroyResult is the outcome of env destroy.
type DestroyResult struct {
	Name      string   `json:"name"`
	Host      string   `json:"host"`
	VMID      int      `json:"vmid,omitempty"`
	Instance  string   `json:"instance,omitempty"`
	Destroyed bool     `json:"destroyed"`
	Warnings  []string `json:"warnings"`
	// GuestOutput is the stderr a failed tailscale logout produced in the
	// guest: data, kept apart from the warning that names the failure.
	GuestOutput string `json:"guest_output,omitempty"`
	// Timings is how long each phase that ran took, in milliseconds:
	// logout (tailscale logout in a running guest), revoke (the tailnet
	// node's deletion, when one was attempted), stop (Incus: the running
	// guest's force stop), tofu_init, tofu_destroy; total is the whole
	// command, preflight included.
	Timings map[string]int64 `json:"timings_ms"`
}

// Destroy removes the environment's tailnet node (best effort), its guest
// (tofu destroy) and finally its state directory. The caller has the
// operator's confirmation (the CLI's --yes).
func (m *Manager) Destroy(ctx context.Context, name string) (*DestroyResult, error) {
	return m.destroy(ctx, name, nil)
}

// destroy is Destroy with a check. A non-nil check runs on the env's record as
// loaded, before anything is changed; its error stops the destroy.
func (m *Manager) destroy(ctx context.Context, name string, check func(*Metadata) error) (*DestroyResult, error) {
	start := m.Now()
	unlock, err := m.lock(name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, err := m.load(name)
	if err != nil {
		return nil, err
	}
	if check != nil {
		if err := check(md); err != nil {
			return nil, err
		}
	}
	if err := md.refuseProtected(); err != nil {
		return nil, err
	}
	if err := md.refuseOutOfSync("destroy"); err != nil {
		return nil, err
	}
	res := &DestroyResult{Name: name, Host: md.Host, VMID: md.VMID, Instance: md.Instance, Warnings: []string{}}
	warn := func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		res.Warnings = append(res.Warnings, msg)
		m.logf("warning: %s", msg)
	}

	h, err := m.hostOf(md)
	if err != nil {
		return nil, err
	}
	tf, err := m.Tofu(h) // before any change: the host's token must be set
	if err != nil {
		return nil, err
	}
	b := m.backendFor(h)
	hasGuest := md.Status != StatusPlanned && md.created()
	st := LiveMissing
	if hasGuest {
		// Before any change: tofu destroy and the logout act on whatever
		// guest has the env's VMID (or name), so it must be the env's own.
		if st, err = verify(ctx, b, md); err != nil {
			return nil, err
		}
	}
	// Logged on failure too; the result shares the map, so it has total.
	timings := map[string]int64{}
	res.Timings = timings
	defer func() {
		timings["total"] = m.Now().Sub(start).Milliseconds()
		m.logTimings("timings of "+name, timings, destroyPhases)
	}()
	if hasGuest {
		g, err := b.guest(md)
		if err != nil {
			return nil, err
		}
		// When TS_API_KEY and the exact TailscaleDeviceID are both known,
		// delete the device through the API directly and force-stop the
		// guest in parallel: no in-guest `tailscale logout` needed, avoiding
		// both the extra RTT and up to a 30s stall on a hung untrusted guest.
		halt := b.halt(md)
		canFastRevoke := m.Tailnet != nil && md.TailscaleDeviceID != ""
		if canFastRevoke {
			var wg sync.WaitGroup
			var revokeErr, stopErr error
			var revokeMs, stopMs int64
			wg.Add(1)
			go func() {
				defer wg.Done()
				t0 := m.Now()
				revokeErr = m.Tailnet.DeleteDevice(ctx, md.TailscaleDeviceID)
				revokeMs = m.Now().Sub(t0).Milliseconds()
			}()
			if halt != nil && st == "running" {
				wg.Add(1)
				go func() {
					defer wg.Done()
					t0 := m.Now()
					stopErr = halt(ctx)
					stopMs = m.Now().Sub(t0).Milliseconds()
				}()
			}
			wg.Wait()
			timings["revoke"] = revokeMs
			if revokeErr != nil {
				warn("tailnet node %s NOT revoked (deleting device %s: %v); delete it in the admin console", name, md.TailscaleDeviceID, revokeErr)
			}
			if halt != nil && st == "running" {
				timings["stop"] = stopMs
				if stopErr != nil {
					warn("stopping %s at once failed (tofu destroy stops it): %v", name, stopErr)
				}
			}
		} else {
			// exec fails on a stopped guest, so only log out a running one.
			switch {
			case st == LiveMissing:
				m.logf("info: %s's %s is gone from %s; skipping tailscale logout", name, md.guestNoun(), md.Host)
			case st != "running":
				m.logf("info: %s is %s; skipping tailscale logout", name, st)
			default:
				var timedOut bool
				err := m.timed(timings, "logout", func() (err error) {
					timedOut, err = m.boundedExec(ctx, g, "tailscale", "logout")
					return err
				})
				switch {
				case timedOut:
					warn("%s: guest logout timed out after %s; node will be removed through the API if TS_API_KEY is set", name, guestExecTimeout)
				case err != nil:
					warn("tailscale logout in %s failed: %v", name, err)
				}
				res.GuestOutput = errs.GuestOutput(err)
			}
			m.revokeNode(ctx, md, warn, timings)
			// Logged out and revoked, the guest verified above as the env's
			// own is stopped at once; tofu destroy then only deletes it.
			if halt != nil && st == "running" {
				if err := m.timed(timings, "stop", func() error { return halt(ctx) }); err != nil {
					warn("stopping %s at once failed (tofu destroy stops it): %v", name, err)
				}
			}
		}
	}

	// A failure from here returns no result, so its error carries the
	// logout's guest output.
	keep := func(err error) error {
		if res.GuestOutput != "" && errs.GuestOutput(err) == "" {
			return errs.WithGuestOutput(err, res.GuestOutput)
		}
		return err
	}
	dir := m.dir(name)
	if err := m.timed(timings, "tofu_init", func() error { return tf.Init(ctx, dir) }); err != nil {
		return nil, keep(fmt.Errorf("%w; %s is kept, re-run `province env destroy %s --yes`", err, dir, name))
	}
	if err := m.timed(timings, "tofu_destroy", func() error { return tf.Destroy(ctx, dir) }); err != nil {
		return nil, keep(fmt.Errorf("%w; %s is kept, re-run `province env destroy %s --yes`", err, dir, name))
	}
	if err := os.RemoveAll(dir); err != nil {
		return nil, errs.GuestGone(keep(fmt.Errorf("guest destroyed but %s could not be removed: %w", dir, err)))
	}
	res.Destroyed = true
	return res, nil
}

// revokeNode deletes env md's tailnet device: by the ID recorded at
// bootstrap, else by name and tag only if the device so named holds the
// recorded address. An env that never joined is skipped: a device of its
// name is someone else's. A delete it attempts is timed as revoke.
func (m *Manager) revokeNode(ctx context.Context, md *Metadata, warn func(string, ...any), timings map[string]int64) {
	name := md.Name
	if md.Status != StatusBootstrapped && md.TailscaleDeviceID == "" && md.TailscaleIP == "" {
		m.logf("info: %s never joined the tailnet; no tailnet node to delete", name)
		return
	}
	notRevoked := func(why string) {
		warn("tailnet node %s NOT revoked (%s); delete it in the admin console", name, why)
	}
	switch {
	case m.Tailnet == nil:
		notRevoked("TS_API_KEY is not set")
	case md.TailscaleDeviceID != "":
		if err := m.timed(timings, "revoke", func() error { return m.Tailnet.DeleteDevice(ctx, md.TailscaleDeviceID) }); err != nil {
			notRevoked(fmt.Sprintf("deleting device %s: %v", md.TailscaleDeviceID, err))
		}
	case md.TailscaleIP == "":
		notRevoked("no device ID or tailnet address recorded")
	default:
		var deleted bool
		err := m.timed(timings, "revoke", func() (err error) {
			deleted, err = m.Tailnet.DeleteDeviceByHostname(ctx, name, md.TailscaleIP, m.tagOf(md))
			return err
		})
		switch {
		case err != nil:
			notRevoked(err.Error())
		case !deleted:
			notRevoked(fmt.Sprintf("no device named %s with tag %s at %s", name, m.tagOf(md), md.TailscaleIP))
		}
	}
}

// guestExecTimeout bounds each command destroy runs inside the guest. An
// untrusted guest is adversarial: a `tailscale` that never returns must not
// hold up its own destroy, nor gc's destroy of every env after it.
const guestExecTimeout = 30 * time.Second

// errGuestExecTimeout is the cancel cause of an exec that ran out of time.
var errGuestExecTimeout = errors.New("guest exec timed out")

// boundedExec runs argv in g and cancels it once guestExecTimeout has
// passed, as m.Sleep counts it. timedOut reports that the limit, not ctx,
// ended it. Exec stays synchronous: both clients run their process with
// exec.CommandContext, which kills it on cancel and bounds the wait for
// its output (run.Local's WaitDelay), so no local process or goroutine is
// left running when this returns. What the guest (or, on Proxmox, the
// host's `pct exec`) still runs ends when tofu destroy stops the guest.
func (m *Manager) boundedExec(ctx context.Context, g guest, argv ...string) (timedOut bool, err error) {
	execCtx, cancel := context.WithCancelCause(ctx)
	timer := make(chan struct{})
	go func() {
		defer close(timer)
		if m.sleep(execCtx, guestExecTimeout) == nil {
			cancel(errGuestExecTimeout)
		}
	}()
	err = g.Exec(execCtx, nil, nil, argv...)
	cancel(nil) // ends the timer; a cause already set is kept
	<-timer
	timedOut = err != nil && ctx.Err() == nil && errors.Is(context.Cause(execCtx), errGuestExecTimeout)
	return timedOut, err
}

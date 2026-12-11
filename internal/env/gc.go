package env

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wellavelino/province/internal/errs"
)

// gcConcurrency bounds how many expired envs GC destroys concurrently.
const gcConcurrency = 4

// lifetime records create's --ttl and --protect on md. The expiry is set
// when --apply first runs (a planned env has no guest to collect), or
// again when --apply is given a new --ttl; it is rounded up to the second.
// That --apply run restarts the clock once the env is ready (startClock),
// so the bootstrap does not use up the ttl; the expiry set here covers a
// create that fails before then.
func (md *Metadata) lifetime(o CreateOpts, now time.Time) {
	if o.Protect {
		md.Protected = true
	}
	if o.TTL > 0 {
		md.TTL = o.TTL.String()
	}
	if !o.Apply || md.TTL == "" || (!md.ExpiresAt.IsZero() && o.TTL == 0) {
		return
	}
	md.clockSet = md.startClock(now)
}

// startClock sets md's expiry to its ttl from now, rounded up to the
// second, and reports whether it did (md has a valid ttl).
func (md *Metadata) startClock(now time.Time) bool {
	d, err := time.ParseDuration(md.TTL)
	if err != nil || d <= 0 {
		return false
	}
	t := now.UTC().Add(d)
	if r := t.Truncate(time.Second); !r.Equal(t) {
		t = r.Add(time.Second)
	}
	md.ExpiresAt = t
	return true
}

// expired reports whether md has an expiry and it has passed at now.
func (md *Metadata) expired(now time.Time) bool {
	return !md.ExpiresAt.IsZero() && !now.Before(md.ExpiresAt)
}

// refuseProtected refuses destroying a protected env.
func (md *Metadata) refuseProtected() error {
	if !md.Protected {
		return nil
	}
	return errs.Refusedf("env %s is protected: run `province env protect %s --off` first", md.Name, md.Name)
}

// ProtectResult is the outcome of env protect.
type ProtectResult struct {
	Name      string `json:"name"`
	Protected bool   `json:"protected"`
}

// Protect sets (on) or clears an env's protection. It touches only the
// env's record.
func (m *Manager) Protect(name string, on bool) (*ProtectResult, error) {
	unlock, err := m.lock(name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, err := m.load(name)
	if err != nil {
		return nil, err
	}
	if on && m.untrusted(md) {
		return nil, errs.Refusedf("env %s is on an untrusted host (%s): untrusted envs are disposable and cannot be protected", name, md.Host)
	}
	md.Protected = on
	if err := m.writeMetadata(m.dir(name), md); err != nil {
		return nil, err
	}
	return &ProtectResult{Name: name, Protected: on}, nil
}

// GC outcomes.
const (
	GCDestroyed = "destroyed"
	GCFailed    = "failed"
	GCSkipped   = "skipped"
)

// GCEnv is one expired env and what env gc did with it.
type GCEnv struct {
	Name        string    `json:"name"`
	Host        string    `json:"host"`
	VMID        int       `json:"vmid,omitempty"`
	Instance    string    `json:"instance,omitempty"`
	ExpiresAt   time.Time `json:"expires_at"`
	Outcome     string    `json:"outcome"`
	Reason      string    `json:"reason,omitempty"` // why it was skipped
	Error       string    `json:"error,omitempty"`
	Code        errs.Kind `json:"code,omitempty"`
	GuestOutput string    `json:"guest_output,omitempty"`
	// GuestGone: the failure came after the guest was destroyed (see
	// errs.GuestGone), so a re-run shows no more of GuestOutput.
	GuestGone bool     `json:"-"`
	Warnings  []string `json:"warnings,omitempty"`
}

// GCResult is the outcome of env gc --yes, or of a dry run with nothing to
// destroy.
type GCResult struct {
	Envs   []GCEnv `json:"envs"`
	Failed int     `json:"failed"`
}

// errGCSkip stops GC's destroy of an env that is no longer expired or is
// protected now.
var errGCSkip = errors.New("env gc: skip")

// GC destroys every expired env that is not protected, through Destroy,
// going on past failures. Without yes it refuses, naming what it would
// destroy, unless there is nothing to destroy. With failures it returns
// the result and an error.
func (m *Manager) GC(ctx context.Context, yes bool) (*GCResult, error) {
	entries, err := m.allMetadataEntries()
	if err != nil {
		return nil, err
	}
	now := m.Now()
	res := &GCResult{Envs: []GCEnv{}}
	var doomed, protected []string
	var corrupt []GCEnv
	for _, entry := range entries {
		if entry.err != nil {
			m.logf("warning: env gc: %s: %v", entry.dir, entry.err)
			corrupt = append(corrupt, GCEnv{
				Name:    entry.dir,
				Outcome: GCFailed,
				Error:   entry.err.Error(),
				Code:    errs.Failed,
			})
			continue
		}
		md := entry.md
		if !md.expired(now) {
			continue
		}
		e := GCEnv{Name: md.Name, Host: md.Host, VMID: md.VMID, Instance: md.Instance, ExpiresAt: md.ExpiresAt}
		if md.Protected {
			e.Outcome, e.Reason = GCSkipped, "protected"
			protected = append(protected, md.Name)
		} else {
			doomed = append(doomed, md.Name)
		}
		res.Envs = append(res.Envs, e)
	}
	if !yes && len(doomed) > 0 {
		msg := fmt.Sprintf("env gc destroys %d expired env(s) and their disks: %s", len(doomed), strings.Join(doomed, ", "))
		if len(protected) > 0 {
			msg += fmt.Sprintf(" (skipping protected: %s)", strings.Join(protected, ", "))
		}
		return nil, errs.Refusedf("%s: pass --yes", msg)
	}
	if !yes {
		if len(corrupt) > 0 {
			res.Envs = append(res.Envs, corrupt...)
			res.Failed = len(corrupt)
			return res, fmt.Errorf("env gc: %d env record(s) could not be read", res.Failed)
		}
		return res, nil
	}
	workers := m.GCConcurrency
	if workers <= 0 {
		workers = gcConcurrency
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var failed atomic.Int64
	for i := range res.Envs {
		if res.Envs[i].Outcome == GCSkipped {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			e := &res.Envs[i]
			m.logf("destroying expired env %s (expired %s)", e.Name, e.ExpiresAt.Format(time.RFC3339))
			// The record may have changed since it was selected: an
			// `env create --apply --ttl` renewed it, or `env protect` ran.
			var skip string
			d, err := m.destroy(ctx, e.Name, func(md *Metadata) error {
				switch {
				case !md.expired(m.Now()):
					skip = "not expired"
				case md.Protected:
					skip = "protected"
				default:
					return nil
				}
				return errGCSkip
			})
			if errors.Is(err, errBusy) {
				e.Outcome, e.Reason = GCSkipped, "busy"
				m.logf("info: env gc: %s is busy (another province command holds it); skipped", e.Name)
				return
			}
			if errors.Is(err, errGCSkip) {
				e.Outcome, e.Reason = GCSkipped, skip
				m.logf("info: env gc: %s is %s now; skipped", e.Name, skip)
				return
			}
			if err != nil {
				e.Outcome, e.Error, e.Code, e.GuestOutput, e.GuestGone = GCFailed, err.Error(), errs.KindOf(err), errs.GuestOutput(err), errs.IsGuestGone(err)
				failed.Add(1)
				m.logf("warning: env gc: %s: %v", e.Name, err)
				return
			}
			e.Outcome, e.Warnings, e.GuestOutput = GCDestroyed, d.Warnings, d.GuestOutput
		}(i)
	}
	wg.Wait()
	res.Failed = int(failed.Load())
	if len(corrupt) > 0 {
		res.Envs = append(res.Envs, corrupt...)
		res.Failed += len(corrupt)
	}
	if res.Failed > 0 {
		return res, fmt.Errorf("env gc: %d of %d env(s) failed", res.Failed, len(doomed)+len(corrupt))
	}
	return res, nil
}

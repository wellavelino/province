package env

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/virtax"
)

// Snapshot is a saved state of an env: its memory and disk at one instant.
type Snapshot struct {
	Point   string    `json:"point"` // virtax point id
	TakenAt time.Time `json:"taken_at"`
}

// SnapshotResult is the outcome of env snapshot and env rollback.
type SnapshotResult struct {
	Name     string    `json:"name"`
	Host     string    `json:"host"`
	Instance string    `json:"instance"`
	Snapshot *Snapshot `json:"snapshot"`
	SSH      string    `json:"ssh"`
	Warnings []string  `json:"warnings"`
}

// virtaxEnv loads env name for a command that only virtax hosts have.
func (m *Manager) virtaxEnv(name, verb string) (*Metadata, virtaxBackend, *virtax.Client, error) {
	fail := func(err error) (*Metadata, virtaxBackend, *virtax.Client, error) {
		return nil, virtaxBackend{}, nil, err
	}
	md, err := m.load(name)
	if err != nil {
		return fail(err)
	}
	if md.backend() != config.BackendVirtax {
		return fail(errs.Refusedf("env %s is on %s (%s): env %s works only on virtax hosts", name, md.Host, md.backend(), verb))
	}
	h, err := m.hostOf(md)
	if err != nil {
		return fail(err)
	}
	b := virtaxBackend{m: m, h: h}
	c, err := b.client()
	if err != nil {
		return fail(err)
	}
	return md, b, c, nil
}

func (m *Manager) snapshotResult(md *Metadata) (*SnapshotResult, func(string, ...any)) {
	res := &SnapshotResult{Name: md.Name, Host: md.Host, Instance: md.Instance, Snapshot: md.Snapshot, SSH: m.sshHintFor(md), Warnings: []string{}}
	return res, func(format string, a ...any) {
		msg := fmt.Sprintf(format, a...)
		res.Warnings = append(res.Warnings, msg)
		m.logf("warning: %s", msg)
	}
}

// TakeSnapshot saves running env name's state for Rollback. An env has one
// snapshot: a new one replaces it.
func (m *Manager) TakeSnapshot(ctx context.Context, name string) (*SnapshotResult, error) {
	unlock, err := m.lock(name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, _, c, err := m.virtaxEnv(name, "snapshot")
	if err != nil {
		return nil, err
	}
	if _, err := m.runningGuest(ctx, md, "snapshot"); err != nil {
		return nil, err
	}
	taken := m.Now().UTC()
	point, err := c.Capture(ctx, md.Instance, name+"-snapshot")
	if err != nil {
		return nil, err
	}
	ctx, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	old := md.Snapshot
	md.Snapshot = &Snapshot{Point: point, TakenAt: taken}
	if err := m.writeMetadata(m.dir(name), md); err != nil {
		return nil, errors.Join(err, c.RemovePoint(ctx, point))
	}
	res, warn := m.snapshotResult(md)
	if old != nil {
		if err := c.RemovePoint(ctx, old.Point); err != nil {
			warn("the previous snapshot %s is left behind (remove it with `vx point remove %s`): %v", old.Point, old.Point, err)
		}
	}
	return res, nil
}

// Rollback replaces env name's machine with one started from its snapshot. It
// has the env's own Tailscale login, so the env keeps its name and tailnet
// address. The two machines must never be online together: the replacement
// starts with its internet access blocked, and gets it only once the old
// machine is seen to be off. Until then a failure leaves the old one in place.
func (m *Manager) Rollback(ctx context.Context, name string) (*SnapshotResult, error) {
	unlock, err := m.lock(name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, b, c, err := m.virtaxEnv(name, "rollback")
	if err != nil {
		return nil, err
	}
	if md.Status != StatusBootstrapped || !md.created() {
		return nil, errs.Refusedf("env %s is %s, not bootstrapped: finish `province env create %s --apply` before env rollback", name, md.Status, name)
	}
	if md.Snapshot == nil {
		return nil, errs.Refusedf("env %s has no snapshot: take one with `province env snapshot %s`", name, name)
	}
	// The env's machine may be stopped or gone, but not someone else's.
	before, err := verify(ctx, b, md)
	if err != nil {
		return nil, err
	}
	labeled, err := c.EnvMachines(ctx, name)
	if err != nil {
		return nil, &errs.Error{Kind: errs.Preflight, Err: err}
	}
	for _, id := range labeled {
		if !slices.Contains(md.machines(), id) {
			return nil, errs.Preflightf("%s", otherMachine(id, md, b.h))
		}
	}

	failed := func(all ...error) error {
		return &errs.Error{Kind: errs.Failed, Err: fmt.Errorf("env %s was not rolled back: %w", name, errors.Join(all...))}
	}
	m.logf("starting %s from its snapshot of %s with its internet access blocked", name, md.Snapshot.TakenAt.Format(time.RFC3339))
	id, err := b.startCopy(ctx, c, md.Snapshot.Point, md)
	if err != nil {
		return nil, failed(err)
	}

	// From here on a cancel is ignored: the swap takes seconds, and stopping
	// halfway would leave the env off.
	old := *md
	swap, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	m.logf("stopping the old machine %s", strings.Join(old.machines(), " and "))
	opened := false
	err = stopOld(swap, c, old.machines())
	if err == nil {
		// Recorded before it can go online, with the machine it replaces, so
		// that whatever happens next a re-run knows both.
		md.Instance, md.Replaces = id, old.machines()
		if err = m.writeMetadata(m.dir(name), md); err == nil {
			opened = true
			err = c.OpenEgress(swap, id)
		}
	}
	if err != nil {
		if derr := b.deleteCopy(ctx, c, id); derr != nil {
			if opened {
				return nil, failed(err, derr, fmt.Errorf("re-run `province env rollback %s --yes` to finish; until then do not start %s: it holds the same Tailscale login", name, strings.Join(old.machines(), " or ")))
			}
			return nil, failed(err, derr, fmt.Errorf("the env may be off; once %s is gone, re-run `province env rollback %s --yes`", id, name))
		}
		*md = old
		werr := m.writeMetadata(m.dir(name), md)
		if before != virtax.PhaseRunning {
			return nil, failed(err, werr)
		}
		return nil, failed(err, werr, b.restart(ctx, c, old.Instance))
	}
	res, warn := m.snapshotResult(md)
	md.Replaces = nil
	for _, o := range old.machines() {
		if err := c.DeleteMachine(swap, o); err != nil {
			md.Replaces = append(md.Replaces, o)
			warn("the old machine %s is off but was not deleted; run `vx machine remove %s --disks boot`: %v", o, o, err)
		}
	}
	if err := m.writeMetadata(m.dir(name), md); err != nil {
		warn("%v", err)
	}

	m.logf("waiting for %s to come back on the tailnet", name)
	var out strings.Builder
	err = c.Exec(ctx, id, bytes.NewReader(bootstrap.ReconnectScript()), &out, "bash", "-s")
	ip := ""
	if err == nil {
		ip, err = bootstrap.ParseResult(out.String())
	}
	switch {
	case err != nil:
		return nil, &errs.Error{Kind: errs.Failed, Err: fmt.Errorf("env %s is rolled back (machine %s) but did not come back on the tailnet: %w", name, id, err)}
	case ip != md.TailscaleIP:
		warn("%s came back at %s, not at its recorded address %s", name, ip, md.TailscaleIP)
		md.TailscaleIP = ip
		if err := m.writeMetadata(m.dir(name), md); err != nil {
			return res, err
		}
	}
	return res, nil
}

// stopOld turns the machines off, and fails unless the cluster then shows each
// one stopped or gone.
func stopOld(ctx context.Context, c *virtax.Client, machines []string) error {
	// Stop also fails on a machine that is off or gone; the list decides.
	var stopErrs []error
	for _, id := range machines {
		stopErrs = append(stopErrs, c.StopMachine(ctx, id))
	}
	list, err := c.Machines(ctx)
	if err != nil {
		return errors.Join(append(stopErrs, err)...)
	}
	for _, m := range list {
		if slices.Contains(machines, m.ID) && m.Phase != virtax.PhaseStopped {
			return errors.Join(append(stopErrs, fmt.Errorf("the old machine %s is %s, not stopped", m.ID, m.Phase))...)
		}
	}
	return nil
}

// restart boots old again, after its replacement is deleted.
func (b virtaxBackend) restart(ctx context.Context, c *virtax.Client, old string) error {
	ctx, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	list, err := c.Machines(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(m virtax.Machine) bool { return m.ID == old })
	switch {
	case i < 0 || list[i].Phase == virtax.PhaseRunning:
		return nil
	case list[i].Phase != virtax.PhaseStopped:
		return fmt.Errorf("the old machine %s is %s; once it is stopped, start it with `vx machine start %s`", old, list[i].Phase, old)
	}
	b.m.logf("starting the old machine %s again", old)
	return c.StartMachine(ctx, old)
}

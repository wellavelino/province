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
	if _, err := verify(ctx, b, md); err != nil {
		return nil, err
	}
	labeled, err := c.EnvMachines(ctx, name)
	if err != nil {
		return nil, &errs.Error{Kind: errs.Preflight, Err: err}
	}
	for _, id := range labeled {
		if id != md.Instance {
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
	old := md.Instance
	swap, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	record := func(instance string) error {
		md.Instance = instance
		return m.writeMetadata(m.dir(name), md)
	}
	m.logf("stopping the old machine %s", old)
	err = stopOld(swap, c, old)
	if err == nil {
		// Recorded before it can go online: a record that names the old
		// machine would invite starting that one beside it.
		if err = record(id); err == nil {
			err = c.OpenEgress(swap, id)
		}
	}
	if err != nil {
		if derr := b.deleteCopy(ctx, c, id); derr != nil {
			// The new machine may be there, and online: the old one stays off.
			return nil, failed(err, derr, fmt.Errorf("the old machine %s may be off. Start it (`vx machine start %s`) only once %s is gone: both hold the same Tailscale login", old, old, id))
		}
		if rerr := record(old); rerr != nil {
			return nil, failed(err, fmt.Errorf("the env's machine is %s, but its record could not be written: %w", old, rerr))
		}
		return nil, failed(err, b.restart(ctx, c, old))
	}
	res, warn := m.snapshotResult(md)
	if err := c.DeleteMachine(swap, old); err != nil {
		warn("the old machine %s is off but was not deleted; run `vx machine remove %s --disks boot`: %v", old, old, err)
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

// stopOld turns machine old off, and fails unless the cluster then shows it
// stopped or gone.
func stopOld(ctx context.Context, c *virtax.Client, old string) error {
	// Stop also fails on a machine that is off or gone; the list decides.
	stopErr := c.StopMachine(ctx, old)
	list, err := c.Machines(ctx)
	if err != nil {
		return errors.Join(stopErr, err)
	}
	i := slices.IndexFunc(list, func(m virtax.Machine) bool { return m.ID == old })
	if i >= 0 && list[i].Phase != virtax.PhaseStopped {
		return errors.Join(fmt.Errorf("the old machine %s is %s, not stopped", old, list[i].Phase), stopErr)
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

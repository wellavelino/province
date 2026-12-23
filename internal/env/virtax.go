package env

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/virtax"
)

// virtaxBackend is a virtax cluster reached through vx. Its guests are
// virtax "oci" machines: VMs started from an OCI image under virtax's init.
type virtaxBackend struct {
	m *Manager
	h config.Host
}

func (b virtaxBackend) client() (*virtax.Client, error) {
	if b.m.Virtax == nil {
		return nil, errors.New("virtax backend is not wired")
	}
	return b.m.Virtax(b.h), nil
}

func (b virtaxBackend) check() error {
	_, err := b.client()
	return err
}

// checkCluster checks that the cluster answers and has the host's network. vx
// uses whichever cluster it is signed in to, and on another one every env
// would look gone.
func (b virtaxBackend) checkCluster(ctx context.Context, c *virtax.Client) error {
	switch err := c.CheckNetwork(ctx, b.h.Network); {
	case errors.Is(err, virtax.ErrNotFound):
		return errs.Preflightf("virtax network %s of host %s does not exist on the cluster vx uses: check `vx network list`, and that vx is signed in to the right cluster", b.h.Network, b.h.Name)
	case err != nil:
		return errs.Preflightf("the virtax cluster of host %s did not answer: %w; check `vx node list`", b.h.Name, err)
	}
	return nil
}

// checkLeftovers fails when the cluster has a machine or disk labeled for env
// md, which has none recorded: usually what a create that was cut off left.
// virtax names are not unique, so nothing else would stop a second one.
func (b virtaxBackend) checkLeftovers(ctx context.Context, c *virtax.Client, md *Metadata) error {
	machines, err := c.EnvMachines(ctx, md.Name)
	if err != nil {
		return &errs.Error{Kind: errs.Preflight, Err: err}
	}
	disks, err := c.EnvDisks(ctx, md.Name)
	if err != nil {
		return &errs.Error{Kind: errs.Preflight, Err: err}
	}
	var fix []string
	for _, id := range machines {
		fix = append(fix, fmt.Sprintf("`vx machine stop %s --force --wait`, `vx machine remove %s`", id, id))
	}
	for _, id := range disks {
		fix = append(fix, fmt.Sprintf("`vx disk remove %s`", id))
	}
	if len(fix) == 0 {
		return nil
	}
	return errs.Preflightf("host %s already has a machine or disk labeled %s=%s that is not recorded here: a create that was cut off left it, or it is someone else's env. If it is yours, run %s; else choose another name",
		b.h.Name, virtax.EnvLabel, md.Name, strings.Join(fix, ", "))
}

// plan checks that the cluster answers, has the host's network, and has
// nothing for a new env yet.
func (b virtaxBackend) plan(ctx context.Context, md *Metadata) (planned, error) {
	c, err := b.client()
	if err != nil {
		return planned{}, err
	}
	if err := b.checkCluster(ctx, c); err != nil {
		return planned{}, err
	}
	if !md.created() {
		if err := b.checkLeftovers(ctx, c, md); err != nil {
			return planned{}, err
		}
	}
	var p planned
	if md.Disk < virtax.MinDiskGiB {
		p.Warnings = append(p.Warnings, fmt.Sprintf("virtax boot disks have at least %d GiB, so %s gets that, not %d", virtax.MinDiskGiB, md.Name, md.Disk))
	}
	return p, nil
}

// provision makes the env's boot disk and machine. On a re-run after
// bootstrap_failed the machine is there already.
func (b virtaxBackend) provision(ctx context.Context, md *Metadata, _ planned, liveStatus string) error {
	if liveStatus != LiveMissing {
		if liveStatus != virtax.PhaseRunning {
			return fmt.Errorf("%s on %s is %s; start it or destroy and recreate the env", md.guestLabel(), b.h.Name, liveStatus)
		}
		return nil
	}
	c, err := b.client()
	if err != nil {
		return err
	}
	if md.created() { // its machine is gone; plan did not look for others
		if err := b.checkLeftovers(ctx, c, md); err != nil {
			return err
		}
	}
	// A failure from here on is no preflight failure, whatever its cause.
	failed := func(errList ...error) error {
		return &errs.Error{Kind: errs.Failed, Err: errors.Join(errList...)}
	}
	disk, err := c.CreateDisk(ctx, md.Name, b.h.Image, md.Disk)
	if err != nil {
		ctx, cancel := virtax.CleanupContext(ctx)
		defer cancel()
		return failed(err, b.checkLeftovers(ctx, c, md))
	}
	id, err := c.CreateMachine(ctx, virtax.MachineSpec{
		Name: md.Name, Env: md.Name, KnownAs: md.Name, Disk: disk, Network: b.h.Network, CPU: md.CPU, RAM: md.RAM,
		Command: bootstrap.VirtaxCommand(),
	})
	if err != nil {
		// Nothing is recorded yet, so nothing else would remove the disk. If
		// the machine was made after all, it holds the disk: name both.
		ctx, cancel := virtax.CleanupContext(ctx)
		defer cancel()
		return failed(err, c.RemoveDisk(ctx, disk), b.checkLeftovers(ctx, c, md))
	}
	md.Instance = id
	return nil
}

func (b virtaxBackend) destroy(ctx context.Context, md *Metadata) error {
	c, err := b.client()
	if err != nil || !md.created() {
		return err
	}
	for _, id := range md.machines() {
		if err := c.DeleteMachine(ctx, id); err != nil {
			return err
		}
	}
	if md.Snapshot != nil {
		// It holds the env's memory, its secrets included.
		if err := c.RemovePoint(ctx, md.Snapshot.Point); err != nil {
			return err
		}
	}
	return nil
}

// others lists the machines with env md's label that are not recorded for it.
func (b virtaxBackend) others(ctx context.Context, md *Metadata) ([]string, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	ids, err := c.EnvMachines(ctx, md.Name)
	return slices.DeleteFunc(ids, func(id string) bool { return slices.Contains(md.machines(), id) }), err
}

// startCopy starts a copy of the machine point was taken of, as s without its
// disk, with its internet access blocked, and waits until it runs commands.
// made, if not nil, is called with its id first, to record it. On failure it
// removes what it made; the id is returned with the error if that failed too.
func (b virtaxBackend) startCopy(ctx context.Context, c *virtax.Client, point, boot string, s virtax.MachineSpec, made func(id string) error) (id string, err error) {
	disk, err := c.CopyDisk(ctx, boot, s.Name, s.Env)
	if err != nil {
		return "", err
	}
	s.Disk = disk
	id, err = c.StartCopy(ctx, point, s)
	if err != nil {
		// The copy may have been made although its id was lost. Only it can
		// use the disk.
		ctx, cancel := virtax.CleanupContext(ctx)
		defer cancel()
		ids, lerr := c.DiskMachines(ctx, disk)
		all := []error{err, lerr}
		for _, id := range ids {
			all = append(all, c.DeleteMachine(ctx, id))
		}
		return "", errors.Join(append(all, c.RemoveDisk(ctx, disk))...)
	}
	if made != nil {
		err = made(id)
	}
	if err == nil {
		err = b.prepare(ctx, &Metadata{Name: s.Name, Kind: KindVM, Instance: id})
	}
	if err == nil {
		return id, nil
	}
	if derr := b.deleteCopy(ctx, c, id); derr != nil {
		return id, errors.Join(err, derr)
	}
	return "", err
}

// spec describes the machine of a copy that is env name.
func (b virtaxBackend) spec(name string) virtax.MachineSpec {
	return virtax.MachineSpec{Name: name, Env: name, KnownAs: name, Network: b.h.Network}
}

// deleteCopy deletes a copy that startCopy made, also after a cancel.
func (b virtaxBackend) deleteCopy(ctx context.Context, c *virtax.Client, id string) error {
	ctx, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	if err := c.DeleteMachine(ctx, id); err != nil {
		return fmt.Errorf("the copy %s may be left behind; run `vx machine stop %s --force --wait` and `vx machine remove %s --disks boot`: %w", id, id, id, err)
	}
	return nil
}

// machines is every machine recorded for the env.
func (md *Metadata) machines() []string {
	return append([]string{md.Instance}, md.Extra...)
}

// otherMachine says what to do about machine id, which has env md's label but
// is not the machine recorded for it.
func otherMachine(id string, md *Metadata, h config.Host) string {
	return fmt.Sprintf("machine %s on %s also carries env %s's label: a rollback that was cut off left it, or it is someone else's env. If it is yours and is not the one in use, run `vx machine stop %s --force --wait` and `vx machine remove %s --disks boot`", id, h.Name, md.Name, id, id)
}

// halt is nil: deleting a machine cuts its power first.
func (b virtaxBackend) halt(*Metadata) func(context.Context) error { return nil }

// prepare waits until virtax can run commands in the machine.
func (b virtaxBackend) prepare(ctx context.Context, md *Metadata) error {
	g, err := b.guest(md)
	if err != nil {
		return err
	}
	return b.m.waitAgent(ctx, g, md, b.h)
}

func (b virtaxBackend) guest(md *Metadata) (guest, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	return virtaxGuest{c: c, id: md.Instance}, nil
}

// lookup finds machines by the id recorded for the env. virtax names are not
// unique, so a machine is the env's only if it also carries the env's label.
func (b virtaxBackend) lookup(ctx context.Context) (func(*Metadata) found, error) {
	c, err := b.client()
	if err != nil {
		return nil, err
	}
	if err := b.checkCluster(ctx, c); err != nil {
		return nil, err
	}
	list, err := c.Machines(ctx)
	if err != nil {
		return nil, err
	}
	return func(md *Metadata) found {
		i := slices.IndexFunc(list, func(m virtax.Machine) bool { return m.ID == md.Instance })
		if i < 0 {
			return found{}
		}
		f := found{Present: true, SameType: true, Status: list[i].Phase}
		if list[i].Env() != md.Name {
			f.Err = notOurs(md, b.h, fmt.Sprintf("machine %s with label %s=%q", md.Instance, virtax.EnvLabel, list[i].Env()),
				fmt.Sprintf("if %s's VM is gone, remove %s by hand", md.Name, b.m.dir(md.Name)))
		}
		return f
	}, nil
}

// virtaxGuest is a virtax machine, reached through vx.
type virtaxGuest struct {
	c  *virtax.Client
	id string
}

var _ agentPinger = virtaxGuest{}

func (g virtaxGuest) Exec(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return g.c.Exec(ctx, g.id, stdin, stdout, argv...)
}

func (g virtaxGuest) ping(ctx context.Context) error { return g.c.Ping(ctx, g.id) }

func (g virtaxGuest) StartHint() string {
	return fmt.Sprintf("`vx machine start %s`, or `vx machine resume %s` if it is paused", g.id, g.id)
}

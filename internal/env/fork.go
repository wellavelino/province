package env

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/virtax"
)

// Fork copies running env from, memory included, to a new env name with a
// host name, tailnet login, SSH host keys and machine ID of its own.
func (m *Manager) Fork(ctx context.Context, from, name string) (*CreateResult, error) {
	start := m.Now()
	if err := config.ValidName(name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	if from == name {
		return nil, errs.Refusedf("env fork needs a new name, not %s itself", from)
	}
	unlockFrom, err := m.lock(from, false)
	if err != nil {
		return nil, err
	}
	defer unlockFrom()
	unlock, err := m.lock(name, true)
	if err != nil {
		return nil, err
	}
	defer unlock()

	src, err := m.load(from)
	if err != nil {
		return nil, err
	}
	if src.backend() != config.BackendVirtax {
		return nil, errs.Refusedf("env %s is on %s, an %s host: only envs on virtax hosts can be forked", from, src.Host, src.backend())
	}
	dir := m.dir(name)
	switch _, err := readMetadata(dir); {
	case err == nil:
		return nil, errs.Refusedf("env %s already exists: choose another name, or destroy it first", name)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	}
	host, err := m.hostOf(src)
	if err != nil {
		return nil, err
	}
	if v := host.AuthKeyVar(); m.Secrets.AuthKeyFor(v) == "" {
		return nil, errs.Refusedf("%s is not set: env fork needs a Tailscale auth key for the copy (host %s's auth_key_env)", v, host.Name)
	}
	if _, err := m.runningGuest(ctx, src, "fork"); err != nil {
		return nil, err
	}

	// The copy is as large and lives as long as the original. It is neither
	// published nor protected.
	md := &Metadata{
		Name: name, Kind: src.Kind, Backend: src.Backend, Host: src.Host, Status: StatusPlanned,
		CPU: src.CPU, RAM: src.RAM, Disk: src.Disk, Tun: src.Tun, Recipe: src.Recipe, Tag: src.Tag,
		TTL: src.TTL, CreatedAt: m.Now().UTC(),
	}
	md.clockSet = md.startClock(m.Now())
	b := forkBackend{virtaxBackend: virtaxBackend{m: m, h: host}, from: src}
	p, keys, liveStatus, err := m.preflight(ctx, b, md)
	if err != nil {
		return nil, err
	}

	timings := map[string]int64{}
	defer func() {
		timings["total"] = m.Now().Sub(start).Milliseconds()
		m.logTimings("timings", timings, createPhases)
	}()
	res := &CreateResult{Timings: timings, Name: name, Host: host.Name, Backend: host.BackendName(), Kind: md.Kind, Dir: dir,
		Warnings: append([]string{}, p.Warnings...)}
	ip, devCh, err := m.applyAndBootstrap(ctx, b, host, md, p, keys, liveStatus, name, dir, res)
	if err != nil {
		return nil, err
	}
	err = m.recordDevice(devCh, dir, md, res)
	res.Status, res.Instance, res.TailscaleIP, res.Changes = md.Status, md.Instance, ip, true
	res.SSH = m.sshHintFor(md)
	res.options(md)
	return res, err
}

// forkBackend is a virtax host on which a new env's machine is a copy of
// env from's running one.
type forkBackend struct {
	virtaxBackend
	from *Metadata
}

// provision copies the machine and takes the original's identity from the
// copy. The copy wakes up with the original's Tailscale login in its memory,
// so it starts without internet access, and gets it only once the login is
// confirmed gone. Until then nothing is recorded, and a failure deletes it.
func (b forkBackend) provision(ctx context.Context, md *Metadata, _ planned, _ string) (err error) {
	c, err := b.client()
	if err != nil {
		return err
	}
	var disk, id string
	defer func() {
		if err == nil {
			return
		}
		ctx, cancel := cleanupContext(ctx)
		defer cancel()
		all := []error{err}
		switch {
		case id != "":
			all = append(all, c.DeleteMachine(ctx, id))
		case disk != "":
			// The copy may have been made although its id was lost. Only a
			// machine of this fork can use the disk.
			ids, lerr := c.DiskMachines(ctx, disk)
			all = append(all, lerr)
			for _, id := range ids {
				all = append(all, c.DeleteMachine(ctx, id))
			}
			all = append(all, c.RemoveDisk(ctx, disk))
		}
		err = &errs.Error{Kind: errs.Failed, Err: errors.Join(append(all, b.checkLeftovers(ctx, c, md))...)}
	}()

	b.m.logf("capturing %s (%s)", b.from.Name, b.from.guestRef(b.h))
	point, err := c.Capture(ctx, b.from.Instance, md.Name+"-fork")
	if err != nil {
		return err
	}
	// What is started from a point keeps what it shares with it.
	defer func() {
		ctx, cancel := cleanupContext(ctx)
		defer cancel()
		if perr := c.RemovePoint(ctx, point); perr != nil {
			b.m.logf("warning: point %s is left behind (remove it with `vx point remove %s`): %v", point, point, perr)
		}
	}()
	if disk, err = c.CopyBootDisk(ctx, point, md.Name); err != nil {
		return err
	}
	b.m.logf("starting the copy %s with its internet access blocked", md.Name)
	if id, err = c.StartCopy(ctx, point, virtax.MachineSpec{Name: md.Name, Disk: disk, Network: b.h.Network}); err != nil {
		return err
	}
	copied := *md
	copied.Instance = id
	if err = b.prepare(ctx, &copied); err != nil {
		return err
	}
	var out strings.Builder
	if err = c.Exec(ctx, id, bytes.NewReader(bootstrap.IdentityScript()), &out, "bash", "-s"); err != nil {
		return fmt.Errorf("remove %s's identity from the copy: %w", b.from.Name, err)
	}
	if !bootstrap.IdentityReset(out.String()) {
		return fmt.Errorf("the copy did not confirm that %s's identity is gone", b.from.Name)
	}
	if err = c.OpenEgress(ctx, id); err != nil {
		return err
	}
	md.Instance = id
	return nil
}

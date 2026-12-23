// Package virtax drives a virtax cluster through its command line tool, vx.
// vx finds the cluster and its key by itself: VIRTAX_API and VIRTAX_API_KEY,
// or the session `vx` signed in with.
package virtax

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"strconv"
	"time"

	"github.com/wellavelino/province/internal/run"
)

// EnvLabel is the label that carries the province env's name on its machine
// and boot disk.
const EnvLabel = "province-env"

// NetDevice is the machine's one net device.
const NetDevice = "eth0"

// MinDiskGiB is the size of a disk made from an image. Disks never shrink.
const MinDiskGiB = 10

// Phases of a machine that province tells apart.
const (
	PhaseRunning = "running"
	PhaseStopped = "stopped"
)

// ErrNotFound is returned for a machine, disk or network that does not exist.
var ErrNotFound = errors.New("not found")

// exitNotFound is vx's exit code for a named thing that does not exist.
const exitNotFound = 3

// Machine is one machine as the cluster reports it.
type Machine struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Phase  string            `json:"phase"`
	Labels map[string]string `json:"labels"`
	Shape  struct {
		Devices []struct {
			Kind    string `json:"kind"`
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"devices"`
	} `json:"shape"`
}

// Address is the machine's address on its network, not valid if the cluster
// does not report one.
func (m Machine) Address() netip.Addr {
	for _, d := range m.Shape.Devices {
		if d.Kind == "net" && d.Name == NetDevice {
			a, _ := netip.ParseAddr(d.Address)
			return a
		}
	}
	return netip.Addr{}
}

// Env is the name of the province env the machine belongs to, or "".
func (m Machine) Env() string { return m.Labels[EnvLabel] }

// MachineSpec describes a machine to create.
type MachineSpec struct {
	Name    string // virtax makes it the guest's host name
	Env     string // the value of EnvLabel
	KnownAs string // the name other machines on Network find it by
	Disk    string // boot disk id
	Network string // network id
	CPU     int
	RAM     int      // MiB
	Command []string // the machine's main command
}

// Client runs vx.
type Client struct {
	Runner run.Runner
	Log    io.Writer // vx's own messages and the guest's stderr
	// CreateBy is when a create call is given up, if that is before
	// createTimeout.
	CreateBy time.Time
}

// vx runs one vx command. A thing that does not exist is ErrNotFound. A
// terminal's Ctrl-C does not reach it, so that a cleanup is not cut off;
// canceling ctx ends it.
func (c *Client) vx(ctx context.Context, stdout io.Writer, args ...string) error {
	err := c.Runner.Run(ctx, run.Cmd{Name: "vx", Args: args, Stdout: stdout, Stderr: c.Log, OwnGroup: true})
	if err == nil {
		return nil
	}
	what := "vx " + args[0]
	if len(args) > 1 {
		what += " " + args[1]
	}
	var ee *run.ExitError
	if errors.As(err, &ee) && ee.Code == exitNotFound {
		return fmt.Errorf("%s: %w: %w", what, ErrNotFound, err)
	}
	return fmt.Errorf("%s: %w", what, err)
}

// query runs a vx command with --json, before any "--", and decodes its
// answer into v.
func (c *Client) query(ctx context.Context, v any, args ...string) error {
	i := slices.Index(args, "--")
	if i < 0 {
		i = len(args)
	}
	var out bytes.Buffer
	if err := c.vx(ctx, &out, slices.Insert(slices.Clone(args), i, "--json")...); err != nil {
		return err
	}
	if err := json.Unmarshal(out.Bytes(), v); err != nil {
		return fmt.Errorf("vx %s %s: bad JSON: %w", args[0], args[1], err)
	}
	return nil
}

// createTimeout bounds a create call, which only starts the work.
const createTimeout = 2 * time.Minute

// create runs a vx command that makes something, and returns its id. It does
// not stop when ctx is canceled: that would lose the id of a
// thing that the cluster is making already.
func (c *Client) create(ctx context.Context, args ...string) (string, error) {
	var made struct {
		ID string `json:"id"`
	}
	by := time.Now().Add(createTimeout)
	if !c.CreateBy.IsZero() && c.CreateBy.Before(by) {
		by = c.CreateBy
	}
	ctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), by)
	defer cancel()
	if err := c.query(ctx, &made, args...); err != nil {
		return "", err
	}
	if made.ID == "" {
		return "", fmt.Errorf("vx %s %s reported no id", args[0], args[1])
	}
	return made.ID, nil
}

// CleanupContext outlives a canceled ctx, for a minute, so that a command that
// failed can still remove or name what it made.
func CleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
}

// CheckNetwork returns ErrNotFound when the cluster has no network id.
func (c *Client) CheckNetwork(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "network", "get", id, "--json")
}

// Machines lists the cluster's machines.
func (c *Client) Machines(ctx context.Context) ([]Machine, error) {
	var out struct {
		Machines []Machine `json:"machines"`
	}
	if err := c.query(ctx, &out, "machine", "list"); err != nil {
		return nil, err
	}
	return out.Machines, nil
}

// EnvMachines returns the ids of the machines that carry env name's label. The
// cluster filters, so it does not depend on the list showing labels.
func (c *Client) EnvMachines(ctx context.Context, name string) ([]string, error) {
	return c.machineIDs(ctx, "--label", EnvLabel+"="+name)
}

// DiskMachines returns the ids of the machines that use disk id.
func (c *Client) DiskMachines(ctx context.Context, id string) ([]string, error) {
	return c.machineIDs(ctx, "--disk", id)
}

func (c *Client) machineIDs(ctx context.Context, filter, value string) ([]string, error) {
	var out struct {
		Machines []Machine `json:"machines"`
	}
	if err := c.query(ctx, &out, "machine", "list", filter, value); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range out.Machines {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

// EnvDisks returns the ids of the disks that carry env name's label.
func (c *Client) EnvDisks(ctx context.Context, name string) ([]string, error) {
	var out struct {
		Disks []struct {
			ID string `json:"id"`
		} `json:"disks"`
	}
	if err := c.query(ctx, &out, "disk", "list", "--label", EnvLabel+"="+name); err != nil {
		return nil, err
	}
	var ids []string
	for _, d := range out.Disks {
		ids = append(ids, d.ID)
	}
	return ids, nil
}

// CreateDisk makes env name's boot disk from an OCI image, gib GiB large and
// at least MinDiskGiB, and waits until a machine can use it. A disk that
// fails on the way is removed.
func (c *Client) CreateDisk(ctx context.Context, name, image string, gib int) (string, error) {
	id, err := c.create(ctx, "disk", "from-image", image, "--name", name+"-boot", "--label", EnvLabel+"="+name)
	if err != nil {
		return "", err
	}
	err = c.vx(ctx, io.Discard, "disk", "wait", id)
	if err == nil && gib > MinDiskGiB {
		err = c.vx(ctx, io.Discard, "disk", "grow", id, strconv.Itoa(gib)+"G")
	}
	if err != nil {
		ctx, cancel := CleanupContext(ctx)
		defer cancel()
		return "", errors.Join(err, c.RemoveDisk(ctx, id))
	}
	return id, nil
}

// RemoveDisk removes a disk no machine uses. A disk already gone is fine.
func (c *Client) RemoveDisk(ctx context.Context, id string) error {
	return ignoreNotFound(c.vx(ctx, io.Discard, "disk", "remove", id))
}

// CreateMachine makes and starts a machine and returns its id. It does not
// wait for the machine to run.
func (c *Client) CreateMachine(ctx context.Context, s MachineSpec) (string, error) {
	args := []string{
		"machine", "create", s.Disk,
		"--name", s.Name,
		"--label", EnvLabel + "=" + s.Env,
		"--cpus", strconv.Itoa(s.CPU),
		"--memory", strconv.Itoa(s.RAM) + "M",
		"--net", NetDevice + "=" + s.Network,
		"--known-as", NetDevice + "=" + s.KnownAs,
		"--",
	}
	return c.create(ctx, append(args, s.Command...)...)
}

// Capture takes a point of running machine id, its memory and disks at one
// instant, and waits until a machine can start from it. A point that fails on
// the way is removed.
func (c *Client) Capture(ctx context.Context, id, name string) (string, error) {
	point, err := c.StartCapture(ctx, id, name)
	if err != nil {
		return "", err
	}
	if err := c.WaitPoint(ctx, point); err != nil {
		ctx, cancel := CleanupContext(ctx)
		defer cancel()
		return "", errors.Join(err, c.RemovePoint(ctx, point))
	}
	return point, nil
}

// StartCapture takes a point of running or paused machine id. The point can
// be used after WaitPoint.
func (c *Client) StartCapture(ctx context.Context, id, name string) (string, error) {
	point, err := c.create(ctx, "machine", "capture", id, "--name", name)
	if err != nil {
		return "", fmt.Errorf("%w (if `vx point list` shows a point %s, remove it: it holds the machine's memory)", err, name)
	}
	return point, nil
}

// WaitPoint waits until a machine can start from point.
func (c *Client) WaitPoint(ctx context.Context, point string) error {
	return c.vx(ctx, io.Discard, "point", "wait", point)
}

// PauseMachine stops running machine id's processors, keeping its memory.
func (c *Client) PauseMachine(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "pause", id, "--wait")
}

// ResumeMachine lets a paused machine run on.
func (c *Client) ResumeMachine(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "resume", id, "--wait")
}

// CreateNetwork makes a network and returns its id.
func (c *Client) CreateNetwork(ctx context.Context, name string) (string, error) {
	return c.create(ctx, "network", "create", "--name", name)
}

// RemoveNetwork removes a network no machine is on. A network already gone is
// fine.
func (c *Client) RemoveNetwork(ctx context.Context, id string) error {
	return ignoreNotFound(c.vx(ctx, io.Discard, "network", "remove", id))
}

// RemovePoint removes a point. Machines started from it keep running. A point
// already gone is fine.
func (c *Client) RemovePoint(ctx context.Context, id string) error {
	return ignoreNotFound(c.vx(ctx, io.Discard, "point", "remove", id))
}

// BootDisk returns the disk that holds point's boot disk.
func (c *Client) BootDisk(ctx context.Context, point string) (string, error) {
	var p struct {
		Disks []struct {
			Name string `json:"name"`
			Disk string `json:"disk"`
		} `json:"disks"`
	}
	if err := c.query(ctx, &p, "point", "get", point); err != nil {
		return "", err
	}
	if len(p.Disks) != 1 || p.Disks[0].Name != "boot" || p.Disks[0].Disk == "" {
		return "", fmt.Errorf("point %s has %d disks: only a machine with just its boot disk can be copied", point, len(p.Disks))
	}
	return p.Disks[0].Disk, nil
}

// CopyDisk copies disk for machine name with env label env.
func (c *Client) CopyDisk(ctx context.Context, disk, name, env string) (string, error) {
	id, err := c.create(ctx, "disk", "copy", disk, "--name", name+"-boot", "--label", EnvLabel+"="+env)
	if err != nil {
		return "", fmt.Errorf("%w (if `vx disk list --unused` shows a disk %s-boot, remove it: it holds a copy of the machine's data)", err, name)
	}
	if err := c.vx(ctx, io.Discard, "disk", "wait", id); err != nil {
		ctx, cancel := CleanupContext(ctx)
		defer cancel()
		return "", errors.Join(err, c.RemoveDisk(ctx, id))
	}
	return id, nil
}

// StartCopy starts a copy of the machine point was taken of, on s's disk,
// under s's name and label and on its network. The copy has the point's size,
// command and memory, and cannot send anything to the internet until
// OpenEgress.
func (c *Client) StartCopy(ctx context.Context, point string, s MachineSpec) (string, error) {
	return c.create(ctx, "machine", "create", s.Disk, "--point", point,
		"--name", s.Name,
		// Without a label of its own the copy would keep the original's.
		"--label", EnvLabel+"="+s.Env,
		"--net", NetDevice+"="+s.Network,
		"--known-as", NetDevice+"="+s.KnownAs,
		"--egress", NetDevice+"=none")
}

// CloseEgress keeps machine id from sending anything to the internet.
func (c *Client) CloseEgress(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "egress", id, NetDevice, "--none")
}

// OpenEgress lets machine id reach the internet.
func (c *Client) OpenEgress(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "egress", id, NetDevice, "--all")
}

// StopMachine cuts machine id's power and waits until it is off.
func (c *Client) StopMachine(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "stop", id, "--force", "--wait")
}

// StartMachine boots a stopped machine from its disk.
func (c *Client) StartMachine(ctx context.Context, id string) error {
	return c.vx(ctx, io.Discard, "machine", "start", id, "--wait")
}

// DeleteMachine cuts machine id's power and removes it with its boot disk. Any
// other disk was not made by province, and stays. A machine already gone is
// fine.
func (c *Client) DeleteMachine(ctx context.Context, id string) error {
	// Stop fails on a machine that is stopped already; remove then tells
	// whether anything is really wrong.
	stopErr := c.StopMachine(ctx, id)
	err := ignoreNotFound(c.vx(ctx, io.Discard, "machine", "remove", id, "--disks", "boot"))
	if err != nil {
		return errors.Join(err, stopErr)
	}
	return nil
}

func ignoreNotFound(err error) error {
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

// Tunnel reaches port of machine id at the local port listen, or at a free
// one if that is 0, until ctx is canceled. vx prints the address to c.Log.
func (c *Client) Tunnel(ctx context.Context, id string, port, listen int) error {
	return c.vx(ctx, c.Log, "machine", "tunnel", id, strconv.Itoa(port), "--listen", strconv.Itoa(listen))
}

// Exec runs argv in machine id as root.
func (c *Client) Exec(ctx context.Context, id string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return c.exec(ctx, c.Log, id, stdin, stdout, argv, false)
}

// Session is Exec for a command that must outlive a Ctrl-C in the terminal, to
// clean up: only ctx ends it early. Its error does not repeat argv.
func (c *Client) Session(ctx context.Context, id string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return c.exec(ctx, c.Log, id, stdin, stdout, argv, true)
}

// Ping runs true in machine id, quietly: its stderr goes only into the error.
func (c *Client) Ping(ctx context.Context, id string) error {
	return c.exec(ctx, nil, id, nil, nil, []string{"true"}, false)
}

func (c *Client) exec(ctx context.Context, log io.Writer, id string, stdin io.Reader, stdout io.Writer, argv []string, ownGroup bool) error {
	args := []string{"machine", "exec", id, "--no-terminal"}
	if stdin != nil {
		args = append(args, "--input") // without it the command gets no stdin
	}
	args = append(append(args, "--"), argv...)
	err := c.Runner.Run(ctx, run.Cmd{Name: "vx", Args: args, Stdin: stdin, Stdout: stdout, Stderr: log, OwnGroup: ownGroup})
	var ee *run.ExitError
	if ownGroup && errors.As(err, &ee) {
		ee.Cmd = "session"
	}
	if err = run.MarkGuest(err); err != nil {
		return fmt.Errorf("vx machine exec in %s: %w", id, err)
	}
	return nil
}

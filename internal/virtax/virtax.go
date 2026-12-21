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

// PhaseRunning is the phase of a machine that runs.
const PhaseRunning = "running"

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
}

// Env is the name of the province env the machine belongs to, or "".
func (m Machine) Env() string { return m.Labels[EnvLabel] }

// MachineSpec describes a machine to create.
type MachineSpec struct {
	Name    string // the env's name; virtax makes it the guest's host name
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
}

// vx runs one vx command. A thing that does not exist is ErrNotFound.
func (c *Client) vx(ctx context.Context, stdout io.Writer, args ...string) error {
	err := c.Runner.Run(ctx, run.Cmd{Name: "vx", Args: args, Stdout: stdout, Stderr: c.Log})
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
// not stop when ctx is canceled: that would lose the id of a thing that the
// cluster is making already.
func (c *Client) create(ctx context.Context, args ...string) (string, error) {
	var made struct {
		ID string `json:"id"`
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createTimeout)
	defer cancel()
	if err := c.query(ctx, &made, args...); err != nil {
		return "", err
	}
	if made.ID == "" {
		return "", fmt.Errorf("vx %s %s reported no id", args[0], args[1])
	}
	return made.ID, nil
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
	var out struct {
		Machines []Machine `json:"machines"`
	}
	if err := c.query(ctx, &out, "machine", "list", "--label", EnvLabel+"="+name); err != nil {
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
		return "", errors.Join(err, c.RemoveDisk(context.WithoutCancel(ctx), id))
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
		"--label", EnvLabel + "=" + s.Name,
		"--cpus", strconv.Itoa(s.CPU),
		"--memory", strconv.Itoa(s.RAM) + "M",
		"--net", NetDevice + "=" + s.Network,
		"--",
	}
	return c.create(ctx, append(args, s.Command...)...)
}

// DeleteMachine cuts machine id's power and removes it with its boot disk. Any
// other disk was not made by province, and stays. A machine already gone is
// fine.
func (c *Client) DeleteMachine(ctx context.Context, id string) error {
	// Stop fails on a machine that is stopped already; remove then tells
	// whether anything is really wrong.
	stopErr := c.vx(ctx, io.Discard, "machine", "stop", id, "--force", "--wait")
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

// Exec runs argv in machine id as root.
func (c *Client) Exec(ctx context.Context, id string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return c.exec(ctx, c.Log, id, stdin, stdout, argv)
}

// Ping runs true in machine id, quietly: its stderr goes only into the error.
func (c *Client) Ping(ctx context.Context, id string) error {
	return c.exec(ctx, nil, id, nil, nil, []string{"true"})
}

func (c *Client) exec(ctx context.Context, log io.Writer, id string, stdin io.Reader, stdout io.Writer, argv []string) error {
	args := []string{"machine", "exec", id, "--no-terminal"}
	if stdin != nil {
		args = append(args, "--input") // without it the command gets no stdin
	}
	args = append(append(args, "--"), argv...)
	err := c.Runner.Run(ctx, run.Cmd{Name: "vx", Args: args, Stdin: stdin, Stdout: stdout, Stderr: log})
	if err = run.MarkGuest(err); err != nil {
		return fmt.Errorf("vx machine exec in %s: %w", id, err)
	}
	return nil
}

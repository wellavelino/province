package env

import (
	"context"
	"fmt"
	"io"

	"github.com/wellavelino/province/internal/hostops"
	"github.com/wellavelino/province/internal/incus"
)

// guest is an env's container or VM on either backend: what province runs
// in it after it exists. Its status comes from verify.
type guest interface {
	// Exec runs argv in the guest as root.
	Exec(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error
	// StartHint says how to start the guest by hand.
	StartHint() string
}

// pveGuest is a Proxmox LXC container, reached over SSH (pct).
type pveGuest struct {
	host hostops.Host
	name string // host name
	vmid int
}

func (g pveGuest) Exec(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return g.host.Exec(ctx, g.vmid, stdin, stdout, argv...)
}

func (g pveGuest) StartHint() string { return fmt.Sprintf("`pct start %d` on %s", g.vmid, g.name) }

// incusGuest is an Incus container or VM, reached through the incus CLI.
type incusGuest struct {
	c      incus.Client
	remote string
	name   string
}

func (g incusGuest) Exec(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return g.c.Exec(ctx, g.name, stdin, stdout, argv...)
}

// incusGuest probes the agent quietly; waitAgent finds ping by this interface.
var _ agentPinger = incusGuest{}

// ping is the quiet agent probe (see waitAgent).
func (g incusGuest) ping(ctx context.Context) error { return g.c.Ping(ctx, g.name) }

func (g incusGuest) StartHint() string { return fmt.Sprintf("`incus start %s:%s`", g.remote, g.name) }

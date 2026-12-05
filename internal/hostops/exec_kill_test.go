//go:build unix

package hostops

import (
	"context"
	"testing"

	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/run/runtest"
	"github.com/wellavelino/province/internal/sshx"
)

// The Proxmox path: a `pct exec` that never returns, behind an ssh client
// that ignores SIGTERM, must not outlive Exec's context.
func TestExecCancelKillsTheSSHClient(t *testing.T) {
	runtest.ExpectKilledOnCancel(t, "ssh", func(ctx context.Context) error {
		return (&SSHHost{Runner: run.Local{}, Target: sshx.Target{Dest: "pve1"}}).Exec(ctx, 105, nil, nil, "tailscale", "logout")
	})
}

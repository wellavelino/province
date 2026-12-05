//go:build unix

package incus

import (
	"context"
	"testing"

	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/run/runtest"
)

// A guest whose command never returns, behind an incus client that ignores
// SIGTERM, must not outlive Exec's context: the client process is killed
// and Exec returns, leaving no goroutine behind.
func TestExecCancelKillsTheIncusClient(t *testing.T) {
	runtest.ExpectKilledOnCancel(t, "incus", func(ctx context.Context) error {
		return (&CLI{Runner: run.Local{}, Remote: "box"}).Exec(ctx, "api", nil, nil, "tailscale", "logout")
	})
}

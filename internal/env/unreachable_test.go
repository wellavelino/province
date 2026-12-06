package env

import (
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
)

// sshDown makes every exec on pve1 fail as ssh does when it cannot reach
// the host (exit 255), while the API still lists the guest running.
func sshDown(r *rig) {
	r.hosts["pve1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "pve1 Exec") {
			return &run.ExitError{Cmd: "ssh pve1 pct exec 105", Code: 255, Stderr: "ssh: connect to host pve1 port 22: Connection refused"}
		}
		return nil
	}
}

// With the host's SSH down, expose, unexpose and provision change nothing
// and say so: Preflight (exit 2), as when they asked `pct status` first.
func TestUnreachableHostIsPreflight(t *testing.T) {
	for name, op := range map[string]func(r *rig) error{
		"expose":    func(r *rig) error { _, err := r.m.Expose(ctx, "demo", 3000); return err },
		"unexpose":  func(r *rig) error { _, err := r.m.Unexpose(ctx, "demo"); return err },
		"provision": func(r *rig) error { _, err := r.m.Provision(ctx, "demo", "base"); return err },
	} {
		r := newRig(t)
		withRecipes(r)
		bootstrapped(t, r)
		sshDown(r)
		err := op(r)
		if errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "nothing changed") {
			t.Errorf("%s: kind %v, err = %v", name, errs.KindOf(err), err)
		}
		if md := r.metadata(t, "demo"); md.ExposePort != 0 || md.Recipe != "" {
			t.Errorf("%s: record changed: %+v", name, md)
		}
	}
}

// A command that ran in the guest and failed is not a reach failure.
func TestGuestCommandFailureIsNotPreflight(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.hosts["pve1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "pve1 Exec") {
			return &run.ExitError{Cmd: "ssh pve1 pct exec 105", Code: 1, Stderr: "no such command"}
		}
		return nil
	}
	if _, err := r.m.Expose(ctx, "demo", 3000); errs.KindOf(err) != errs.Failed {
		t.Fatalf("kind %v, err = %v", errs.KindOf(err), err)
	}
}

// Destroy carries on past an unreachable guest with a warning.
func TestDestroyUnreachableGuestWarnsAndDestroys(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	sshDown(r)
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Destroyed || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "tailscale logout in demo failed") {
		t.Fatalf("res = %+v", res)
	}
	if exists(r, "demo") {
		t.Fatal("state dir kept")
	}
}

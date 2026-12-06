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

// With the host's SSH down, expose, unexpose and provision stop at the
// reach probe, before any change: Preflight (exit 2), as when they asked
// `pct status` first.
func TestUnreachableHostIsPreflight(t *testing.T) {
	for name, op := range map[string]func(r *rig) error{
		"expose":    func(r *rig) error { _, err := r.m.Expose(ctx, "demo", 8080); return err },
		"unexpose":  func(r *rig) error { _, err := r.m.Unexpose(ctx, "demo"); return err },
		"provision": func(r *rig) error { _, err := r.m.Provision(ctx, "demo", "base"); return err },
	} {
		r := newRig(t)
		withRecipes(r)
		published(t, r)
		sshDown(r)
		err := op(r)
		if errs.KindOf(err) != errs.Preflight {
			t.Errorf("%s: kind %v, err = %v", name, errs.KindOf(err), err)
		}
		if calls := r.hosts["pve1"].Calls(); len(calls) != 1 || calls[0] != "pve1 Exec 105 true" {
			t.Errorf("%s: calls = %v, want only the reach probe", name, calls)
		}
		if md := r.metadata(t, "demo"); md.ExposePort != 3000 || md.PublicURL != demoURL || md.Recipe != "" {
			t.Errorf("%s: record changed: %+v", name, md)
		}
	}
}

// A command that ran in the guest and failed is not a reach failure.
func TestGuestCommandFailureIsNotPreflight(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.hosts["pve1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "pve1 Exec") && call != "pve1 Exec 105 true" {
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

// published seeds demo bootstrapped, running and published on port 3000.
func published(t *testing.T, r *rig) {
	t.Helper()
	bootstrapped(t, r)
	md := r.metadata(t, "demo")
	md.ExposePort, md.PublicURL = 3000, demoURL
	if err := r.m.writeMetadata(r.dir("demo"), md); err != nil {
		t.Fatal(err)
	}
}

// Once the probe reached the guest, a later exec that fails, even with
// ssh's 255 (a dropped connection, or a recipe line exiting 255), may
// have changed something: Failed (exit 1), never Preflight.
func TestFailureAfterTheProbeIsFailed(t *testing.T) {
	for name, op := range map[string]func(r *rig) error{
		"unexpose":  func(r *rig) error { _, err := r.m.Unexpose(ctx, "demo"); return err },
		"provision": func(r *rig) error { _, err := r.m.Provision(ctx, "demo", "base"); return err },
	} {
		r := newRig(t)
		withRecipes(r)
		published(t, r)
		r.hosts["pve1"].Fail = func(call string) error {
			if strings.HasPrefix(call, "pve1 Exec") && call != "pve1 Exec 105 true" {
				return &run.ExitError{Cmd: "ssh pve1 pct exec 105", Code: 255, Stderr: "Connection to pve1 closed by remote host."}
			}
			return nil
		}
		err := op(r)
		if errs.KindOf(err) != errs.Failed || strings.Contains(err.Error(), "nothing changed") {
			t.Errorf("%s: kind %v, err = %v", name, errs.KindOf(err), err)
		}
		if md := r.metadata(t, "demo"); md.ExposePort != 3000 || md.PublicURL != demoURL || md.Recipe != "" {
			t.Errorf("%s: record = %+v", name, md)
		}
	}
}

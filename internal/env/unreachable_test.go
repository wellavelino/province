package env

import (
	"errors"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
)

func published(t *testing.T, r *rig) {
	t.Helper()
	bootstrapped(t, r)
	md := r.metadata(t, "demo")
	md.ExposePort, md.PublicURL = 3000, demoURL
	if err := r.m.writeMetadata(r.dir("demo"), md); err != nil {
		t.Fatal(err)
	}
}

// When the Incus remote does not answer Instances, expose, unexpose and
// provision fail at preflight (exit 2) without changing anything.
func TestUnreachableHostIsPreflight(t *testing.T) {
	for name, op := range map[string]func(r *rig) error{
		"expose":    func(r *rig) error { _, err := r.m.Expose(ctx, "demo", 8080); return err },
		"unexpose":  func(r *rig) error { _, err := r.m.Unexpose(ctx, "demo"); return err },
		"provision": func(r *rig) error { _, err := r.m.Provision(ctx, "demo", "base"); return err },
	} {
		r := newRig(t)
		withRecipes(r)
		published(t, r)
		r.incus["box1"].Fail = func(call string) error {
			if call == "box1 Instances" {
				return errors.New("connection refused")
			}
			return nil
		}
		err := op(r)
		if errs.KindOf(err) != errs.Preflight {
			t.Errorf("%s: kind %v, err = %v", name, errs.KindOf(err), err)
		}
		if md := r.metadata(t, "demo"); md.ExposePort != 3000 || md.PublicURL != demoURL || md.Recipe != "" {
			t.Errorf("%s: record changed: %+v", name, md)
		}
	}
}

// A command that ran in the guest and failed is Failed (exit 1), not Preflight.
func TestGuestCommandFailureIsNotPreflight(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.incus["box1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "box1 Exec") {
			return &run.ExitError{Cmd: "incus exec box1:demo", Code: 1, Stderr: "no such command"}
		}
		return nil
	}
	if _, err := r.m.Expose(ctx, "demo", 3000); errs.KindOf(err) != errs.Failed {
		t.Fatalf("kind %v, err = %v", errs.KindOf(err), err)
	}
}

// Destroy carries on past an unreachable guest exec with a warning.
func TestDestroyUnreachableGuestWarnsAndDestroys(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.incus["box1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "box1 Exec") {
			return errors.New("guest agent unreachable")
		}
		return nil
	}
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

package env

import (
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run/runtest"
)

const resetDone = "PROVINCE_IDENTITY_RESET=1\n"

// newForkRig is a virtax rig with env demo, machine m1, running. Its vx
// answers a fork of demo to copy, machine m2, whose identity script prints
// reset. Rules in first win.
func newForkRig(t *testing.T, reset string, first func(f *runtest.Fake)) (*rig, *runtest.Fake) {
	t.Helper()
	r, f := newVirtaxRig(t)
	if first != nil {
		first(f)
	}
	f.On(vx("machine capture m1"), runtest.Response{Stdout: `{"id":"p1"}`})
	f.On(vx("point get p1"), runtest.Response{Stdout: `{"disks":[{"name":"boot","disk":"frozen1"}]}`})
	f.On(vx("point"), runtest.Response{})
	f.On(vx("disk copy frozen1"), runtest.Response{Stdout: `{"id":"d2"}`})
	f.On(vx("machine create d2"), runtest.Response{Stdout: `{"id":"m2"}`})
	f.On(vx("machine exec m2 --no-terminal -- true"), runtest.Response{})
	f.Once(vx("machine exec m2 --no-terminal --input -- bash -s"), runtest.Response{Stdout: reset})
	f.On(vx("machine exec m2"), runtest.Response{Stdout: "PROVINCE_TS_IP=100.64.0.8\n"})
	f.On(vx("machine egress m2"), runtest.Response{})
	f.On(vx("machine stop m2"), runtest.Response{})
	f.On(vx("machine remove m2"), runtest.Response{})
	scriptVirtax(f)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	return r, f
}

func index(t *testing.T, cmds []string, prefix string) int {
	t.Helper()
	i := slices.IndexFunc(cmds, func(c string) bool { return strings.HasPrefix(c, prefix) })
	if i < 0 {
		t.Fatalf("no %q in:\n%s", prefix, strings.Join(cmds, "\n"))
	}
	return i
}

func TestForkOpensTheNetworkOnlyAfterTheReset(t *testing.T) {
	r, f := newForkRig(t, resetDone, nil)
	before := *r.metadata(t, "demo")
	res, err := r.m.Fork(ctx, "demo", "copy")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusBootstrapped || res.TailscaleIP != "100.64.0.8" || res.SSH != "ssh dev@copy" {
		t.Fatalf("result = %+v", res)
	}
	cmds := f.Commands()
	create := index(t, cmds, "vx machine create d2")
	if want := "vx machine create d2 --point p1 --name copy --label province-env=copy --net eth0=n1 --known-as eth0=copy --egress eth0=none --json"; cmds[create] != want {
		t.Fatalf("create = %s\nwant %s", cmds[create], want)
	}
	reset := index(t, cmds, "vx machine exec m2 --no-terminal --input")
	open := index(t, cmds, "vx machine egress m2 eth0 --all")
	if create >= reset || reset >= open {
		t.Fatalf("order: create %d, reset %d, open %d", create, reset, open)
	}
	for _, c := range f.Calls()[:open] {
		if strings.HasPrefix(c.String(), "vx machine exec m2") && strings.Contains(c.Stdin, authKey) {
			t.Fatal("the auth key went to a copy that still had the original's identity")
		}
	}
	index(t, cmds, "vx point remove p1")
	md := r.metadata(t, "copy")
	if md.Instance != "m2" || md.Status != StatusBootstrapped || md.CPU != before.CPU || md.Protected {
		t.Fatalf("copy = %+v", md)
	}
	if after := *r.metadata(t, "demo"); !reflect.DeepEqual(after, before) {
		t.Fatalf("the original's record changed: %+v", after)
	}
}

// A copy whose identity is not confirmed gone never gets the network: it is
// deleted, nothing is recorded, and the original is not touched.
func TestForkDeletesACopyThatWasNotReset(t *testing.T) {
	for name, tc := range map[string]struct {
		reset string
		first func(f *runtest.Fake)
	}{
		"no confirmation": {reset: ""},
		"script failed": {first: func(f *runtest.Fake) {
			f.On(vx("machine exec m2 --no-terminal --input"), runtest.Response{Code: 1})
		}},
		"egress refused": {reset: resetDone, first: func(f *runtest.Fake) {
			f.On(vx("machine egress m2"), runtest.Response{Code: 4})
		}},
	} {
		r, f := newForkRig(t, tc.reset, tc.first)
		_, err := r.m.Fork(ctx, "demo", "copy")
		if errs.KindOf(err) != errs.Failed || !strings.Contains(err.Error(), "province env fork demo copy") {
			t.Errorf("%s: err = %v", name, err)
		}
		cmds := f.Commands()
		index(t, cmds, "vx machine remove m2 --disks boot")
		index(t, cmds, "vx point remove p1")
		for _, c := range cmds {
			if strings.HasPrefix(c, "vx machine stop m1") || strings.HasPrefix(c, "vx machine remove m1") {
				t.Errorf("%s: touched the original: %s", name, c)
			}
			if tc.first == nil && strings.HasPrefix(c, "vx machine egress") {
				t.Errorf("%s: opened the network: %s", name, c)
			}
		}
		if _, err := os.Stat(r.dir("copy")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the copy was recorded", name)
		}
	}
}

func TestForkRemovesWhatItMadeBeforeTheMachine(t *testing.T) {
	r, f := newForkRig(t, resetDone, func(f *runtest.Fake) {
		f.On(vx("machine create d2"), runtest.Response{Code: 5})
		f.On(vx("machine list --disk d2"), runtest.Response{Stdout: `{"machines":[]}`})
	})
	if _, err := r.m.Fork(ctx, "demo", "copy"); errs.KindOf(err) != errs.Failed {
		t.Fatalf("err = %v", err)
	}
	index(t, f.Commands(), "vx disk remove d2")
	if slices.Contains(f.Commands(), "vx machine remove m1 --disks boot") {
		t.Fatal("removed the original")
	}
	index(t, f.Commands(), "vx point remove p1")
}

// The cluster made the copy, but its id never arrived: the copy still holds
// the original's login, so it must not stay.
func TestForkDeletesACopyWhoseIDWasLost(t *testing.T) {
	r, f := newForkRig(t, resetDone, func(f *runtest.Fake) {
		f.On(vx("machine create d2"), runtest.Response{Code: 130})
		f.On(vx("machine list --disk d2"), runtest.Response{Stdout: `{"machines":[{"id":"m2","phase":"running"}]}`})
	})
	if _, err := r.m.Fork(ctx, "demo", "copy"); errs.KindOf(err) != errs.Failed {
		t.Fatalf("err = %v", err)
	}
	index(t, f.Commands(), "vx machine remove m2 --disks boot")
}

func TestForkRefusals(t *testing.T) {
	r, f := newForkRig(t, resetDone, nil)
	n := len(f.Calls())
	for _, c := range []struct{ from, name, want string }{
		{"demo", "demo", "needs a new name"},
		{"demo", "Bad_Name", "Bad_Name"},
		{"nope", "copy", "not found"},
	} {
		if _, err := r.m.Fork(ctx, c.from, c.name); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), c.want) {
			t.Errorf("fork %s %s: err = %v", c.from, c.name, err)
		}
	}
	r.m.Secrets.AuthKey = ""
	if _, err := r.m.Fork(ctx, "demo", "copy"); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "TS_AUTHKEY") {
		t.Errorf("no key: err = %v", err)
	}
	r.m.Secrets.AuthKey = authKey
	if len(f.Calls()) != n {
		t.Errorf("calls = %v", f.Commands()[n:])
	}
	if _, err := r.m.Fork(ctx, "demo", "copy"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Fork(ctx, "demo", "copy"); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("existing name: err = %v", err)
	}
	ir := newRig(t)
	if _, err := ir.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := ir.m.Fork(ctx, "demo", "copy"); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "only envs on virtax hosts") {
		t.Errorf("incus: err = %v", err)
	}
}

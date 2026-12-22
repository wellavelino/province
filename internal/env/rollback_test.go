package env

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run/runtest"
)

const (
	onlyM1      = `{"machines":[{"id":"m1","phase":"running"}]}`
	m1Stopped   = `{"machines":[{"id":"m1","phase":"stopped","labels":{"province-env":"demo"}},{"id":"m2","phase":"running","labels":{"province-env":"demo"}}]}`
	bothStopped = `{"machines":[{"id":"m1","phase":"stopped","labels":{"province-env":"demo"}},{"id":"m2","phase":"stopped","labels":{"province-env":"demo"}}]}`
	m1Running   = `{"machines":[{"id":"m1","phase":"running","labels":{"province-env":"demo"}},{"id":"m2","phase":"running","labels":{"province-env":"demo"}}]}`
)

// newRollbackRig is a virtax rig with env demo on machine m1 and a snapshot,
// point p1. A rollback starts m2. Once it has begun, the machine list is
// during. Rules in first win.
func newRollbackRig(t *testing.T, during string, first func(f *runtest.Fake)) (*rig, *runtest.Fake) {
	t.Helper()
	r, f := newVirtaxRig(t)
	if first != nil {
		first(f)
	}
	f.Once(vx("machine list --label"), runtest.Response{Stdout: `{"machines":[]}`}) // create
	f.On(vx("machine list --label"), runtest.Response{Stdout: onlyM1})
	f.Once(vx("machine list --json"), runtest.Response{Stdout: virtaxList}) // snapshot
	f.Once(vx("machine list --json"), runtest.Response{Stdout: virtaxList}) // rollback's check
	f.On(vx("machine list --json"), runtest.Response{Stdout: during})
	f.On(vx("machine capture m1"), runtest.Response{Stdout: `{"id":"p1"}`})
	f.On(vx("point get p1"), runtest.Response{Stdout: `{"disks":[{"name":"boot","disk":"frozen1"}]}`})
	f.On(vx("point"), runtest.Response{})
	f.On(vx("disk copy frozen1"), runtest.Response{Stdout: `{"id":"d2"}`})
	f.On(vx("machine create d2"), runtest.Response{Stdout: `{"id":"m2"}`})
	f.On(vx("machine exec m2"), runtest.Response{Stdout: "PROVINCE_TS_IP=100.64.0.7\n"})
	f.On(vx("machine egress m2"), runtest.Response{})
	f.On(vx("machine start m1"), runtest.Response{})
	f.On(vx("machine stop m2"), runtest.Response{})
	f.On(vx("machine remove m2"), runtest.Response{})
	scriptVirtax(f)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.TakeSnapshot(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if s := r.metadata(t, "demo").Snapshot; s == nil || s.Point != "p1" || !s.TakenAt.Equal(fixedNow) {
		t.Fatalf("snapshot = %+v", s)
	}
	return r, f
}

func TestRollbackSwapsMachines(t *testing.T) {
	r, f := newRollbackRig(t, m1Stopped, nil)
	res, err := r.m.Rollback(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if res.Instance != "m2" || len(res.Warnings) != 0 {
		t.Fatalf("result = %+v", res)
	}
	cmds := f.Commands()
	create := index(t, cmds, "vx machine create d2 --point p1 --name demo --label province-env=demo --net eth0=n1 --known-as eth0=demo --egress eth0=none")
	stop := index(t, cmds, "vx machine stop m1")
	open := index(t, cmds, "vx machine egress m2 eth0 --all")
	remove := index(t, cmds, "vx machine remove m1 --disks boot")
	if create >= stop || stop >= open || open >= remove {
		t.Fatalf("order: create %d, stop %d, open %d, remove %d", create, stop, open, remove)
	}
	md := r.metadata(t, "demo")
	if md.Instance != "m2" || md.TailscaleIP != "100.64.0.7" || md.Snapshot == nil {
		t.Fatalf("metadata = %+v", md)
	}
	if slices.Contains(cmds, "vx point remove p1") {
		t.Fatal("the snapshot is gone: a second rollback is impossible")
	}
}

// Both machines hold one Tailscale login. While the old one is not seen to be
// off, the replacement never gets the network.
func TestRollbackNeverRunsBothOnline(t *testing.T) {
	r, f := newRollbackRig(t, m1Running, nil)
	_, err := r.m.Rollback(ctx, "demo")
	if errs.KindOf(err) != errs.Failed || !strings.Contains(err.Error(), "was not rolled back") {
		t.Fatalf("err = %v", err)
	}
	cmds := f.Commands()
	index(t, cmds, "vx machine remove m2 --disks boot")
	for _, c := range cmds {
		for _, bad := range []string{"vx machine egress", "vx machine remove m1", "vx machine start"} {
			if strings.HasPrefix(c, bad) {
				t.Errorf("ran %s", c)
			}
		}
	}
	if md := r.metadata(t, "demo"); md.Instance != "m1" {
		t.Fatalf("instance = %s", md.Instance)
	}
}

func TestRollbackStartsTheOldMachineAgain(t *testing.T) {
	r, f := newRollbackRig(t, m1Stopped, func(f *runtest.Fake) {
		f.On(vx("machine egress m2"), runtest.Response{Code: 4})
	})
	if _, err := r.m.Rollback(ctx, "demo"); errs.KindOf(err) != errs.Failed {
		t.Fatalf("err = %v", err)
	}
	cmds := f.Commands()
	if remove, start := index(t, cmds, "vx machine remove m2"), index(t, cmds, "vx machine start m1"); start < remove {
		t.Fatalf("started the old machine at %d, before the copy was removed at %d", start, remove)
	}
	if md := r.metadata(t, "demo"); md.Instance != "m1" {
		t.Fatalf("instance = %s", md.Instance)
	}
}

// The cluster goes away in the middle: the new machine may be online, so the
// old one stays off. The record knows both, and a re-run or a destroy cleans
// up without touching a machine by hand.
func TestRollbackCutOffIsFinishedByARerun(t *testing.T) {
	for _, finish := range []string{"rollback", "destroy"} {
		r, f := newRollbackRig(t, bothStopped, func(f *runtest.Fake) {
			f.Once(vx("machine create d2"), runtest.Response{Stdout: `{"id":"m2"}`})
			f.On(vx("machine create d2"), runtest.Response{Stdout: `{"id":"m3"}`})
			f.Once(vx("machine egress m2"), runtest.Response{Code: 7})
			f.Once(vx("machine remove m2"), runtest.Response{Code: 7})
			f.On(vx("machine exec m3"), runtest.Response{Stdout: "PROVINCE_TS_IP=100.64.0.7\n"})
			f.On(vx("machine egress m3"), runtest.Response{})
		})
		_, err := r.m.Rollback(ctx, "demo")
		if err == nil || !strings.Contains(err.Error(), "re-run `province env rollback demo --yes`") {
			t.Fatalf("err = %v", err)
		}
		if md := r.metadata(t, "demo"); md.Instance != "m2" || !slices.Equal(md.Extra, []string{"m1"}) {
			t.Fatalf("record = %+v", md)
		}
		for _, c := range f.Commands() {
			if strings.HasPrefix(c, "vx machine start") || strings.HasPrefix(c, "vx machine remove m1") {
				t.Fatalf("ran %s", c)
			}
		}
		n := len(f.Commands())
		if finish == "destroy" {
			if _, err := r.m.Destroy(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := r.m.Rollback(ctx, "demo"); err != nil {
				t.Fatal(err)
			}
			if md := r.metadata(t, "demo"); md.Instance != "m3" || len(md.Extra) != 0 {
				t.Fatalf("record = %+v", md)
			}
		}
		cmds := f.Commands()[n:]
		index(t, cmds, "vx machine remove m1 --disks boot")
		index(t, cmds, "vx machine remove m2 --disks boot")
	}
}

// The cluster goes away before the old machine is seen off: that one stays the
// env's, and the copy is recorded, so a destroy removes both.
func TestRollbackCutOffBeforeTheSwap(t *testing.T) {
	r, f := newRollbackRig(t, m1Running, func(f *runtest.Fake) {
		f.Once(vx("machine remove m2"), runtest.Response{Code: 7})
	})
	if _, err := r.m.Rollback(ctx, "demo"); errs.KindOf(err) != errs.Failed {
		t.Fatalf("err = %v", err)
	}
	if md := r.metadata(t, "demo"); md.Instance != "m1" || !slices.Equal(md.Extra, []string{"m2"}) {
		t.Fatalf("record = %+v", md)
	}
	n := len(f.Commands())
	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	cmds := f.Commands()[n:]
	index(t, cmds, "vx machine remove m1 --disks boot")
	index(t, cmds, "vx machine remove m2 --disks boot")
}

// Without a record of the new machine the old one stays the env's.
func TestRollbackFailedWriteKeepsTheOldMachine(t *testing.T) {
	r, f := newRollbackRig(t, m1Stopped, nil)
	dir := r.dir("demo")
	f.OnCall = func(c runtest.Call) {
		if strings.HasPrefix(c.String(), "vx machine stop m1") {
			if err := os.Rename(dir, dir+".away"); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := r.m.Rollback(ctx, "demo"); errs.KindOf(err) != errs.Failed {
		t.Fatalf("err = %v", err)
	}
	cmds := f.Commands()
	index(t, cmds, "vx machine remove m2")
	index(t, cmds, "vx machine start m1")
	if slices.Contains(cmds, "vx machine egress m2 eth0 --all") {
		t.Fatal("opened the network of an unrecorded machine")
	}
}

// The record names the new machine before that one can go online.
func TestRollbackRecordsBeforeOpeningTheNetwork(t *testing.T) {
	r, f := newRollbackRig(t, m1Stopped, nil)
	at := ""
	f.OnCall = func(c runtest.Call) {
		if strings.HasPrefix(c.String(), "vx machine egress") {
			if md, err := readMetadata(r.dir("demo")); err == nil {
				at = md.Instance
			}
		}
	}
	if _, err := r.m.Rollback(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if at != "m2" {
		t.Fatalf("recorded instance when the network opened = %q", at)
	}
}

func TestDestroyNamesAnotherMachineOfTheEnv(t *testing.T) {
	r, _ := newRollbackRig(t, virtaxList, func(f *runtest.Fake) {
		f.Once(vx("machine list --label"), runtest.Response{Stdout: `{"machines":[]}`})
		f.On(vx("machine list --label"), runtest.Response{Stdout: `{"machines":[{"id":"m9"}]}`})
	})
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(res.Warnings, func(w string) bool { return strings.Contains(w, "vx machine stop m9") }) {
		t.Fatalf("warnings = %q", res.Warnings)
	}
}

func TestRollbackRefusals(t *testing.T) {
	r, f := newVirtaxRig(t)
	scriptVirtax(f)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Rollback(ctx, "demo"); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "has no snapshot") {
		t.Errorf("no snapshot: err = %v", err)
	}

	r2, f2 := newRollbackRig(t, m1Stopped, func(f *runtest.Fake) {
		f.Once(vx("machine list --label"), runtest.Response{Stdout: `{"machines":[]}`})
		f.On(vx("machine list --label"), runtest.Response{Stdout: `{"machines":[{"id":"m1"},{"id":"m9"}]}`})
	})
	if _, err := r2.m.Rollback(ctx, "demo"); errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "m9") {
		t.Errorf("leftover: err = %v", err)
	}
	if slices.ContainsFunc(f2.Commands(), func(c string) bool { return strings.HasPrefix(c, "vx disk copy") }) {
		t.Error("copied beside a leftover")
	}

	ir := newRig(t)
	if _, err := ir.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	for what, call := range map[string]func() error{
		"snapshot": func() error { _, err := ir.m.TakeSnapshot(ctx, "demo"); return err },
		"rollback": func() error { _, err := ir.m.Rollback(ctx, "demo"); return err },
	} {
		if err := call(); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "only on virtax hosts") {
			t.Errorf("incus %s: err = %v", what, err)
		}
	}
}

func TestSnapshotReplacesAndDestroyRemovesIt(t *testing.T) {
	r, f := newRollbackRig(t, virtaxList, func(f *runtest.Fake) {
		f.Once(vx("machine capture m1"), runtest.Response{Stdout: `{"id":"p1"}`})
		f.Once(vx("machine capture m1"), runtest.Response{Stdout: `{"id":"p2"}`})
	})
	if _, err := r.m.TakeSnapshot(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	index(t, f.Commands(), "vx point remove p1")
	if s := r.metadata(t, "demo").Snapshot; s.Point != "p2" {
		t.Fatalf("snapshot = %+v", s)
	}
	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	index(t, f.Commands(), "vx point remove p2")
}

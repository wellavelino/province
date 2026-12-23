package env

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/door"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/run/runtest"
	"github.com/wellavelino/province/internal/virtax"
)

// newGroupRig is a virtax rig with envs app (machine m1) and db (m2) running.
// Its vx copies them to c1 (network w1, machines a1 and b1) and c2 (w2, a2 and
// b2). Rules in first win.
func newGroupRig(t *testing.T, first func(f *runtest.Fake)) (*rig, *runtest.Fake) {
	t.Helper()
	r, f := newVirtaxRig(t)
	// vx runs several times at once here, and r.log takes one writer.
	r.m.Virtax = func(config.Host) *virtax.Client { return &virtax.Client{Runner: f, Log: io.Discard} }
	if first != nil {
		first(f)
	}
	made := func(cmd, id string) { f.On(vx(cmd), runtest.Response{Stdout: `{"id":"` + id + `"}`}) }
	made("disk from-image debian:13 --name app-boot", "d1")
	made("disk from-image debian:13 --name db-boot", "d2")
	made("machine create d1", "m1")
	made("machine create d2", "m2")
	made("machine capture m1", "p1")
	made("machine capture m2", "p2")
	f.On(vx("point get p1"), runtest.Response{Stdout: `{"disks":[{"name":"boot","disk":"f1"}]}`})
	f.On(vx("point get p2"), runtest.Response{Stdout: `{"disks":[{"name":"boot","disk":"f2"}]}`})
	for _, n := range []string{"1", "2"} {
		made("network create --name province-c"+n, "w"+n)
		made("disk copy f1 --name c"+n+"-app-boot", "da"+n)
		made("disk copy f2 --name c"+n+"-db-boot", "db"+n)
		made("machine create da"+n, "a"+n)
		made("machine create db"+n, "b"+n)
	}
	f.On(vx("machine list --label"), runtest.Response{Stdout: `{"machines":[]}`})
	machine := func(id, name, label, address string) string {
		return `{"id":"` + id + `","name":"` + name + `","phase":"running","labels":{"province-env":"` + label + `"},"shape":{"devices":[
			{"disk":"d","kind":"block","name":"boot"},{"address":"` + address + `","kind":"net","name":"eth0"}]}}`
	}
	f.On(vx("machine list"), runtest.Response{Stdout: `{"machines":[` + strings.Join([]string{
		machine("m1", "app", "app", "10.64.0.2"), machine("m2", "db", "db", "10.64.0.3"),
		machine("a1", "c1-app", "c1.app", "10.64.1.2"), machine("b1", "c1-db", "c1.db", "10.64.1.3"),
		machine("a2", "c2-app", "c2.app", "10.64.2.2"), machine("b2", "c2-db", "c2.db", "10.64.2.3"),
	}, ",") + `]}`})
	f.On(vx("disk list"), runtest.Response{Stdout: `{"disks":[]}`})
	f.On(vx("machine exec"), runtest.Response{Stdout: "PROVINCE_TS_IP=100.64.0.7\n"})
	for _, cmd := range []string{"network", "disk", "point", "machine pause", "machine resume", "machine stop", "machine remove"} {
		f.On(vx(cmd), runtest.Response{})
	}
	for _, name := range []string{"app", "db"} {
		if _, err := r.m.Create(ctx, CreateOpts{Name: name, Apply: true}); err != nil {
			t.Fatal(err)
		}
	}
	return r, f
}

// last is the index of the last command with prefix.
func last(t *testing.T, cmds []string, prefix string) int {
	t.Helper()
	index(t, cmds, prefix)
	for i := len(cmds) - 1; ; i-- {
		if strings.HasPrefix(cmds[i], prefix) {
			return i
		}
	}
}

func mustHave(t *testing.T, f *runtest.Fake, cmds ...string) {
	t.Helper()
	for _, c := range cmds {
		index(t, f.Commands(), "vx "+c)
	}
}

// untouched fails when a command stops or removes one of the envs' machines,
// or gives any machine internet access.
func untouched(t *testing.T, f *runtest.Fake) {
	t.Helper()
	for _, c := range f.Commands() {
		for _, bad := range []string{"machine stop m", "machine remove m", "machine egress"} {
			if strings.HasPrefix(c, "vx "+bad) {
				t.Errorf("ran %s", c)
			}
		}
	}
}

func TestGroupFork(t *testing.T) {
	r, f := newGroupRig(t, nil)
	res, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1", "c2"})
	if err != nil {
		t.Fatal(err)
	}
	untouched(t, f)
	cmds := f.Commands()
	// All stand still before the first capture, and run again only after the
	// last one, but before the slow wait.
	paused, first, captured := last(t, cmds, "vx machine pause"), index(t, cmds, "vx machine capture"), last(t, cmds, "vx machine capture")
	resumed, waited := index(t, cmds, "vx machine resume"), index(t, cmds, "vx point wait")
	if paused >= first || captured >= resumed || last(t, cmds, "vx machine resume") >= waited {
		t.Fatalf("order:\n%s", strings.Join(cmds, "\n"))
	}
	mustHave(t, f,
		"machine create da1 --point p1 --name c1-app --label province-env=c1.app --net eth0=w1 --known-as eth0=app --egress eth0=none --json",
		"machine create db2 --point p2 --name c2-db --label province-env=c2.db --net eth0=w2 --known-as eth0=db --egress eth0=none --json",
		"point remove p1", "point remove p2")
	if n := strings.Count(strings.Join(cmds, "\n"), "vx machine pause"); n != 2 {
		t.Fatalf("%d pauses for two envs", n)
	}
	if len(res.Copies) != 2 || len(res.PausedMs) != 2 || !res.TakenAt.Equal(fixedNow) || res.Host != "box1" {
		t.Fatalf("result = %+v", res)
	}
	g, err := r.m.GroupShow("c2")
	if err != nil || !g.Ready || g.Network != "w2" || len(g.Points) != 0 ||
		!slices.Equal(g.Machines, []GroupMachine{{Env: "app", Instance: "a2"}, {Env: "db", Instance: "b2"}}) {
		t.Fatalf("record = %+v, %v", g, err)
	}
	if list, err := r.m.GroupList(); err != nil || len(list) != 2 || list[0].Name != "c1" {
		t.Fatalf("list = %v, %v", list, err)
	}
	if views, err := r.m.List(ctx); err != nil || len(views) != 2 {
		t.Fatalf("env list = %v, %v", views, err)
	}

	if err := r.m.GroupExec(ctx, "c2", "db", strings.NewReader("in"), io.Discard, io.Discard, "psql"); err != nil {
		t.Fatal(err)
	}
	mustHave(t, f, "machine exec b2 --no-terminal --input -- psql")

	if _, err := r.m.GroupDestroy(ctx, []string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}
	untouched(t, f)
	cmds = f.Commands()
	for _, id := range []string{"a1", "b1"} {
		if index(t, cmds, "vx machine remove "+id+" --disks boot") > index(t, cmds, "vx network remove w1") {
			t.Error("removed the network before its machines")
		}
	}
	mustHave(t, f, "machine remove a2 --disks boot", "machine remove b2 --disks boot", "network remove w2")
	if list, err := r.m.GroupList(); err != nil || len(list) != 0 {
		t.Fatalf("list after destroy = %v, %v", list, err)
	}
}

// Whatever fails, the envs run again and nothing of the copies stays.
func TestGroupForkFailures(t *testing.T) {
	fail := runtest.Response{Code: 5}
	for name, tc := range map[string]struct {
		cmd  string
		want []string // commands of the cleanup
	}{
		"network": {"network create --name province-c2", []string{"network remove w1"}},
		"pause":   {"machine pause m2", []string{"machine resume m1 ", "machine resume m2 ", "network remove w1", "network remove w2"}},
		"capture": {"machine capture m2", []string{"machine resume m1 ", "machine resume m2 ", "point remove p1", "network remove w1"}},
		"save":    {"point wait p2", []string{"machine resume m1 ", "point remove p1", "point remove p2", "network remove w1"}},
		"start":   {"machine create db2", []string{"disk remove db2", "machine remove a1", "machine remove b1", "machine remove a2", "network remove w2", "point remove p1"}},
	} {
		t.Run(name, func(t *testing.T) {
			r, f := newGroupRig(t, func(f *runtest.Fake) {
				f.On(vx(tc.cmd), fail)
				f.On(vx("machine list --disk"), runtest.Response{Stdout: `{"machines":[]}`})
			})
			if _, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1", "c2"}); errs.KindOf(err) != errs.Failed {
				t.Fatalf("err = %v", err)
			}
			mustHave(t, f, tc.want...)
			untouched(t, f)
			if list, err := r.m.GroupList(); err != nil || len(list) != 0 {
				t.Fatalf("list = %v, %v", list, err)
			}
		})
	}
}

// A Ctrl-C while the envs stand still ends the fork only once they run again.
func TestGroupForkCanceledWhilePaused(t *testing.T) {
	r, f := newGroupRig(t, nil)
	canceled, cancel := context.WithCancel(ctx)
	defer cancel()
	f.OnCall = func(c runtest.Call) {
		if strings.HasPrefix(c.String(), "vx machine pause") {
			cancel()
		}
	}
	if _, err := r.m.GroupFork(canceled, []string{"app", "db"}, []string{"c1"}); err == nil {
		t.Fatal("no error")
	}
	mustHave(t, f, "machine resume m1 ", "machine resume m2 ", "point remove p1", "point remove p2", "network remove w1")
	untouched(t, f)
}

// hangsAt lets the vx command hang until province gives it up.
type hangsAt struct {
	run.Runner
	cmd string
}

func (r hangsAt) Run(ctx context.Context, c run.Cmd) error {
	if strings.HasPrefix(c.String(), "vx "+r.cmd) {
		<-ctx.Done()
		return ctx.Err()
	}
	return r.Runner.Run(ctx, c)
}

// A pause or capture that hangs must not keep the envs standing still.
func TestGroupForkGivesUpAHangingFreeze(t *testing.T) {
	defer func(d time.Duration) { freezeTimeout = d }(freezeTimeout)
	freezeTimeout = 50 * time.Millisecond
	for _, cmd := range []string{"machine pause m2", "machine capture m2"} {
		t.Run(cmd, func(t *testing.T) {
			r, f := newGroupRig(t, nil)
			r.m.Virtax = func(config.Host) *virtax.Client {
				return &virtax.Client{Runner: hangsAt{f, cmd}, Log: io.Discard}
			}
			began := time.Now()
			_, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"})
			if err == nil || !strings.Contains(err.Error(), "took longer than 50ms") {
				t.Fatalf("err = %v", err)
			}
			if d := time.Since(began); d > 20*time.Second {
				t.Fatalf("gave up after %s", d)
			}
			mustHave(t, f, "machine resume m1 ", "machine resume m2 ", "network remove w1")
			untouched(t, f)
		})
	}
}

// stderr is where vx's messages go with --verbose; a write to it while the
// envs stand still could end province there.
func TestGroupForkWritesNothingWhilePaused(t *testing.T) {
	const noise = "progress"
	r, f := newGroupRig(t, func(f *runtest.Fake) {
		f.On(vx("machine pause"), runtest.Response{Stderr: noise})
		f.On(vx("machine capture m1"), runtest.Response{Stdout: `{"id":"p1"}`, Stderr: noise})
		f.On(vx("machine resume"), runtest.Response{Stderr: noise})
	})
	r.m.Virtax = func(config.Host) *virtax.Client {
		return &virtax.Client{Runner: f, Log: writerFunc(func(p []byte) (int, error) {
			if string(p) == noise {
				t.Error("wrote to stderr while the envs stood still")
			}
			return len(p), nil
		})}
	}
	if _, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"}); err != nil {
		t.Fatal(err)
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

func TestGroupDestroyGoesOnPastAFailure(t *testing.T) {
	r, _ := newGroupRig(t, func(f *runtest.Fake) {
		f.On(vx("network remove w1"), runtest.Response{Code: 7})
	})
	if _, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}
	res, err := r.m.GroupDestroy(ctx, []string{"c1", "c2"})
	if errs.KindOf(err) != errs.Failed || !strings.Contains(err.Error(), "copy c1") || !slices.Equal(res.Destroyed, []string{"c2"}) {
		t.Fatalf("%+v, %v", res, err)
	}
}

func TestResume(t *testing.T) {
	for phase, tries := range map[string]int{"running": 1, "paused": resumeTries} {
		r, f := newVirtaxRig(t)
		r.m.Sleep = func(context.Context, time.Duration) error { return nil }
		f.On(vx("machine resume m2 --wait"), runtest.Response{Code: 4})
		f.On(vx("machine list"), runtest.Response{Stdout: `{"machines":[{"id":"m2","phase":"` + phase + `"}]}`})
		err := r.m.resume(ctx, r.m.Virtax(r.m.Cfg.Hosts[0]), &Metadata{Name: "db", Instance: "m2"})
		if n := strings.Count(strings.Join(f.Commands(), "\n"), "vx machine resume"); n != tries {
			t.Errorf("%s: %d tries", phase, n)
		}
		if phase == "running" && err != nil || phase == "paused" && (err == nil || !strings.Contains(err.Error(), "run `vx machine resume m2`")) {
			t.Errorf("%s: err = %v", phase, err)
		}
	}
}

// What cannot be removed stays on record, and group destroy finishes it.
func TestGroupDestroyFinishesACutOffFork(t *testing.T) {
	r, f := newGroupRig(t, func(f *runtest.Fake) {
		f.On(vx("point wait p1"), runtest.Response{Code: 7})
		f.Once(vx("network remove w1"), runtest.Response{Code: 7})
	})
	_, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"})
	if err == nil || !strings.Contains(err.Error(), "province group destroy c1 --yes") {
		t.Fatalf("err = %v", err)
	}
	if g, err := r.m.GroupShow("c1"); err != nil || g.Ready || g.Network != "w1" {
		t.Fatalf("record = %+v, %v", g, err)
	}
	if err := r.m.GroupExec(ctx, "c1", "db", nil, nil, nil, "true"); errs.KindOf(err) != errs.Refused {
		t.Fatalf("exec in a cut-off copy: %v", err)
	}
	if _, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"}); errs.KindOf(err) != errs.Refused {
		t.Fatalf("second fork: %v", err)
	}
	if _, err := r.m.GroupDestroy(ctx, []string{"c1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.GroupShow("c1"); errs.KindOf(err) != errs.Refused {
		t.Fatalf("still there: %v", err)
	}
	untouched(t, f)
}

func TestGroupRefusals(t *testing.T) {
	r, f := newGroupRig(t, nil)
	n := len(f.Calls())
	for _, c := range []struct {
		envs, names []string
		want        string
	}{
		{[]string{"app"}, nil, "at least one copy"},
		{nil, []string{"c1"}, "--env"},
		{[]string{"app", "app"}, []string{"c1"}, "twice"},
		{[]string{"app"}, []string{"c1", "c1"}, "twice"},
		{[]string{"app"}, []string{"../c1"}, "invalid name"},
		{[]string{"app"}, []string{strings.Repeat("c", 60)}, "invalid name"},
		{[]string{"nope"}, []string{"c1"}, "not found"},
	} {
		if _, err := r.m.GroupFork(ctx, c.envs, c.names); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v %v: err = %v", c.envs, c.names, err)
		}
	}
	if len(f.Calls()) != n {
		t.Errorf("calls = %v", f.Commands()[n:])
	}
	if _, err := r.m.GroupDestroy(ctx, []string{"app"}); errs.KindOf(err) != errs.Refused {
		t.Errorf("destroyed an env as a copy: %v", err)
	}
}

// noSSHD fails sessions at once, without reading their input.
type noSSHD struct{ run.Runner }

func (r noSSHD) Run(ctx context.Context, c run.Cmd) error {
	if c.OwnGroup {
		return &run.ExitError{Cmd: c.String(), Code: 1, Stderr: "no sshd"}
	}
	return r.Runner.Run(ctx, c)
}

func TestGroupDoorRefusesAndFails(t *testing.T) {
	r, f := newGroupRig(t, nil)
	if _, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}
	r.m.Virtax = func(config.Host) *virtax.Client { return &virtax.Client{Runner: noSSHD{f}, Log: io.Discard} }
	own := []door.Service{{Name: "db", Port: 5432, Target: "db:5432"}}
	if err := r.m.GroupDoor(ctx, []string{"c1"}, "app", own, nil, nil); err == nil || !strings.Contains(err.Error(), "machine db of its own") {
		t.Errorf("a door over the copy's own db: %v", err)
	}
	wiki := []door.Service{{Name: "wiki", Port: 80, Target: "wiki:80"}}
	err := r.m.GroupDoor(ctx, []string{"c1", "c2"}, "app", wiki, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "copy c") || strings.Contains(err.Error(), "sshd -i") {
		t.Errorf("a machine without sshd: %v", err)
	}
}

func TestGroupForkCheckAndHeld(t *testing.T) {
	r, f := newGroupRig(t, nil)
	n := len(verbs(f))
	if err := r.m.GroupForkCheck(ctx, []string{"app", "db"}, []string{"c1", "c2"}); err != nil {
		t.Fatal(err)
	}
	if err := r.m.GroupForkCheck(ctx, []string{"app", "nope"}, []string{"c1"}); errs.KindOf(err) != errs.Refused {
		t.Errorf("err = %v", err)
	}
	for _, c := range verbs(f)[n:] {
		if strings.Contains(c, "pause") || strings.Contains(c, "create") || strings.Contains(c, "capture") {
			t.Errorf("the check ran %s", c)
		}
	}
	if held, err := r.m.GroupHeld([]string{"c1", "c2"}); err != nil || len(held) != 0 {
		t.Errorf("held %v, %v", held, err)
	}
	if _, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"}); err != nil {
		t.Fatal(err)
	}
	if held, err := r.m.GroupHeld([]string{"c2", "c1"}); err != nil || !slices.Equal(held, []string{"c1"}) {
		t.Errorf("held %v, %v", held, err)
	}
}

func TestGroupOpen(t *testing.T) {
	const reset = "PROVINCE_IDENTITY_RESET=1\n"
	for name, tc := range map[string]struct {
		app, db runtest.Response // of the identity script
		egress  runtest.Response // of opening db
		err     string
	}{
		"opened":        {app: runtest.Response{Stdout: reset}, db: runtest.Response{Stdout: reset}},
		"not confirmed": {app: runtest.Response{Stdout: reset}, db: runtest.Response{Stdout: "?"}, err: "did not confirm"},
		"failed":        {app: runtest.Response{Stdout: reset}, db: runtest.Response{Stdout: reset, Code: 1}, err: "env db stays without"},
		"not opened":    {app: runtest.Response{Stdout: reset}, db: runtest.Response{Stdout: reset}, egress: runtest.Response{Code: 4}, err: "egress"},
	} {
		t.Run(name, func(t *testing.T) {
			r, f := newGroupRig(t, func(f *runtest.Fake) {
				f.On(vx("machine exec a1 --no-terminal --input -- bash -s"), tc.app)
				f.On(vx("machine exec b1 --no-terminal --input -- bash -s"), tc.db)
				f.On(vx("machine egress b1 eth0 --all"), tc.egress)
				f.On(vx("machine egress"), runtest.Response{})
			})
			if _, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1"}); err != nil {
				t.Fatal(err)
			}
			err := r.m.GroupOpen(ctx, []string{"c1"})
			g, serr := r.m.GroupShow("c1")
			if serr != nil {
				t.Fatal(serr)
			}
			cmds := f.Commands()
			ran := func(cmd string) bool { return slices.Contains(cmds, "vx "+cmd) }
			open := g.Machines[0].Internet || g.Machines[1].Internet
			switch {
			case tc.err == "":
				if err != nil || !open || index(t, cmds, "vx machine egress") < last(t, cmds, "vx machine exec b1") ||
					!ran("machine egress a1 eth0 --all") || !ran("machine egress b1 eth0 --all") {
					t.Fatalf("%v, %+v\n%s", err, g, strings.Join(cmds, "\n"))
				}
				// Once more opens them again, but the identity is gone already.
				if err := r.m.GroupOpen(ctx, []string{"c1"}); err != nil || slices.Contains(f.Commands()[len(cmds):], cmds[last(t, cmds, "vx machine exec b1")]) {
					t.Errorf("once more: %v, %q", err, f.Commands()[len(cmds):])
				}
			case err == nil || !strings.Contains(err.Error(), tc.err) || open:
				t.Fatalf("%v, %+v; want %q", err, g, tc.err)
			case tc.egress.Code == 0: // nothing may be opened
				if ran("machine egress a1 eth0 --all") {
					t.Error("one machine got internet access")
				}
			case !ran("machine egress a1 eth0 --none") || !ran("machine egress b1 eth0 --none"):
				t.Errorf("not closed again:\n%s", strings.Join(cmds, "\n"))
			}
		})
	}
}

func TestGroupForkReturnsWhatItCouldNotRemove(t *testing.T) {
	r, _ := newGroupRig(t, func(f *runtest.Fake) {
		f.On(vx("machine create db2"), runtest.Response{Code: 1}) // c2 fails
		f.On(vx("machine remove a1"), runtest.Response{Code: 1})  // and c1 stays
	})
	res, err := r.m.GroupFork(ctx, []string{"app", "db"}, []string{"c1", "c2"})
	if err == nil || res == nil || len(res.Copies) != 1 || res.Copies[0].Name != "c1" {
		t.Fatalf("%+v, %v", res, err)
	}
	if id, err := r.m.GroupID("c1"); err != nil || id != res.Copies[0].ID() {
		t.Errorf("id %q, %v; want %q", id, err, res.Copies[0].ID())
	}
	if id, err := r.m.GroupID("c2"); err != nil || id != "" {
		t.Errorf("c2 is still there: %q, %v", id, err)
	}
}

package env

import (
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run/runtest"
	"github.com/wellavelino/province/internal/virtax"
)

const virtaxList = `{"machines":[{"id":"m1","name":"demo","phase":"running","labels":{"province-env":"demo"}}]}`

// newVirtaxRig is newRig with box1 a virtax host whose vx is the returned fake.
func newVirtaxRig(t *testing.T) (*rig, *runtest.Fake) {
	t.Helper()
	r := newRig(t)
	r.m.Cfg.Hosts[0] = config.Host{Name: "box1", Backend: config.BackendVirtax, Network: "n1", Image: "debian:13"}
	r.m.Cfg.Defaults.Disk = 10
	f := &runtest.Fake{T: t}
	r.m.Virtax = func(config.Host) *virtax.Client { return &virtax.Client{Runner: f, Log: r.log} }
	return r, f
}

func vx(args string) []string { return strings.Fields("vx " + args) }

// scriptVirtax answers every call of a create and destroy that works. Rules
// added before it win.
func scriptVirtax(f *runtest.Fake) {
	f.On(vx("network get n1"), runtest.Response{Stdout: `{"id":"n1"}`})
	f.On(vx("disk list --label"), runtest.Response{Stdout: `{"disks":[]}`})
	f.On(vx("disk from-image"), runtest.Response{Stdout: `{"id":"d1"}`})
	f.On(vx("disk"), runtest.Response{})
	f.On(vx("machine create"), runtest.Response{Stdout: `{"id":"m1"}`})
	f.On(vx("machine list --label"), runtest.Response{Stdout: `{"machines":[]}`})
	f.On(vx("machine list"), runtest.Response{Stdout: virtaxList})
	f.On(vx("machine exec m1"), runtest.Response{Stdout: "PROVINCE_TS_IP=100.64.0.7\n"})
	f.On(vx("machine stop m1"), runtest.Response{})
	f.On(vx("machine remove m1"), runtest.Response{})
}

// verbs is each vx call's first two words, consecutive repeats dropped.
func verbs(f *runtest.Fake) []string {
	var out []string
	for _, c := range f.Calls() {
		out = append(out, strings.Join(c.Argv[1:3], " "))
	}
	return slices.Compact(out)
}

func TestVirtaxPlanIsReadOnly(t *testing.T) {
	r, f := newVirtaxRig(t)
	r.m.Cfg.Defaults.Disk = 4
	scriptVirtax(f)
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if got := verbs(f); !slices.Equal(got, []string{"network get", "machine list", "disk list"}) {
		t.Fatalf("calls = %v", got)
	}
	if !strings.Contains(res.Plan, "Create VM demo on box1 (virtax") || strings.Contains(res.Plan, "pool") {
		t.Fatalf("plan = %s", res.Plan)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "at least 10 GiB") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
}

func TestVirtaxCreateListDestroy(t *testing.T) {
	r, f := newVirtaxRig(t)
	scriptVirtax(f)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if got, want := verbs(f), []string{"network get", "machine list", "disk list", "disk from-image", "disk wait", "machine create", "machine exec"}; !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want %v", got, want)
	}
	for _, c := range f.Calls() {
		if strings.Contains(c.String(), authKey) {
			t.Fatalf("auth key in arguments: %s", c)
		}
	}
	calls := f.Calls()
	payload := calls[len(calls)-1].Stdin
	if !strings.Contains(payload, "TS_AUTHKEY="+authKey) || !strings.Contains(payload, "/usr/local/sbin/province-init") || !strings.Contains(payload, "P_TUN=userspace") {
		t.Fatal("bootstrap stdin lacks the key, the virtax prelude or userspace tun")
	}
	md := r.metadata(t, "demo")
	if md.Status != StatusBootstrapped || md.Instance != "m1" || md.Backend != config.BackendVirtax || md.Kind != KindVM {
		t.Fatalf("metadata = %+v", md)
	}

	views, err := r.m.List(ctx)
	if err != nil || len(views) != 1 || views[0].LiveStatus != "running" {
		t.Fatalf("list = %+v, %v", views, err)
	}

	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if got := verbs(f); !slices.Equal(got[len(got)-3:], []string{"machine stop", "machine remove", "machine list"}) {
		t.Fatalf("calls = %v", got)
	}
	if _, err := os.Stat(r.dir("demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("state dir left behind: %v", err)
	}
}

func TestVirtaxFailedMachineLeavesNoDisk(t *testing.T) {
	r, f := newVirtaxRig(t)
	f.On(vx("machine create"), runtest.Response{Code: 5, Stderr: "no capacity"})
	scriptVirtax(f)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err == nil {
		t.Fatal("no error")
	}
	if !slices.Contains(f.Commands(), "vx disk remove d1") {
		t.Fatalf("commands = %v", f.Commands())
	}
}

// When the cluster made the machine but its id was lost, the error names the
// machine, and a re-run refuses to make a second one.
func TestVirtaxNamesALeftoverMachine(t *testing.T) {
	r, f := newVirtaxRig(t)
	f.On(vx("machine create"), runtest.Response{Code: 130})
	f.On(vx("disk remove"), runtest.Response{Code: 4})
	f.Once(vx("machine list --label province-env=demo"), runtest.Response{Stdout: `{"machines":[]}`})
	f.Once(vx("disk list --label province-env=demo"), runtest.Response{Stdout: `{"disks":[]}`})
	// Without labels in the answer: only the filter is documented.
	f.On(vx("machine list --label province-env=demo"), runtest.Response{Stdout: `{"machines":[{"id":"m1","phase":"running"}]}`})
	f.On(vx("disk list --label province-env=demo"), runtest.Response{Stdout: `{"disks":[{"id":"d1"}]}`})
	scriptVirtax(f)
	for _, kind := range []errs.Kind{errs.Failed, errs.Preflight} {
		if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); errs.KindOf(err) != kind || !strings.Contains(err.Error(), "vx machine remove m1") || !strings.Contains(err.Error(), "vx disk remove d1") {
			t.Fatalf("err = %v", err)
		}
	}
	if cmds := strings.Join(f.Commands(), "\n"); strings.Count(cmds, "vx machine create") != 1 || strings.Count(cmds, "vx disk from-image") != 1 {
		t.Fatalf("a re-run made more:\n%s", cmds)
	}
}

// vx signed in to another cluster lists none of the env's machines; destroy
// must not take that for "gone" and drop the record.
func TestVirtaxWrongClusterKeepsTheRecord(t *testing.T) {
	r, f := newVirtaxRig(t)
	f.Once(vx("network get"), runtest.Response{})
	f.On(vx("network get"), runtest.Response{Code: 3})
	scriptVirtax(f)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Destroy(ctx, "demo"); errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "right cluster") {
		t.Fatalf("err = %v", err)
	}
	r.metadata(t, "demo")
	if views, err := r.m.List(ctx); err != nil || views[0].LiveStatus != LiveUnknown {
		t.Fatalf("list = %+v, %v", views, err)
	}
}

// A machine whose label does not name the env, or shows no labels at all,
// is never deleted.
func TestVirtaxDestroyLeavesOtherMachinesAlone(t *testing.T) {
	for _, labels := range []string{`{"province-env":"other"}`, `{}`, `null`} {
		r, f := newVirtaxRig(t)
		f.On(vx("machine list --json"), runtest.Response{Stdout: `{"machines":[{"id":"m1","name":"demo","phase":"running","labels":` + labels + `}]}`})
		scriptVirtax(f)
		if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.m.Destroy(ctx, "demo"); errs.KindOf(err) != errs.Preflight {
			t.Fatalf("%s: err = %v", labels, err)
		}
		if got := verbs(f); slices.Contains(got, "machine stop") || slices.Contains(got, "machine remove") {
			t.Fatalf("%s: calls = %v", labels, got)
		}
	}
}

func TestVirtaxPreflight(t *testing.T) {
	for code, want := range map[int]string{3: "does not exist", 7: "did not answer"} {
		r, f := newVirtaxRig(t)
		f.On(vx("network get"), runtest.Response{Code: code})
		if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), want) {
			t.Errorf("exit %d: err = %v", code, err)
		}
	}
}

func TestVirtaxRefusals(t *testing.T) {
	for want, o := range map[string]CreateOpts{
		"creates VMs only": {Kind: KindLXC},
		"--docker":         {Docker: true},
		"--expose":         {Expose: 8080, Yes: true},
	} {
		r, f := newVirtaxRig(t)
		o.Name = "demo"
		if _, err := r.m.Create(ctx, o); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v", want, err)
		}
		if len(f.Calls()) != 0 {
			t.Errorf("%s: calls = %v", want, f.Commands())
		}
	}
	r, f := newVirtaxRig(t)
	if _, err := r.m.BakeImage(ctx, BakeOpts{Host: "box1"}); errs.KindOf(err) != errs.Refused || len(f.Calls()) != 0 {
		t.Errorf("bake: err = %v", err)
	}
}

package env

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/run"
)

// withSleeps records the rig's sleeps instead of sleeping, each moving
// the rig's clock on by its duration.
func withSleeps(t *testing.T, r *rig) (sleeps *[]time.Duration) {
	t.Helper()
	sleeps = &[]time.Duration{}
	now := clock(r)
	r.m.Sleep = func(_ context.Context, d time.Duration) error {
		*sleeps = append(*sleeps, d)
		*now = now.Add(d)
		return nil
	}
	return sleeps
}

// slowGuest's execs fail and each takes took on the clock; it records the
// time each exec's context allowed.
type slowGuest struct {
	guest
	now     *time.Time
	took    time.Duration
	allowed []time.Duration
}

func (g *slowGuest) Exec(ctx context.Context, _ io.Reader, _ io.Writer, _ ...string) error {
	d, ok := ctx.Deadline()
	if !ok {
		return errors.New("exec without a deadline")
	}
	g.allowed = append(g.allowed, time.Until(d).Round(time.Millisecond))
	*g.now = g.now.Add(g.took)
	return errors.New("Error: VM agent isn't currently running")
}

// The wait counts exec time, not only the pauses, and bounds each exec by
// the time left.
func TestWaitAgentCountsExecTime(t *testing.T) {
	r := newRig(t)
	g := &slowGuest{now: clock(r), took: 3 * time.Second}
	var sleeps []time.Duration
	r.m.Sleep = func(_ context.Context, d time.Duration) error {
		sleeps = append(sleeps, d)
		*g.now = g.now.Add(d)
		return nil
	}
	r.m.AgentTimeout = 10 * time.Second
	err := r.m.waitAgent(ctx, g, &Metadata{Name: "api"}, config.Host{Remote: "box"})
	if err == nil || !strings.Contains(err.Error(), "did not answer within 10s") {
		t.Fatalf("err = %v", err)
	}
	// Tries at 0 s (until 3), 3.25 (until 6.25), 6.5 (until 9.5) and
	// 9.75, which may run only for the 250 ms left; no try starts at the
	// 10 s deadline.
	ms := time.Millisecond
	if !slices.Equal(sleeps, []time.Duration{250 * ms, 250 * ms, 250 * ms}) {
		t.Errorf("sleeps = %v", sleeps)
	}
	if !slices.Equal(g.allowed, []time.Duration{10 * time.Second, 6750 * ms, 3500 * ms, 250 * ms}) {
		t.Errorf("exec timeouts = %v", g.allowed)
	}
}

func TestIncusCreateVMWaitsForTheAgent(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	sleeps := withSleeps(t, r)
	left := 2
	box.Fail = func(call string) error {
		if call == "box Exec api true" && left > 0 {
			left--
			return errors.New("Error: VM agent isn't currently running")
		}
		return nil
	}
	res, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Docker: true, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	dir := r.dir("api")
	got := r.j.Entries()
	if len(got) < 2 {
		t.Fatalf("calls = %q", got)
	}
	pre := slices.Clone(got[:2])
	slices.Sort(pre)
	if !slices.Equal(pre, []string{"box HasStoragePool default", "box Server"}) {
		t.Fatalf("preflight calls = %q", pre)
	}
	wantRest := []string{"tofu Init " + dir, "tofu Apply " + dir,
		"box Exec api true", "box Exec api true", "box Exec api true",
		"box Exec api bash -s", "box Exec api nproc"}
	if !slices.Equal(got[2:], wantRest) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got[2:], "\n"), strings.Join(wantRest, "\n"))
	}
	if len(*sleeps) != 2 {
		t.Fatalf("sleeps = %v, want 2", *sleeps)
	}
	if res.Timings["prepare"] != 500 {
		t.Fatalf("prepare timing = %d ms, want the 500 ms agent wait", res.Timings["prepare"])
	}
	md := r.metadata(t, "api")
	if md.Kind != KindVM || md.Status != StatusBootstrapped || res.Kind != KindVM {
		t.Fatalf("metadata = %+v, result = %+v", md, res)
	}
	tf, _ := os.ReadFile(filepath.Join(dir, "main.tf.json"))
	if !strings.Contains(string(tf), `"type": "virtual-machine"`) || strings.Contains(string(tf), "security.") {
		t.Fatalf("main.tf.json:\n%s", tf)
	}
	if stdin := box.ExecStdins(); len(stdin) != 1 || !strings.Contains(stdin[0], "P_DOCKER=1") {
		t.Fatalf("bootstrap payload = %q", stdin)
	}
}

// A server without QEMU refuses VMs only at tofu apply, after the plan
// passed; so the plan checks the server's drivers, and says that Incus
// must be restarted after QEMU is installed.
func TestIncusVMPreflightNeedsQEMU(t *testing.T) {
	for _, apply := range []bool{false, true} {
		r := newRig(t)
		box := withIncus(t, r)
		box.ServerInfo.Driver = "lxc"
		_, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Apply: apply})
		if errs.KindOf(err) != errs.Preflight {
			t.Fatalf("apply=%v: err = %v (%v), want preflight", apply, err, errs.KindOf(err))
		}
		for _, s := range []string{"qemu-system", "systemctl restart incus", "/dev/kvm", `"lxc"`} {
			if !strings.Contains(err.Error(), s) {
				t.Errorf("apply=%v: error lacks %q: %v", apply, s, err)
			}
		}
		for _, e := range r.j.Entries() {
			if strings.HasPrefix(e, "tofu") {
				t.Fatalf("apply=%v: tofu ran: %v", apply, r.j.Entries())
			}
		}
		if _, err := os.Stat(r.dir("api")); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("apply=%v: the env dir was left behind: %v", apply, err)
		}
	}
}

// A server that does not answer fails a VM's plan as a preflight.
func TestIncusVMPreflightServerFails(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	box.Fail = func(call string) error {
		if call == "box Server" {
			return errors.New("incus query /1.0: boom")
		}
		return nil
	}
	_, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM})
	if errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v (%v)", err, errs.KindOf(err))
	}
	if _, err := os.Stat(r.dir("api")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the env dir was left behind: %v", err)
	}
}

// A container's plan does not ask the server about itself.
func TestIncusContainerPlanDoesNotAskForTheServer(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	box.ServerInfo.Driver = "lxc"
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(r.j.Entries(), "box Server") {
		t.Fatalf("calls = %v", r.j.Entries())
	}
}

func TestIncusVMAgentTimeout(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	sleeps := withSleeps(t, r)
	r.m.AgentTimeout = time.Second // tries at 0, 250, 500 and 750 ms; none starts at the 1 s deadline
	box.Fail = func(call string) error {
		if call == "box Exec api true" {
			return errors.New("Error: VM agent isn't currently running")
		}
		return nil
	}
	_, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Apply: true})
	if err == nil || !strings.Contains(err.Error(), "did not answer within 1s") || !strings.Contains(err.Error(), "the VM and") {
		t.Fatalf("err = %v", err)
	}
	n := 0
	for _, c := range box.Calls() {
		if c == "box Exec api true" {
			n++
		}
		if strings.Contains(c, "bash -s") {
			t.Fatal("bootstrap ran without the agent")
		}
	}
	if n != 4 || len(*sleeps) != 4 {
		t.Fatalf("%d tries, sleeps %v", n, *sleeps)
	}
	if md := r.metadata(t, "api"); md.Status != StatusBootstrapFailed || md.Kind != KindVM {
		t.Fatalf("metadata = %+v", md)
	}
}

func TestIncusContainerDoesNotWaitForAnAgent(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindLXC, Apply: true}); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(box.Calls(), "box Exec api true") {
		t.Fatalf("calls = %v", box.Calls())
	}
	if md := r.metadata(t, "api"); md.Kind != KindLXC {
		t.Fatalf("kind = %q", md.Kind)
	}
}

func TestVMRefusedOnProxmox(t *testing.T) {
	r := newRig(t)
	_, err := r.m.Create(ctx, CreateOpts{Name: "web", Host: "pve1", Kind: KindVM})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "cloud-init template with qemu-guest-agent") || !strings.Contains(err.Error(), "planned") {
		t.Fatalf("err = %v", err)
	}
	if r.mutations() != 0 || r.apiCalls() != 0 {
		t.Fatalf("calls: %v", r.j.Entries())
	}
	if _, err := os.Stat(r.dir("web")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("state dir written: %v", err)
	}
}

func TestVMUsesKernelTun(t *testing.T) {
	r := newRig(t)
	withIncus(t, r)
	// Whether the site default is userspace or device, a VM uses its own
	// kernel /dev/net/tun without host device passthrough.
	for _, tun := range []string{config.TunUserspace, config.TunDevice} {
		r.m.Cfg.Tailscale.Tun = tun
		name := "vm-" + tun
		if _, err := r.m.Create(ctx, CreateOpts{Name: name, Host: "box", Kind: KindVM}); err != nil {
			t.Fatalf("tun=%s: %v", tun, err)
		}
		if md := r.metadata(t, name); md.Tun != config.TunDevice {
			t.Fatalf("tun=%s: md.Tun = %q, want %q", tun, md.Tun, config.TunDevice)
		}
		tf, _ := os.ReadFile(filepath.Join(r.dir(name), "main.tf.json"))
		if strings.Contains(string(tf), "/dev/net/tun") {
			t.Fatalf("tun=%s: VM config passed through host /dev/net/tun:\n%s", tun, tf)
		}
	}
}

func TestRecordedKindIsKeptAndNotChanged(t *testing.T) {
	r := newRig(t)
	withIncus(t, r)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM}); err != nil {
		t.Fatal(err)
	}
	// A re-run without --kind keeps the VM.
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api"}); err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "api"); md.Kind != KindVM {
		t.Fatalf("kind = %q", md.Kind)
	}
	_, err := r.m.Create(ctx, CreateOpts{Name: "api", Kind: KindLXC})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "planned as a vm guest, not lxc") {
		t.Fatalf("err = %v", err)
	}
	// A record from before kinds were recorded is a container.
	seed(t, r, Metadata{Name: "old", Backend: "incus", Host: "box", Status: StatusPlanned})
	if _, err := r.m.Create(ctx, CreateOpts{Name: "old", Kind: KindVM}); errs.KindOf(err) != errs.Refused {
		t.Fatalf("old record: %v", err)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "old", Kind: KindLXC}); err != nil {
		t.Fatal(err)
	}
}

// An instance is the env's only if its type matches the recorded kind.
func TestIncusIdentifyByRecordedKind(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r,
		Metadata{Name: "vm", Kind: KindVM, Backend: "incus", Host: "box", Instance: "vm", Status: StatusBootstrapped},
		Metadata{Name: "ct", Kind: KindLXC, Backend: "incus", Host: "box", Instance: "ct", Status: StatusBootstrapped},
		Metadata{Name: "old", Backend: "incus", Host: "box", Instance: "old", Status: StatusBootstrapped}, // no kind: lxc
		Metadata{Name: "vm2", Kind: KindVM, Backend: "incus", Host: "box", Instance: "vm2", Status: StatusBootstrapped},
	)
	box.List = []incus.Instance{
		{Name: "vm", Type: incus.TypeVM, Status: "running", Env: "vm"},
		{Name: "ct", Type: incus.TypeContainer, Status: "running", Env: "ct"},
		{Name: "old", Type: incus.TypeVM, Status: "running", Env: "old"},
		{Name: "vm2", Type: incus.TypeContainer, Status: "running", Env: "vm2"},
	}
	views, err := r.m.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range views {
		got[v.Name] = v.LiveStatus
	}
	if want := map[string]string{"vm": "running", "ct": "running", "old": LiveMissing, "vm2": LiveMissing}; !maps.Equal(got, want) {
		t.Fatalf("live = %v, want %v", got, want)
	}
	b := incusBackend{m: r.m, h: r.m.Cfg.Hosts[2]}
	for name, ours := range map[string]bool{"vm": true, "ct": true, "old": false, "vm2": false} {
		st, err := verify(ctx, b, r.metadata(t, name))
		if (err == nil) != ours || (ours && st != "running") {
			t.Errorf("%s: status=%q err=%v", name, st, err)
		}
		if !ours && errs.KindOf(err) != errs.Preflight {
			t.Errorf("%s: kind %v", name, errs.KindOf(err))
		}
	}
	if v, err := r.m.Show(ctx, "vm"); err != nil || v.LiveStatus != "running" || v.Kind != KindVM {
		t.Fatalf("show = %+v, %v", v, err)
	}
}

// pingGuest answers the quiet probe; its Exec must not be used for it.
type pingGuest struct {
	guest
	pings int
}

func (g *pingGuest) ping(context.Context) error { g.pings++; return nil }

func (g *pingGuest) Exec(context.Context, io.Reader, io.Writer, ...string) error {
	return errors.New("waitAgent used Exec, not the quiet ping")
}

func TestWaitAgentUsesTheQuietPing(t *testing.T) {
	r := newRig(t)
	withSleeps(t, r)
	r.m.AgentTimeout = time.Second
	g := &pingGuest{}
	if err := r.m.waitAgent(ctx, g, &Metadata{Name: "api"}, config.Host{Remote: "box"}); err != nil || g.pings != 1 {
		t.Fatalf("err = %v, pings = %d", err, g.pings)
	}
}

// seqPinger fails its quiet probe with each error in turn, then answers.
type seqPinger struct {
	guest
	errs []error
}

func (g *seqPinger) ping(context.Context) error {
	if len(g.errs) == 0 {
		return nil
	}
	err := g.errs[0]
	g.errs = g.errs[1:]
	return err
}

// The quiet probe still says why the agent does not answer: once on the
// first failure and again only when the reason changes.
func TestWaitAgentLogsEachNewProbeError(t *testing.T) {
	r := newRig(t)
	withSleeps(t, r)
	r.m.AgentTimeout = time.Minute
	// Shaped like CLI.Ping's errors: the reason is guest output, which
	// Error() leaves out.
	guestErr := func(stderr string) error {
		return fmt.Errorf("incus exec in api on remote box: %w", run.MarkGuest(&run.ExitError{Cmd: "incus exec", Code: 1, Stderr: stderr}))
	}
	booting := guestErr("Error: VM agent isn't currently running")
	g := &seqPinger{errs: []error{booting, booting, booting, guestErr("Error: Instance is not running"), booting}}
	if err := r.m.waitAgent(ctx, g, &Metadata{Name: "api"}, config.Host{Remote: "box"}); err != nil {
		t.Fatal(err)
	}
	log := r.log.String()
	if n := strings.Count(log, "VM agent isn't currently running"); n != 2 {
		t.Errorf("booting error logged %d times, want 2 (first try, and after the change):\n%s", n, log)
	}
	if n := strings.Count(log, "Instance is not running"); n != 1 {
		t.Errorf("new error logged %d times, want 1:\n%s", n, log)
	}
}

// A VM's image may bring its vCPUs online only once the agent is up (a
// baked image boots on CPU 0 alone), so create checks, after the
// bootstrap, that the guest has every vCPU the env asked for, and waits
// for late ones.
func TestIncusVMWaitsForItsCPUs(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	sleeps := withSleeps(t, r)
	online := []string{"1\n", "3\n", "4\n"}
	box.Fail = func(call string) error {
		if call == "box Exec api nproc" {
			box.ExecOuts["nproc"], online = online[0], online[1:]
		}
		return nil
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, CPU: 4, Apply: true}); err != nil {
		t.Fatal(err)
	}
	calls := box.Calls()
	i := slices.Index(calls, "box Exec api bash -s")
	if i < 0 || !slices.Equal(calls[i+1:], []string{"box Exec api nproc", "box Exec api nproc", "box Exec api nproc"}) {
		t.Fatalf("calls = %v", calls)
	}
	if len(*sleeps) != 2 {
		t.Fatalf("sleeps = %v", *sleeps)
	}
	if md := r.metadata(t, "api"); md.Status != StatusBootstrapped {
		t.Fatalf("status = %s", md.Status)
	}
}

// A VM whose vCPUs never all come online fails the create, naming what
// it has and what it asked for.
func TestIncusVMFailsWithoutItsCPUs(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	withSleeps(t, r)
	box.ExecOuts["nproc"] = "1\n"
	_, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, CPU: 2, Apply: true})
	if err == nil || !strings.Contains(err.Error(), "1 of its 2 vCPUs online") || !strings.Contains(err.Error(), "/sys/devices/system/cpu/online") {
		t.Fatalf("err = %v", err)
	}
	if md := r.metadata(t, "api"); md.Status != StatusBootstrapFailed {
		t.Fatalf("status = %s", md.Status)
	}
}

// A 1-vCPU VM and a container have nothing to wait for.
func TestCPUCheckOnlyForMultiCPUVMs(t *testing.T) {
	for _, o := range []CreateOpts{
		{Name: "api", Host: "box", Kind: KindVM, CPU: 1, Apply: true},
		{Name: "api", Host: "box", Kind: KindLXC, CPU: 4, Apply: true},
	} {
		r := newRig(t)
		box := withIncus(t, r)
		if _, err := r.m.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(box.Calls(), "box Exec api nproc") {
			t.Errorf("%s with %d CPU: calls = %v", o.Kind, o.CPU, box.Calls())
		}
	}
}

// stallGuest answers nproc with "1" once, then stalls: each later exec
// blocks until its context ends. Without a deadline that is forever, so
// it fails at once instead; with one, the fake clock jumps to it.
type stallGuest struct {
	guest
	now   *time.Time
	execs int
}

func (g *stallGuest) Exec(ctx context.Context, _ io.Reader, out io.Writer, _ ...string) error {
	if g.execs++; g.execs == 1 {
		_, err := io.WriteString(out, "1\n")
		return err
	}
	d, ok := ctx.Deadline()
	if !ok {
		return errors.New("exec without a deadline: it would hang")
	}
	*g.now = g.now.Add(time.Until(d))
	return context.DeadlineExceeded
}

// A guest agent that stalls after the bootstrap cannot hang the create:
// each nproc gets only the time left of the vCPU wait, and the wait ends
// with its own error, not a bare deadline.
func TestCheckCPUsBoundsEachExec(t *testing.T) {
	r := newRig(t)
	withSleeps(t, r)
	g := &stallGuest{now: clock(r)}
	b := incusBackend{m: r.m, h: config.Host{Remote: "box"}}
	err := b.checkCPUs(ctx, g, &Metadata{Name: "api", Kind: KindVM, CPU: 2})
	if err == nil || !strings.Contains(err.Error(), "1 of its 2 vCPUs online after 30s") {
		t.Fatalf("err = %v", err)
	}
}

package env

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/run"
)

// fakeTailnet journals each call. found is FindDevice's answer; deleted
// and err are DeleteDeviceByHostname's.
type fakeTailnet struct {
	j       interface{ Add(string) }
	found   string
	deleted bool
	err     error
	tags    []string // the tag of each find and delete by hostname
}

func (f *fakeTailnet) FindDevice(_ context.Context, h, ip, tag string) (string, error) {
	f.j.Add("tailnet find " + h + " " + ip)
	f.tags = append(f.tags, tag)
	return f.found, nil
}

func (f *fakeTailnet) DeleteDevice(_ context.Context, id string) error {
	f.j.Add("tailnet delete id " + id)
	return nil
}

func (f *fakeTailnet) DeleteDeviceByHostname(_ context.Context, h, _, tag string) (bool, error) {
	f.j.Add("tailnet delete " + h)
	f.tags = append(f.tags, tag)
	return f.deleted, f.err
}

func bootstrapped(t *testing.T, r *rig) {
	t.Helper()
	seed(t, r, Metadata{Name: "demo", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "demo", Status: StatusBootstrapped, TailscaleIP: "100.64.0.7"})
	r.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
}

func TestDestroyOrder(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	dir := r.dir("demo")
	want := []string{"box1 Instances", "box1 Exec demo tailscale logout", "tailnet delete demo", "box1 ForceStop demo", "tofu Init " + dir, "tofu Destroy " + dir}
	if got := r.j.Entries(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("state dir not removed")
	}
	if !res.Destroyed || len(res.Warnings) != 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestDestroyTailscaleStepsAreBestEffort(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.incus["box1"].Fail = func(c string) error {
		if strings.Contains(c, "Exec") {
			return errors.New("container not running")
		}
		return nil
	}
	// No TS_API_KEY: no API call, a warning instead.
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 2 || !strings.Contains(res.Warnings[0], "tailscale logout in demo failed") || !strings.Contains(res.Warnings[1], "TS_API_KEY") {
		t.Fatalf("warnings = %q", res.Warnings)
	}

	r = newRig(t)
	bootstrapped(t, r)
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: false}
	res, err = r.m.Destroy(ctx, "demo")
	if err != nil || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "NOT revoked") {
		t.Fatalf("not found: %+v, %v", res, err)
	}
}

func TestDestroyFailureKeepsState(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.tofu.Fail = func(call string) error {
		if strings.HasPrefix(call, "Destroy") {
			return errors.New("tofu destroy: 500 unable to delete")
		}
		return nil
	}
	_, err := r.m.Destroy(ctx, "demo")
	if err == nil || errs.ExitCode(err) != 1 || !strings.Contains(err.Error(), "is kept") {
		t.Fatalf("err = %v", err)
	}
	if md := r.metadata(t, "demo"); md.Status != StatusBootstrapped {
		t.Fatalf("metadata = %+v", md)
	}
}

func TestDestroyPlannedSkipsTailscale(t *testing.T) {
	r := newRig(t)
	seed(t, r, Metadata{Name: "demo", Backend: "incus", Host: "box1", Status: StatusPlanned})
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	dir := r.dir("demo")
	if got := r.j.Entries(); !slices.Equal(got, []string{"tofu Init " + dir, "tofu Destroy " + dir}) {
		t.Fatalf("calls = %v", got)
	}
}

func TestDestroyUnknownEnv(t *testing.T) {
	r := newRig(t)
	_, err := r.m.Destroy(ctx, "ghost")
	if err == nil || errs.KindOf(err) != errs.Refused || r.mutations() != 0 {
		t.Fatalf("err = %v, calls = %v", err, r.j.Entries())
	}
}

func TestDestroyStoppedGuestSkipsLogoutButDeletesNode(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.incus["box1"].List[0].Status = "stopped"
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	dir := r.dir("demo")
	want := []string{"box1 Instances", "tailnet delete demo", "tofu Init " + dir, "tofu Destroy " + dir}
	if got := r.j.Entries(); !slices.Equal(got, want) {
		t.Fatalf("calls = %v", got)
	}
	if len(res.Warnings) != 0 {
		t.Fatalf("a stopped guest is not a warning: %q", res.Warnings)
	}
	if !strings.Contains(r.log.String(), "info: demo is stopped; skipping tailscale logout") {
		t.Fatalf("log = %q", r.log.String())
	}
}

// onAdd journals to j and calls fn with each entry.
type onAdd struct {
	j  interface{ Add(string) }
	fn func(string)
}

func (o onAdd) Add(s string) { o.j.Add(s); o.fn(s) }

func TestDestroyReportsPhaseTimings(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	now := clock(r)
	advance := func(d time.Duration) { *now = now.Add(d) }
	r.tofu.OnCall = func(c string) {
		r.j.Add("tofu " + c)
		switch {
		case strings.HasPrefix(c, "Init"):
			advance(2 * time.Second)
		case strings.HasPrefix(c, "Destroy"):
			advance(5 * time.Second)
		}
	}
	r.incus["box1"].Fail = func(call string) error {
		switch call {
		case "box1 Exec demo tailscale logout":
			advance(time.Second)
		case "box1 ForceStop demo":
			advance(200 * time.Millisecond)
		}
		return nil
	}
	r.m.Tailnet = &fakeTailnet{j: onAdd{r.j, func(string) { advance(300 * time.Millisecond) }}, deleted: true}
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"logout": 1000, "revoke": 300, "stop": 200, "tofu_init": 2000, "tofu_destroy": 5000, "total": 8500}
	if !maps.Equal(res.Timings, want) {
		t.Fatalf("timings = %v, want %v", res.Timings, want)
	}
	if !strings.Contains(r.log.String(), "province: timings of demo: logout 1s, revoke 300ms, stop 200ms, tofu_init 2s, tofu_destroy 5s, total 8.5s") {
		t.Fatalf("log = %s", r.log.String())
	}
	if b, _ := json.Marshal(res); !strings.Contains(string(b), `"timings_ms":{`) {
		t.Fatalf("JSON = %s", b)
	}
}

// A planned env has no guest: only tofu runs, and only it is timed.
func TestDestroyPlannedTimesOnlyTofu(t *testing.T) {
	r := newRig(t)
	seed(t, r, Metadata{Name: "demo", Backend: "incus", Host: "box1", Status: StatusPlanned})
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(res.Timings)); !slices.Equal(got, []string{"tofu_destroy", "tofu_init", "total"}) {
		t.Fatalf("timings = %v", res.Timings)
	}
}

// revoke is timed only when a delete is attempted.
func TestDestroyTimesRevokeOnlyWhenItDeletes(t *testing.T) {
	for name, set := range map[string]func(r *rig){
		"never joined":  func(r *rig) { seedFailed(t, r, Metadata{}) },
		"no TS_API_KEY": func(r *rig) { bootstrapped(t, r); r.m.Tailnet = nil },
		"nothing recorded": func(r *rig) {
			bootstrapped(t, r)
			seed(t, r, Metadata{Name: "demo", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "demo", Status: StatusBootstrapped})
			r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
		},
	} {
		r := newRig(t)
		set(r)
		res, err := r.m.Destroy(ctx, "demo")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, ok := res.Timings["revoke"]; ok {
			t.Errorf("%s: revoke timed: %v", name, res.Timings)
		}
	}
}

// seedFailed seeds demo as a running guest whose bootstrap failed, with
// md's tailnet fields.
func seedFailed(t *testing.T, r *rig, md Metadata) {
	t.Helper()
	md.Name, md.Backend, md.Kind, md.Host, md.Instance, md.Status = "demo", "incus", KindLXC, "box1", "demo", StatusBootstrapFailed
	seed(t, r, md)
	r.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
}

// A failed logout's guest stderr is kept apart from the warning, as data.
func TestDestroyKeepsLogoutGuestOutput(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.incus["box1"].Fail = func(c string) error {
		if strings.Contains(c, "tailscale logout") {
			return fmt.Errorf("incus exec box1:demo: %w", run.MarkGuest(&run.ExitError{Cmd: "incus exec", Code: 1, Stderr: "logout: not logged in\n"}))
		}
		return nil
	}
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if res.GuestOutput != "logout: not logged in" || strings.Contains(strings.Join(res.Warnings, "\n"), "not logged in") {
		t.Fatalf("result = %+v", res)
	}
}

// A failed logout followed by a failed tofu step: the error carries the
// guest's stderr, since no result is returned to hold it.
func TestDestroyFailureKeepsLogoutGuestOutput(t *testing.T) {
	for _, step := range []string{"Init", "Destroy"} {
		r := newRig(t)
		bootstrapped(t, r)
		r.incus["box1"].Fail = func(c string) error {
			if strings.Contains(c, "tailscale logout") {
				return fmt.Errorf("incus exec box1:demo: %w", run.MarkGuest(&run.ExitError{Cmd: "incus exec", Code: 1, Stderr: "logout: not logged in\n"}))
			}
			return nil
		}
		r.tofu.Fail = func(c string) error {
			if strings.HasPrefix(c, step+" ") {
				return errors.New("tofu " + step + " failed")
			}
			return nil
		}
		_, err := r.m.Destroy(ctx, "demo")
		if err == nil || errs.GuestOutput(err) != "logout: not logged in" || strings.Contains(err.Error(), "not logged in") {
			t.Fatalf("%s: err = %v, guest output = %q", step, err, errs.GuestOutput(err))
		}
	}
}

// skipIfDirsWritable skips the test where a read-only directory is
// writable anyway (root): it could not make a removal fail.
func skipIfDirsWritable(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0o600); err == nil {
		t.Skip("read-only directories are writable here (root?); cannot make the removal fail")
	}
}

// lockStateDir makes dir impossible to remove: a read-only subdirectory
// with a file in it. The cleanup restores it so TempDir can go.
func lockStateDir(t *testing.T, dir string) {
	t.Helper()
	sub := filepath.Join(dir, "locked")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sub, 0o700) })
}

// The guest is gone once tofu destroy succeeded: a state-dir removal
// failure keeps the logout's guest output but is marked guest-gone, so no
// re-run hint is offered for it. A tofu failure is not marked.
func TestDestroyRemovalFailureIsGuestGone(t *testing.T) {
	skipIfDirsWritable(t)
	for _, removal := range []bool{true, false} {
		r := newRig(t)
		bootstrapped(t, r)
		r.incus["box1"].Fail = func(c string) error {
			if strings.Contains(c, "tailscale logout") {
				return fmt.Errorf("incus exec box1:demo: %w", run.MarkGuest(&run.ExitError{Cmd: "incus exec", Code: 1, Stderr: "logout: not logged in\n"}))
			}
			return nil
		}
		r.tofu.Fail = func(c string) error {
			if !strings.HasPrefix(c, "Destroy ") {
				return nil
			}
			if removal {
				lockStateDir(t, strings.TrimPrefix(c, "Destroy "))
				return nil
			}
			return errors.New("tofu destroy failed")
		}
		_, err := r.m.Destroy(ctx, "demo")
		if err == nil || errs.GuestOutput(err) != "logout: not logged in" || errs.IsGuestGone(err) != removal {
			t.Fatalf("removal=%v: err = %v, gone = %v", removal, err, errs.IsGuestGone(err))
		}
	}
}

// TestTailnetLookupsUseTheHostsTag: with one tailnet-wide API key, create's
// lookup and destroy's delete still match the env's own (host) tag.
func TestTailnetLookupsUseTheHostsTag(t *testing.T) {
	r := newRig(t)
	r.m.Cfg.Hosts[1].Tag = "tag:ci-runner-7"
	r.m.Cfg.Hosts[1].AuthKeyEnv = "TS_AUTHKEY_CI_RUNNER_7"
	r.m.Secrets.AuthKeys = map[string]string{"TS_AUTHKEY_CI_RUNNER_7": "tskey-auth-ci"}
	tn := &fakeTailnet{j: r.j, deleted: true} // found "": no ID recorded
	r.m.Tailnet = tn
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Host: "box2", Apply: true}); err != nil {
		t.Fatal(err)
	}
	r.incus["box2"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if len(tn.tags) != 2 || tn.tags[0] != "tag:ci-runner-7" || tn.tags[1] != "tag:ci-runner-7" {
		t.Fatalf("tailnet calls used tags %v", tn.tags)
	}
}

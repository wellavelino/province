package env

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
	"github.com/wellavelino/province/internal/run"
)

// hangs is a hostile guest's `tailscale`: an exec of it blocks until its
// context ends. Each hanging exec sends on started first, which the test
// Sleep (hangClock) takes as the moment the limit runs out.
type hangs struct {
	started chan struct{}
	mu      sync.Mutex
	sleeps  []time.Duration
}

func newHangs() *hangs { return &hangs{started: make(chan struct{}, 8)} }

func (h *hangs) hang(ctx context.Context, argv []string) {
	if strings.Join(argv, " ") != "tailscale logout" {
		return
	}
	h.started <- struct{}{}
	<-ctx.Done()
}

// clock is the Manager's Sleep: it ends at once, as if the limit had run
// out, when a hanging exec has started, and otherwise waits for ctx (which
// ends when the exec returns first).
func (h *hangs) clock(ctx context.Context, d time.Duration) error {
	h.mu.Lock()
	h.sleeps = append(h.sleeps, d)
	h.mu.Unlock()
	select {
	case <-h.started:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// hangingIncus is an Incus host whose instances in hang never return from
// `tailscale logout`.
type hangingIncus struct {
	*incustest.Fake
	h    *hangs
	hang map[string]bool
	// after, if set, runs once a hanging exec's context has ended, before
	// it returns.
	after func()
}

func (c hangingIncus) Exec(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	if c.hang[name] {
		c.h.hang(ctx, argv)
		if c.after != nil {
			c.after()
		}
		if err := ctx.Err(); err != nil {
			return err // the real CLI returns ctx's error once it killed incus
		}
	}
	return c.Fake.Exec(ctx, name, stdin, stdout, argv...)
}

// destroyBounded runs fn and fails the test if it does not return soon:
// a hanging exec that is not bounded would block it forever.
func destroyBounded(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("destroy blocked on a hanging guest exec")
	}
}

func TestDestroyTimesOutAHangingLogoutAndCarriesOn(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	h := newHangs()
	r.m.Sleep = h.clock
	r.m.Incus = func(c config.Host) incus.Client {
		return hangingIncus{Fake: r.incus[c.Name], h: h, hang: map[string]bool{"demo": true}}
	}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	var res *DestroyResult
	var err error
	destroyBounded(t, func() { res, err = r.m.Destroy(ctx, "demo") })
	if err != nil {
		t.Fatal(err)
	}
	dir := r.dir("demo")
	want := []string{"box1 Instances", "tailnet delete demo", "box1 ForceStop demo", "tofu Init " + dir, "tofu Destroy " + dir}
	if got := r.j.Entries(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s", strings.Join(got, "\n"))
	}
	wantWarn := "guest logout timed out after 30s; node will be removed through the API if TS_API_KEY is set"
	if !res.Destroyed || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], wantWarn) {
		t.Fatalf("res = %+v", res)
	}
	if !slices.Equal(h.sleeps, []time.Duration{guestExecTimeout}) || guestExecTimeout != 30*time.Second {
		t.Fatalf("sleeps = %v", h.sleeps)
	}
	if exists(r, "demo") {
		t.Fatal("state dir kept")
	}
}

// A logout that answers in time is not a timeout, and leaves no warning.
func TestDestroyLogoutInTimeLeavesNoWarning(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	h := newHangs()
	r.m.Sleep = h.clock
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	res, err := r.m.Destroy(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 0 || !slices.Contains(r.j.Entries(), "box1 Exec demo tailscale logout") {
		t.Fatalf("res = %+v, calls %v", res, r.j.Entries())
	}
}

// Destroy itself cancelled (Ctrl-C) while the limit also ran out is not
// reported as a guest timeout: the warning is the exec's failure.
func TestDestroyCancelledIsNotATimeout(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	h := newHangs()
	r.m.Sleep = h.clock // the limit runs out once the logout hangs
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r.m.Incus = func(c config.Host) incus.Client {
		return hangingIncus{Fake: r.incus[c.Name], h: h, hang: map[string]bool{"demo": true}, after: cancel}
	}
	var res *DestroyResult
	var err error
	destroyBounded(t, func() { res, err = r.m.Destroy(cctx, "demo") })
	if res == nil {
		t.Fatalf("err = %v", err)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "tailscale logout in demo failed") {
		t.Fatalf("warnings = %q", res.Warnings)
	}
	for _, w := range res.Warnings {
		if strings.Contains(w, "timed out") {
			t.Fatalf("cancel reported as a timeout: %q", w)
		}
	}
}

func TestIncusDestroyTimesOutAHangingLogout(t *testing.T) {
	// Without TS_API_KEY (e.g. an ephemeral agent host), destroy runs
	// tailscale logout in the guest and bounds a hanging guest to 30s.
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Kind: KindVM, Host: "box", Instance: "api", Status: StatusBootstrapped,
		Untrusted: true, TailscaleIP: "100.64.0.9"})
	box.List = []incus.Instance{{Name: "api", Type: incus.TypeVM, Status: "running", Env: "api"}}
	h := newHangs()
	r.m.Sleep = h.clock
	r.m.Incus = func(config.Host) incus.Client {
		return hangingIncus{Fake: box, h: h, hang: map[string]bool{"api": true}}
	}
	var res *DestroyResult
	var err error
	destroyBounded(t, func() { res, err = r.m.Destroy(ctx, "api") })
	if err != nil {
		t.Fatal(err)
	}
	dir := r.dir("api")
	want := []string{"box Instances", "box ForceStop api", "tofu Init " + dir, "tofu Destroy " + dir}
	if got := r.j.Entries(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s", strings.Join(got, "\n"))
	}
	if !res.Destroyed || len(res.Warnings) != 2 || !strings.Contains(res.Warnings[0], "guest logout timed out after 30s") {
		t.Fatalf("res = %+v", res)
	}
}

func TestIncusDestroySkipsLogoutWhenDeviceIDAndAPIKeyKnown(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Kind: KindVM, Host: "box", Instance: "api", Status: StatusBootstrapped,
		Untrusted: true, TailscaleDeviceID: "nodeAPI", TailscaleIP: "100.64.0.9"})
	box.List = []incus.Instance{{Name: "api", Type: incus.TypeVM, Status: "running", Env: "api"}}
	h := newHangs()
	r.m.Sleep = h.clock
	r.m.Incus = func(config.Host) incus.Client {
		return hangingIncus{Fake: box, h: h, hang: map[string]bool{"api": true}}
	}
	r.m.Tailnet = &fakeTailnet{j: r.j}
	var res *DestroyResult
	var err error
	destroyBounded(t, func() { res, err = r.m.Destroy(ctx, "api") })
	if err != nil {
		t.Fatal(err)
	}
	dir := r.dir("api")
	got := r.j.Entries()
	if len(got) != 5 || got[0] != "box Instances" || got[3] != "tofu Init "+dir || got[4] != "tofu Destroy "+dir {
		t.Fatalf("calls:\n%s", strings.Join(got, "\n"))
	}
	mid := slices.Clone(got[1:3])
	slices.Sort(mid)
	if !slices.Equal(mid, []string{"box ForceStop api", "tailnet delete id nodeAPI"}) {
		t.Fatalf("parallel revoke/stop = %q", mid)
	}
	if !res.Destroyed || len(res.Warnings) != 0 {
		t.Fatalf("res = %+v", res)
	}
}

// gc destroys expired envs one at a time: the first one's hanging guest
// must not keep gc from the second.
func TestGCCarriesOnPastAHangingGuest(t *testing.T) {
	r := newRig(t)
	r.m.GCConcurrency = 1
	clock(r)
	past := fixedNow.Add(-time.Minute)
	seed(t, r,
		Metadata{Name: "a", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "a", Status: StatusBootstrapped, ExpiresAt: past, TailscaleIP: "100.64.0.7"},
		Metadata{Name: "b", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "b", Status: StatusBootstrapped, ExpiresAt: past, TailscaleIP: "100.64.0.8"},
	)
	r.incus["box1"].List = []incus.Instance{
		{Name: "a", Status: "running", Type: incus.TypeContainer, Env: "a"},
		{Name: "b", Status: "running", Type: incus.TypeContainer, Env: "b"},
	}
	h := newHangs()
	r.m.Sleep = h.clock
	r.m.Incus = func(c config.Host) incus.Client {
		return hangingIncus{Fake: r.incus[c.Name], h: h, hang: map[string]bool{"a": true}}
	}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	var res *GCResult
	var err error
	destroyBounded(t, func() { res, err = r.m.GC(ctx, true) })
	if err != nil {
		t.Fatalf("res %+v, err %v", res, err)
	}
	if len(res.Envs) != 2 || res.Failed != 0 {
		t.Fatalf("res = %+v", res)
	}
	a, b := res.Envs[0], res.Envs[1]
	if a.Name != "a" || a.Outcome != GCDestroyed || len(a.Warnings) != 1 || !strings.Contains(a.Warnings[0], "timed out after 30s") {
		t.Fatalf("a = %+v", a)
	}
	if b.Name != "b" || b.Outcome != GCDestroyed || len(b.Warnings) != 0 {
		t.Fatalf("b = %+v", b)
	}
	for _, c := range []string{"box1 Exec b tailscale logout", "tofu Destroy " + r.dir("a"), "tofu Destroy " + r.dir("b")} {
		if !slices.Contains(r.j.Entries(), c) {
			t.Fatalf("no %q in:\n%s", c, strings.Join(r.j.Entries(), "\n"))
		}
	}
	if exists(r, "a") || exists(r, "b") {
		t.Fatal("state dirs kept")
	}
}

// chattyHang prints to stderr, then hangs in `tailscale logout` until the
// limit cancels it, failing as run.Local does.
type chattyHang struct {
	hangingIncus
}

func (g chattyHang) Exec(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	if strings.Join(argv, " ") != "tailscale logout" {
		return g.Fake.Exec(ctx, name, stdin, stdout, argv...)
	}
	g.h.hang(ctx, argv)
	return fmt.Errorf("incus exec box1:%s: %w", name, run.MarkGuest(&run.CanceledError{Cmd: "incus", Err: ctx.Err(), Stderr: "diag: control plane unreachable\n"}))
}

// Quiet mode streams nothing, so a logout that printed and then timed out
// keeps what it printed as the result's guest output.
func TestDestroyTimedOutLogoutKeepsGuestOutput(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	h := newHangs()
	r.m.Sleep = h.clock
	r.m.Incus = func(c config.Host) incus.Client {
		return chattyHang{hangingIncus{Fake: r.incus[c.Name], h: h}}
	}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	var res *DestroyResult
	var err error
	destroyBounded(t, func() { res, err = r.m.Destroy(ctx, "demo") })
	if err != nil {
		t.Fatal(err)
	}
	if res.GuestOutput != "diag: control plane unreachable" || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "timed out") {
		t.Fatalf("res = %+v", res)
	}
}

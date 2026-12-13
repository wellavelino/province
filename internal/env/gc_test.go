package env

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
)

// clock makes r's Manager read *now.
func clock(r *rig) *time.Time {
	now := fixedNow
	r.m.Now = func() time.Time { return now }
	return &now
}

func TestMetadataLifetimeRoundTrip(t *testing.T) {
	r := newRig(t)
	exp := fixedNow.Add(2 * time.Hour)
	seed(t, r, Metadata{Name: "a", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "a", Status: StatusBootstrapped, TTL: "2h0m0s", ExpiresAt: exp, Protected: true},
		Metadata{Name: "b", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "b", Status: StatusBootstrapped})
	md := r.metadata(t, "a")
	if md.TTL != "2h0m0s" || !md.ExpiresAt.Equal(exp) || !md.Protected {
		t.Fatalf("round trip: %+v", md)
	}
	b, err := os.ReadFile(r.dir("a") + "/" + MetadataFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"expires_at": "2026-11-08T12:15:00Z"`) || !strings.Contains(string(b), `"protected": true`) {
		t.Fatalf("province.json:\n%s", b)
	}
	b, err = os.ReadFile(r.dir("b") + "/" + MetadataFile)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ttl", "expires_at", "protected"} {
		if _, ok := raw[k]; ok {
			t.Errorf("unset %s written: %s", k, b)
		}
	}
}

func TestCreateTTLStartsAtApply(t *testing.T) {
	r := newRig(t)
	now := clock(r)
	plan, err := r.m.Create(ctx, CreateOpts{Name: "demo", TTL: 90 * time.Minute, Protect: true})
	if err != nil {
		t.Fatal(err)
	}
	if plan.TTL != "1h30m0s" || !plan.ExpiresAt.IsZero() || !plan.Protected || exists(r, "demo") {
		t.Fatalf("plan: %+v, exists %v", plan, exists(r, "demo"))
	}
	*now = now.Add(time.Hour + 300*time.Millisecond)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", TTL: 90 * time.Minute, Protect: true, Apply: true}); err != nil {
		t.Fatal(err)
	}
	md := r.metadata(t, "demo")
	want := fixedNow.Add(2*time.Hour + 30*time.Minute + time.Second) // rounded up to the second
	if !md.ExpiresAt.Equal(want) || md.ExpiresAt.Location() != time.UTC || !md.Protected {
		t.Fatalf("apply: expires %v, want %v (%+v)", md.ExpiresAt, want, md)
	}

	if _, err := r.m.Create(ctx, CreateOpts{Name: "x", TTL: -time.Second}); errs.KindOf(err) != errs.Refused {
		t.Fatalf("negative ttl: %v", err)
	}
}

func TestCreateApplyWithShortTTL(t *testing.T) {
	r := newRig(t)
	now := clock(r)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true, TTL: time.Second}); err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "demo"); !md.ExpiresAt.Equal(fixedNow.Add(time.Second)) {
		t.Fatalf("expires %v", md.ExpiresAt)
	}
	r.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	if v, _ := r.m.Show(ctx, "demo"); v.Expired {
		t.Fatal("expired at once")
	}
	*now = now.Add(time.Second)
	if v, _ := r.m.Show(ctx, "demo"); !v.Expired {
		t.Fatal("not expired after its ttl")
	}
}

func TestListExpired(t *testing.T) {
	r := newRig(t)
	now := clock(r)
	seed(t, r,
		Metadata{Name: "a", Backend: "incus", Host: "box1", Status: StatusPlanned, ExpiresAt: fixedNow.Add(time.Hour)},
		Metadata{Name: "b", Backend: "incus", Host: "box1", Status: StatusPlanned, ExpiresAt: fixedNow.Add(-time.Minute)},
		Metadata{Name: "c", Backend: "incus", Host: "box1", Status: StatusPlanned},
	)
	expired := func() map[string]bool {
		views, err := r.m.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]bool{}
		for _, v := range views {
			got[v.Name] = v.Expired
		}
		return got
	}
	if got := expired(); got["a"] || !got["b"] || got["c"] {
		t.Fatalf("now: %v", got)
	}
	*now = now.Add(time.Hour)
	if got := expired(); !got["a"] || !got["b"] || got["c"] {
		t.Fatalf("an hour later: %v", got)
	}
}

// expiredEnvs seeds three expired bootstrapped envs (a, b on box1; p
// protected) and one live one (z).
func expiredEnvs(t *testing.T, r *rig) {
	t.Helper()
	past := fixedNow.Add(-time.Minute)
	seed(t, r,
		Metadata{Name: "a", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "a", Status: StatusBootstrapped, ExpiresAt: past},
		Metadata{Name: "b", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "b", Status: StatusBootstrapped, ExpiresAt: past},
		Metadata{Name: "p", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "p", Status: StatusBootstrapped, ExpiresAt: past, Protected: true},
		Metadata{Name: "z", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "z", Status: StatusBootstrapped, ExpiresAt: fixedNow.Add(time.Hour)},
	)
	r.incus["box1"].List = []incus.Instance{
		{Name: "a", Status: "stopped", Type: incus.TypeContainer, Env: "a"},
		{Name: "b", Status: "stopped", Type: incus.TypeContainer, Env: "b"},
		{Name: "p", Status: "stopped", Type: incus.TypeContainer, Env: "p"},
		{Name: "z", Status: "stopped", Type: incus.TypeContainer, Env: "z"},
	}
}

func exists(r *rig, name string) bool {
	_, err := os.Stat(r.dir(name))
	return err == nil
}

func TestGCDryRunTouchesNothing(t *testing.T) {
	r := newRig(t)
	clock(r)
	expiredEnvs(t, r)
	res, err := r.m.GC(ctx, false)
	if res != nil || errs.KindOf(err) != errs.Refused || errs.ExitCode(err) != 2 {
		t.Fatalf("res %+v, err %v", res, err)
	}
	for _, s := range []string{"2 expired env(s)", "a, b", "skipping protected: p", "--yes"} {
		if !strings.Contains(err.Error(), s) {
			t.Errorf("message lacks %q: %v", s, err)
		}
	}
	if r.mutations() != 0 || r.apiCalls() != 0 {
		t.Fatalf("calls: %v", r.j.Entries())
	}
}

func TestGCNothingExpired(t *testing.T) {
	r := newRig(t)
	clock(r)
	seed(t, r,
		Metadata{Name: "z", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "z", Status: StatusBootstrapped, ExpiresAt: fixedNow.Add(time.Hour)},
		Metadata{Name: "p", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "p", Status: StatusBootstrapped, ExpiresAt: fixedNow, Protected: true},
	)
	for _, yes := range []bool{false, true} {
		res, err := r.m.GC(ctx, yes)
		if err != nil || len(res.Envs) != 1 || res.Envs[0].Outcome != GCSkipped || res.Envs[0].Reason != "protected" {
			t.Fatalf("yes=%v: %+v, %v", yes, res, err)
		}
	}
	if r.mutations() != 0 || !exists(r, "p") || !exists(r, "z") {
		t.Fatalf("calls: %v", r.j.Entries())
	}
}

func TestGCDestroysExpiredAndContinuesPastAFailure(t *testing.T) {
	r := newRig(t)
	clock(r)
	expiredEnvs(t, r)
	r.incus["box1"].Fail = func(c string) error {
		if c == "box1 DeleteInstance a" {
			return errors.New("incus delete: lock held")
		}
		return nil
	}
	res, err := r.m.GC(ctx, true)
	if err == nil || errs.ExitCode(err) != 1 || res == nil {
		t.Fatalf("res %+v, err %v", res, err)
	}
	got := map[string]GCEnv{}
	for _, e := range res.Envs {
		got[e.Name] = e
	}
	if len(got) != 3 || got["a"].Outcome != GCFailed || !strings.Contains(got["a"].Error, "lock held") || got["a"].Code != errs.Failed ||
		got["b"].Outcome != GCDestroyed || got["p"].Outcome != GCSkipped || res.Failed != 1 {
		t.Fatalf("result: %+v", res)
	}
	if !exists(r, "a") || exists(r, "b") || !exists(r, "p") || !exists(r, "z") {
		t.Fatal("wrong state dirs removed")
	}
}

// An env renewed (or protected) after GC selected it, while an earlier
// destroy ran, is skipped: GC rechecks the record before destroying.
func TestGCRechecksBeforeEachDestroy(t *testing.T) {
	r := newRig(t)
	r.m.GCConcurrency = 1
	clock(r)
	expiredEnvs(t, r)
	seed(t, r, Metadata{Name: "c", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "c", Status: StatusBootstrapped, ExpiresAt: fixedNow.Add(-time.Minute)})
	r.incus["box1"].List = append(r.incus["box1"].List, incus.Instance{Name: "c", Status: "stopped", Type: incus.TypeContainer, Env: "c"})
	r.incus["box1"].Fail = func(c string) error {
		if c == "box1 DeleteInstance a" {
			b := r.metadata(t, "b")
			b.ExpiresAt = fixedNow.Add(time.Hour)
			cm := r.metadata(t, "c")
			cm.Protected = true
			seed(t, r, *b, *cm)
		}
		return nil
	}
	res, err := r.m.GC(ctx, true)
	if err != nil {
		t.Fatalf("res %+v, err %v", res, err)
	}
	got := map[string]GCEnv{}
	for _, e := range res.Envs {
		got[e.Name] = e
	}
	if got["a"].Outcome != GCDestroyed || got["b"].Outcome != GCSkipped || got["b"].Reason != "not expired" ||
		got["c"].Outcome != GCSkipped || got["c"].Reason != "protected" || res.Failed != 0 {
		t.Fatalf("result: %+v", res)
	}
	if exists(r, "a") || !exists(r, "b") || !exists(r, "c") {
		t.Fatal("wrong state dirs removed")
	}
	for _, e := range r.j.Entries() {
		if strings.Contains(e, r.dir("b")) || strings.Contains(e, r.dir("c")) {
			t.Errorf("renewed or protected env touched: %s", e)
		}
	}
}

func TestGCReportsDestroyRefusals(t *testing.T) {
	r := newRig(t)
	clock(r)
	seed(t, r, Metadata{Name: "m", Backend: "proxmox", Host: "box2", Instance: "m", Status: StatusBootstrapped, ExpiresAt: fixedNow})
	res, err := r.m.GC(ctx, true)
	if err == nil || len(res.Envs) != 1 || res.Envs[0].Outcome != GCFailed || res.Envs[0].Code != errs.Refused ||
		!strings.Contains(res.Envs[0].Error, "proxmox-transport") {
		t.Fatalf("res %+v, err %v", res, err)
	}
	if r.mutations() != 0 || !exists(r, "m") {
		t.Fatalf("calls: %v", r.j.Entries())
	}
}

func TestProtectRefusesDestroy(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	if res, err := r.m.Protect("demo", true); err != nil || !res.Protected {
		t.Fatalf("protect: %+v, %v", res, err)
	}
	_, err := r.m.Destroy(ctx, "demo")
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "province env protect demo --off") {
		t.Fatalf("destroy: %v", err)
	}
	if r.mutations() != 0 || r.apiCalls() != 0 || !exists(r, "demo") {
		t.Fatalf("calls: %v", r.j.Entries())
	}
	if res, err := r.m.Protect("demo", false); err != nil || res.Protected || r.metadata(t, "demo").Protected {
		t.Fatalf("unprotect: %+v, %v", res, err)
	}
	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatalf("destroy after --off: %v", err)
	}
	if _, err := r.m.Protect("nope", true); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown env: %v", err)
	}
}

// slowBootstrap makes r's bootstrap exec on box1 take d on the clock now,
// and fail with err (nil: succeed).
func slowBootstrap(r *rig, now *time.Time, d time.Duration, err error) {
	r.incus["box1"].Fail = func(call string) error {
		if strings.HasSuffix(call, " bash -s") {
			*now = now.Add(d)
			return err
		}
		return nil
	}
}

func TestCreateTTLStartsWhenReady(t *testing.T) {
	r := newRig(t)
	now := clock(r)
	slowBootstrap(r, now, 5*time.Minute, nil)
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true, TTL: 6 * time.Minute, Protect: true, Docker: true})
	if err != nil {
		t.Fatal(err)
	}
	// The clock starts once the bootstrap is done, not when --apply started.
	want := fixedNow.Add(11 * time.Minute)
	if md := r.metadata(t, "demo"); !md.ExpiresAt.Equal(want) || md.ExpiresAt.Location() != time.UTC {
		t.Fatalf("expires %v, want %v", md.ExpiresAt, want)
	}
	if res.TTL != "6m0s" || !res.ExpiresAt.Equal(want) || !res.Protected || !res.Docker {
		t.Fatalf("result: ttl %q expires %v protected %v docker %v", res.TTL, res.ExpiresAt, res.Protected, res.Docker)
	}
}

func TestCreateTTLRerunKeepsExpiry(t *testing.T) {
	r := newRig(t)
	now := clock(r)
	slowBootstrap(r, now, time.Minute, errors.New("boom"))
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true, TTL: time.Hour}); err == nil {
		t.Fatal("bootstrap did not fail")
	}
	// A failed create keeps the expiry set when --apply started, so
	// env gc still collects it.
	first := fixedNow.Add(time.Hour)
	if md := r.metadata(t, "demo"); md.Status != StatusBootstrapFailed || !md.ExpiresAt.Equal(first) {
		t.Fatalf("after failure: %+v", md)
	}
	// A re-run without --ttl does not restart the clock.
	slowBootstrap(r, now, time.Minute, nil)
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "demo"); !md.ExpiresAt.Equal(first) || !res.ExpiresAt.Equal(first) {
		t.Fatalf("re-run: expires %v (result %v), want %v", md.ExpiresAt, res.ExpiresAt, first)
	}
}

func TestCreatePlanReportsLifetime(t *testing.T) {
	r := newRig(t)
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo", TTL: 6 * time.Minute, Protect: true, Docker: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.TTL != "6m0s" || !res.ExpiresAt.IsZero() || !res.Protected || !res.Docker {
		t.Fatalf("plan result: ttl %q expires %v protected %v docker %v", res.TTL, res.ExpiresAt, res.Protected, res.Docker)
	}
}

func TestGCDestroysHealthyEnvsDespiteCorruptMetadata(t *testing.T) {
	r := newRig(t)
	clock(r)
	expiredEnvs(t, r)
	if err := mkdirAll(r.dir("corrupt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.dir("corrupt")+"/"+MetadataFile, []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := r.m.GC(ctx, true)
	if err == nil || res == nil || res.Failed != 1 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if exists(r, "a") || exists(r, "b") {
		t.Fatal("healthy expired envs were not destroyed")
	}
}

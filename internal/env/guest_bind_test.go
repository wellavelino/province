package env

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
)

// Incus: an instance of the env's name without province's marker is not the env's.
func TestIncusEnvIsBoundByItsMarker(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Host: "box", Instance: "api", Status: StatusBootstrapped})
	box.List = []incus.Instance{{Name: "api", Type: "container", Status: "running", Env: "someone-else"}}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}

	v, err := r.m.Show(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if v.LiveStatus != LiveUnknown || !strings.Contains(v.Error, "user.province.env") {
		t.Fatalf("show: live_status=%q error=%q", v.LiveStatus, v.Error)
	}
	vs, err := r.m.List(ctx)
	if err != nil || len(vs) != 1 || vs[0].LiveStatus != LiveUnknown || !strings.Contains(vs[0].Error, "user.province.env") {
		t.Fatalf("list: %+v, %v", vs, err)
	}
	before := len(r.j.Entries())
	if _, err := r.m.Expose(ctx, "api", 3000); errs.KindOf(err) != errs.Preflight {
		t.Fatalf("expose: err = %v", err)
	}
	if _, err := r.m.Provision(ctx, "api", ""); errs.KindOf(err) != errs.Preflight {
		t.Fatalf("provision: err = %v", err)
	}
	if _, err := r.m.Destroy(ctx, "api"); errs.KindOf(err) != errs.Preflight {
		t.Fatalf("destroy: err = %v", err)
	}
	for _, e := range r.j.Entries()[before:] {
		if strings.Contains(e, "Exec") || strings.HasPrefix(e, "tofu Destroy") {
			t.Fatalf("acted on another instance: %v", r.j.Entries()[before:])
		}
	}
	if _, err := os.Stat(r.dir("api")); err != nil {
		t.Fatal("state dir removed")
	}
}

// An instance with the right user.province.env marker and kind is acted on normally.
func TestEnvGuestWithMatchingMarkerIsUsed(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	r.incus["box1"].ExecOuts = map[string]string{statusCmd: statusFunnelOK}
	if _, err := r.m.Expose(ctx, "demo", 3000); err != nil {
		t.Fatal(err)
	}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(r.j.Entries(), func(e string) bool { return strings.HasPrefix(e, "tofu Destroy") }) {
		t.Fatalf("no tofu destroy: %v", r.j.Entries())
	}
}

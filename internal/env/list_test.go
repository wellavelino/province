package env

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
)

func seed(t *testing.T, r *rig, mds ...Metadata) {
	t.Helper()
	for i := range mds {
		md := mds[i]
		if err := mkdirAll(r.dir(md.Name)); err != nil {
			t.Fatal(err)
		}
		if err := r.m.writeMetadata(r.dir(md.Name), &md); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListOneCallPerHostAndUnreachableIsUnknown(t *testing.T) {
	r := newRig(t)
	seed(t, r,
		Metadata{Name: "a", Host: "box1", Instance: "a", Status: StatusBootstrapped},
		Metadata{Name: "b", Host: "box1", Instance: "b", Status: StatusBootstrapFailed},
		Metadata{Name: "c", Host: "box1", Instance: "c", Status: StatusBootstrapped},
		Metadata{Name: "d", Host: "box2", Instance: "d", Status: StatusBootstrapped},
		Metadata{Name: "e", Host: "box1", Status: StatusPlanned},
	)
	r.incus["box1"].List = []incus.Instance{
		{Name: "a", Status: "running", Type: incus.TypeContainer, Env: "a"},
		{Name: "b", Status: "stopped", Type: incus.TypeContainer, Env: "b"},
		{Name: "c", Status: "running", Type: incus.TypeVM, Env: "c"}, // wrong type: not ours
	}
	r.incus["box2"].Fail = func(string) error { return errors.New("dial tcp: i/o timeout") }

	views, err := r.m.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range views {
		got[v.Name] = v.LiveStatus
	}
	want := map[string]string{"a": "running", "b": "stopped", "c": LiveMissing, "d": LiveUnknown, "e": LiveNotCreated}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: live = %q, want %q", k, got[k], w)
		}
	}
	if views[0].Name != "a" || views[0].SSH != "ssh dev@a" || views[1].SSH != "" {
		t.Errorf("order/ssh: %+v", views[:2])
	}
	if !strings.Contains(views[3].Error, "i/o timeout") {
		t.Errorf("d error = %q", views[3].Error)
	}
	if n := len(r.incus["box1"].Calls()); n != 1 {
		t.Errorf("box1 API calls = %d, want 1", n)
	}
	if n := len(r.incus["box2"].Calls()); n != 1 {
		t.Errorf("box2 API calls = %d, want 1", n)
	}
}

func TestListEmptyStateDir(t *testing.T) {
	r := newRig(t)
	views, err := r.m.List(ctx)
	if err != nil || views == nil || len(views) != 0 {
		t.Fatalf("views = %v, %v", views, err)
	}
}

func TestShow(t *testing.T) {
	r := newRig(t)
	seed(t, r, Metadata{Name: "demo", Host: "box1", Instance: "demo", Status: StatusBootstrapped, TailscaleIP: "100.64.0.7"})
	r.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	v, err := r.m.Show(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if v.LiveStatus != "running" || v.SSH != "ssh dev@demo" || v.TailscaleIP != "100.64.0.7" {
		t.Fatalf("view = %+v", v)
	}

	r.incus["box1"].Fail = func(string) error { return errors.New("connection refused") }
	v, err = r.m.Show(ctx, "demo")
	if err != nil || v.LiveStatus != LiveUnknown || v.Error == "" {
		t.Fatalf("unreachable: %+v, %v", v, err)
	}

	seed(t, r, Metadata{Name: "gone", Host: "box9", Instance: "gone", Status: StatusBootstrapped})
	v, err = r.m.Show(ctx, "gone")
	if err != nil || v.LiveStatus != LiveUnknown || !strings.Contains(v.Error, "box9") {
		t.Fatalf("host not in config: %+v, %v", v, err)
	}

	_, err = r.m.Show(ctx, "nope")
	if err == nil || errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("unknown env: %v", err)
	}
}

func TestListToleratesCorruptMetadataAndSuffixedSSHHint(t *testing.T) {
	r := newRig(t)
	seed(t, r, Metadata{
		Name:         "demo",
		Host:         "box1",
		Instance:     "demo",
		Status:       StatusBootstrapped,
		TailscaleIP:  "100.64.0.7",
		TailscaleDNS: "demo-1.tail-abc.ts.net",
	})
	if err := mkdirAll(r.dir("broken")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir("broken"), MetadataFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	views, err := r.m.List(ctx)
	if err != nil {
		t.Fatalf("list failed on corrupt entry: %v", err)
	}
	if len(views) != 2 {
		t.Fatalf("views = %+v", views)
	}
	byName := map[string]View{}
	for _, v := range views {
		byName[v.Name] = v
	}
	if byName["broken"].LiveStatus != LiveUnknown || byName["broken"].Error == "" {
		t.Fatalf("broken view = %+v", byName["broken"])
	}
	if byName["demo"].LiveStatus != "running" || byName["demo"].SSH != "ssh dev@demo-1" {
		t.Fatalf("demo view = %+v", byName["demo"])
	}
}

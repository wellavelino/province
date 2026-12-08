package env

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
)

// untrust makes the Incus host box isolated and untrusted, with its own tag.
func untrust(r *rig, f *incustest.Fake) {
	isolate(r, f)
	h := &r.m.Cfg.Hosts[2]
	h.Untrusted, h.Tag = true, "tag:agent"
}

func TestUntrustedCreateDefaults(t *testing.T) {
	r := newRig(t)
	clock(r)
	box := withIncus(t, r)
	untrust(r, box)
	// No --kind, no --ttl: a VM with the host's cap. Docker is allowed: a
	// VM needs no container security keys for it.
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Docker: true}); err != nil {
		t.Fatal(err)
	}
	md := r.metadata(t, "api")
	if md.Kind != KindVM || !md.Isolated || !md.Untrusted || md.TTL != "24h0m0s" || md.Tag != "tag:agent" || !md.Docker {
		t.Fatalf("metadata = %+v", md)
	}
	tf, _ := os.ReadFile(filepath.Join(r.dir("api"), "main.tf.json"))
	if s := string(tf); !strings.Contains(s, `"virtual-machine"`) || !strings.Contains(s, "security.acls") || strings.Contains(s, "security.nesting") {
		t.Fatalf("main.tf.json = %s", s)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "api"); !md.ExpiresAt.Equal(fixedNow.Add(24 * time.Hour)) {
		t.Fatalf("expires_at = %s", md.ExpiresAt)
	}

	// A shorter --ttl is kept.
	if _, err := r.m.Create(ctx, CreateOpts{Name: "short", Host: "box", TTL: 2 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "short"); md.TTL != "2h0m0s" {
		t.Fatalf("ttl = %s", md.TTL)
	}
}

func TestUntrustedCreateRefusals(t *testing.T) {
	cases := map[string]struct {
		seed *Metadata
		o    CreateOpts
		want string
	}{
		"lxc":                      {o: CreateOpts{Kind: KindLXC}, want: "--kind lxc"},
		"expose":                   {o: CreateOpts{Expose: 3000, Yes: true}, want: "publish"},
		"long ttl":                 {o: CreateOpts{TTL: 48 * time.Hour}, want: "max_ttl"},
		"protect":                  {o: CreateOpts{Protect: true}, want: "--protect"},
		"recorded lxc":             {seed: &Metadata{Kind: KindLXC}, o: CreateOpts{Apply: true}, want: "--kind lxc"},
		"recorded port":            {seed: &Metadata{Kind: KindVM, ExposePort: 3000}, o: CreateOpts{Apply: true, Yes: true}, want: "publish"},
		"recorded ttl":             {seed: &Metadata{Kind: KindVM, TTL: "48h0m0s"}, o: CreateOpts{Apply: true}, want: "max_ttl"},
		"recorded lxc, --kind lxc": {seed: &Metadata{Kind: KindLXC}, o: CreateOpts{Kind: KindLXC}, want: "--kind lxc"},
		"recorded protected":       {seed: &Metadata{Kind: KindVM, Protected: true}, o: CreateOpts{Apply: true}, want: "protected"},
		"recorded other tag":       {seed: &Metadata{Kind: KindVM, Status: StatusBootstrapFailed, VMID: 0, Tag: "tag:dev"}, o: CreateOpts{Apply: true}, want: "tag:dev"},
		"counting ttl too long":    {seed: &Metadata{Kind: KindVM, Status: StatusBootstrapFailed, TTL: "48h0m0s", ExpiresAt: fixedNow.Add(time.Hour), Tag: "tag:agent"}, o: CreateOpts{Apply: true}, want: "destroy it and plan it again"},
		"ttl renewal":              {seed: &Metadata{Kind: KindVM, Status: StatusBootstrapFailed, TTL: "24h0m0s", ExpiresAt: fixedNow.Add(time.Hour), Tag: "tag:agent"}, o: CreateOpts{Apply: true, TTL: time.Hour}, want: "already counting"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			box := withIncus(t, r)
			untrust(r, box)
			var before []byte
			if c.seed != nil {
				md := *c.seed
				md.Name, md.Host, md.Backend = "api", "box", "incus"
				if md.Status == "" {
					md.Status = StatusPlanned
				}
				seed(t, r, md)
				before, _ = os.ReadFile(filepath.Join(r.dir("api"), MetadataFile))
			}
			o := c.o
			o.Name, o.Host = "api", "box"
			_, err := r.m.Create(ctx, o)
			if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "untrusted host box") {
				t.Fatalf("err = %v (kind %s)", err, errs.KindOf(err))
			}
			if r.mutations() != 0 || len(box.Calls()) != 0 || len(r.tofuHosts) != 0 {
				t.Fatalf("acted: %v, incus %v, tofu %v", r.j.Entries(), box.Calls(), r.tofuHosts)
			}
			after, _ := os.ReadFile(filepath.Join(r.dir("api"), MetadataFile))
			if string(after) != string(before) {
				t.Fatalf("record changed:\n%s\n->\n%s", before, after)
			}
		})
	}
}

func TestUntrustedExposeRefused(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	untrust(r, box)
	seed(t, r, Metadata{Name: "api", Host: "box", Backend: "incus", Kind: KindVM, Instance: "api", Status: StatusBootstrapped, TailscaleIP: "100.64.0.9", Untrusted: true})
	_, err := r.m.Expose(ctx, "api", 3000)
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("err = %v", err)
	}
	// Recorded untrusted, host no longer untrusted: still refused.
	r.m.Cfg.Hosts[2].Untrusted = false
	if _, err := r.m.Expose(ctx, "api", 3000); errs.KindOf(err) != errs.Refused {
		t.Fatalf("recorded untrusted: %v", err)
	}
	if len(box.Calls()) != 0 || r.mutations() != 0 {
		t.Fatalf("expose touched the host: %v %v", box.Calls(), r.j.Entries())
	}
	// Unexpose, the safe direction, still reaches the guest.
	box.List = []incus.Instance{{Name: "api", Type: "virtual-machine", Status: "running", Env: "api"}}
	_, _ = r.m.Unexpose(ctx, "api")
	if len(box.Calls()) == 0 {
		t.Fatal("unexpose was refused on an untrusted env")
	}
}

func TestUntrustedProtectRefused(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	untrust(r, box)
	seed(t, r, Metadata{Name: "api", Host: "box", Backend: "incus", Kind: KindVM, Status: StatusPlanned, Untrusted: true},
		Metadata{Name: "old", Host: "box", Backend: "incus", Kind: KindVM, Status: StatusPlanned, Protected: true})
	if _, err := r.m.Protect("api", true); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "untrusted") {
		t.Fatalf("protect: %v", err)
	}
	if r.metadata(t, "api").Protected {
		t.Fatal("protected anyway")
	}
	// Either half refuses: recorded untrusted on a host no longer untrusted,
	// and an unrecorded env on an untrusted host.
	r.m.Cfg.Hosts[2].Untrusted = false
	if _, err := r.m.Protect("api", true); errs.KindOf(err) != errs.Refused {
		t.Fatalf("recorded untrusted: %v", err)
	}
	r.m.Cfg.Hosts[2].Untrusted = true
	seed(t, r, Metadata{Name: "fresh", Host: "box", Backend: "incus", Kind: KindVM, Status: StatusPlanned})
	if _, err := r.m.Protect("fresh", true); errs.KindOf(err) != errs.Refused {
		t.Fatalf("untrusted host: %v", err)
	}
	// --off is the safe direction.
	if _, err := r.m.Protect("old", false); err != nil {
		t.Fatalf("protect --off: %v", err)
	}
}

// free_page_reporting on the host reaches the VM's config.
func TestFreePageReportingReachesTheVM(t *testing.T) {
	for _, on := range []bool{true, false} {
		r := newRig(t)
		clock(r)
		box := withIncus(t, r)
		untrust(r, box)
		r.m.Cfg.Hosts[2].FreePageReporting = on
		if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"}); err != nil {
			t.Fatal(err)
		}
		tf, _ := os.ReadFile(filepath.Join(r.dir("api"), "main.tf.json"))
		if got := strings.Contains(string(tf), `free-page-reporting = \"on\"`); got != on {
			t.Fatalf("free_page_reporting %v: main.tf.json = %s", on, tf)
		}
	}
}

// free_page_reporting is recorded while the env is planned and kept once
// applied: turning it on later must not plan a raw.qemu.conf change on a
// running VM.
func TestFreePageReportingIsKeptOnceApplied(t *testing.T) {
	r := newRig(t)
	clock(r)
	box := withIncus(t, r)
	untrust(r, box)
	// A VM applied before the host setting was turned on, whose bootstrap
	// failed: the retry re-applies its tofu config.
	seed(t, r, Metadata{Name: "api", Host: "box", Backend: "incus", Kind: KindVM, Status: StatusBootstrapFailed,
		Tag: "tag:agent", TTL: "24h0m0s", ExpiresAt: fixedNow.Add(time.Hour)})
	r.m.Cfg.Hosts[2].FreePageReporting = true
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Apply: true}); err != nil {
		t.Fatal(err)
	}
	tf, _ := os.ReadFile(filepath.Join(r.dir("api"), "main.tf.json"))
	if strings.Contains(string(tf), "raw.qemu.conf") || r.metadata(t, "api").FreePageReporting {
		t.Fatalf("an applied VM picked up the new host setting:\n%s", tf)
	}
}

// On an untrusted host, a re-run after a failed bootstrap keeps the
// expiry the first --apply set: its ttl is not renewed.
func TestUntrustedRerunKeepsExpiry(t *testing.T) {
	r := newRig(t)
	now := clock(r)
	box := withIncus(t, r)
	untrust(r, box)
	fail := true
	box.Fail = func(call string) error {
		if strings.HasSuffix(call, " bash -s") {
			*now = now.Add(time.Minute)
			if fail {
				return errors.New("boom")
			}
		}
		return nil
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Apply: true, TTL: time.Hour}); err == nil {
		t.Fatal("bootstrap did not fail")
	}
	first := fixedNow.Add(time.Hour)
	if md := r.metadata(t, "api"); !md.ExpiresAt.Equal(first) {
		t.Fatalf("after failure: expires %v", md.ExpiresAt)
	}
	fail = false
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "api"); !md.ExpiresAt.Equal(first) {
		t.Fatalf("re-run: expires %v, want %v", md.ExpiresAt, first)
	}
}

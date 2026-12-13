package env

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
)

// withIncus adds Incus host "box" (remote "box") to the rig.
func withIncus(t *testing.T, r *rig) *incustest.Fake {
	t.Helper()
	r.m.Cfg.Hosts = append(r.m.Cfg.Hosts, config.Host{Name: "box", Backend: config.BackendIncus, Remote: "box",
		Image: config.DefaultIncusImage, StoragePool: "default"})
	f := &incustest.Fake{Name: "box", Journal: r.j, Pools: []string{"default"}, Networks: []string{"incusbr0"},
		ExecOut: "apt noise\nPROVINCE_TS_IP=100.64.0.9\n", ExecOuts: map[string]string{"nproc": "2\n"},
		ServerInfo: incus.Server{Driver: "lxc | qemu"}}
	r.incus["box"] = f
	return f
}

func TestIncusCreateApply(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	res, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Docker: true, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"box HasStoragePool default", "box CreateInstance api", "box Exec api bash -s"}
	if got := r.j.Entries(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	md := r.metadata(t, "api")
	if md.Backend != config.BackendIncus || md.Instance != "api" || md.Status != StatusBootstrapped || md.TailscaleIP != "100.64.0.9" {
		t.Fatalf("metadata = %+v", md)
	}
	if res.Instance != "api" || res.Backend != "incus" || res.SSH != "ssh dev@api" {
		t.Fatalf("result = %+v", res)
	}
	if len(box.Created) != 1 || box.Created[0].Name != "api" || !box.Created[0].Docker || box.Created[0].VM {
		t.Fatalf("created = %+v", box.Created)
	}
	if stdin := box.ExecStdins(); len(stdin) != 1 || !strings.Contains(stdin[0], "TS_AUTHKEY="+authKey) {
		t.Fatal("bootstrap payload did not reach incus exec")
	}
}

func TestIncusPreflight(t *testing.T) {
	r := newRig(t)
	withIncus(t, r)
	r.m.Cfg.Hosts[2].StoragePool = "fast"
	_, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"})
	if errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "storage pool fast") {
		t.Fatalf("pool: %v", err)
	}
	r.m.Cfg.Hosts[2].StoragePool, r.m.Cfg.Hosts[2].Network = "default", "lan"
	_, err = r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"})
	if errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "network lan") {
		t.Fatalf("network: %v", err)
	}
}

func TestIncusListShowAndProvisionRefusalWhenStopped(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r,
		Metadata{Name: "api", Backend: "incus", Host: "box", Instance: "api", Status: StatusBootstrapped},
		Metadata{Name: "gone", Backend: "incus", Host: "box", Instance: "gone", Status: StatusBootstrapped},
		Metadata{Name: "web", Backend: "incus", Host: "box1", Instance: "web", Status: StatusBootstrapped},
	)
	box.List = []incus.Instance{{Name: "api", Type: "container", Status: "stopped", Env: "api"}}
	r.incus["box1"].List = nil
	views, err := r.m.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range views {
		got[v.Name] = v.LiveStatus
	}
	if got["api"] != "stopped" || got["gone"] != LiveMissing || got["web"] != LiveMissing {
		t.Fatalf("live = %v", got)
	}
	v, err := r.m.Show(ctx, "api")
	if err != nil || v.LiveStatus != "stopped" {
		t.Fatalf("show = %+v, %v", v, err)
	}
	_, err = r.m.Provision(ctx, "api", "")
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "incus start box:api") {
		t.Fatalf("provision stopped: %v", err)
	}
}

func TestIncusDestroy(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Host: "box", Instance: "api", Status: StatusBootstrapped, TailscaleIP: "100.64.0.9"})
	box.List = []incus.Instance{{Name: "api", Type: "container", Status: "running", Env: "api"}}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	res, err := r.m.Destroy(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	// Logged out and revoked, the verified instance is stopped at once and deleted.
	want := []string{"box Instances", "box Exec api tailscale logout", "tailnet delete api", "box ForceStop api", "box DeleteInstance api"}
	if got := r.j.Entries(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s", strings.Join(got, "\n"))
	}
	if !res.Destroyed || res.Instance != "api" || len(res.Warnings) != 0 {
		t.Fatalf("res = %+v", res)
	}
	if _, ok := res.Timings["stop"]; !ok {
		t.Fatalf("timings = %v", res.Timings)
	}
	if _, ok := res.Timings["delete"]; !ok {
		t.Fatalf("timings = %v", res.Timings)
	}
}

// A stopped instance is not stopped again.
func TestIncusDestroyStoppedSkipsTheStop(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Host: "box", Instance: "api", Status: StatusBootstrapped, TailscaleIP: "100.64.0.9"})
	box.List = []incus.Instance{{Name: "api", Type: "container", Status: "stopped", Env: "api"}}
	if _, err := r.m.Destroy(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(r.j.Entries(), func(c string) bool { return strings.Contains(c, "ForceStop") }) {
		t.Fatalf("calls:\n%s", strings.Join(r.j.Entries(), "\n"))
	}
}

// A failed stop is a warning: tofu destroy stops the instance itself.
func TestIncusDestroyStopFailureIsAWarning(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Kind: KindVM, Host: "box", Instance: "api", Status: StatusBootstrapped, TailscaleIP: "100.64.0.9"})
	box.List = []incus.Instance{{Name: "api", Type: incus.TypeVM, Status: "running", Env: "api"}}
	box.Fail = func(call string) error {
		if call == "box ForceStop api" {
			return errors.New("boom")
		}
		return nil
	}
	r.m.Tailnet = &fakeTailnet{j: r.j, deleted: true}
	res, err := r.m.Destroy(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Destroyed || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "boom") {
		t.Fatalf("res = %+v", res)
	}
	if got := r.j.Entries(); got[len(got)-1] != "box DeleteInstance api" {
		t.Fatalf("calls:\n%s", strings.Join(got, "\n"))
	}
}

// An instance of the env's name that is not the env's is never touched.
func TestIncusDestroyNeverStopsANamesake(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Host: "box", Instance: "api", Status: StatusBootstrapped, TailscaleIP: "100.64.0.9"})
	box.List = []incus.Instance{{Name: "api", Type: "container", Status: "running", Env: "other"}}
	if _, err := r.m.Destroy(ctx, "api"); err == nil {
		t.Fatal("destroyed a namesake")
	}
	if got := r.j.Entries(); !slices.Equal(got, []string{"box Instances"}) {
		t.Fatalf("calls:\n%s", strings.Join(got, "\n"))
	}
}

func TestEnvOnHostThatChangedBackendIsRefused(t *testing.T) {
	r := newRig(t)
	withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "proxmox", Host: "box", Instance: "api", Status: StatusBootstrapped}) // legacy proxmox record
	if _, err := r.m.Destroy(ctx, "api"); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "proxmox-transport") {
		t.Fatalf("destroy: %v", err)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api"}); err == nil {
		t.Fatal("create on a changed backend accepted")
	}
	if r.mutations() != 0 {
		t.Fatalf("calls: %v", r.j.Entries())
	}
}

func TestIncusExistingEnvRefusalNamesTheInstance(t *testing.T) {
	r := newRig(t)
	withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Host: "box", Instance: "api", Status: StatusBootstrapped})
	_, err := r.m.Create(ctx, CreateOpts{Name: "api", Apply: true})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "already exists on box (instance api)") || strings.Contains(err.Error(), "vmid") {
		t.Fatalf("err = %v", err)
	}
}

// isolate makes host box isolated on incusbr0, on a server that can
// enforce it.
func isolate(r *rig, f *incustest.Fake) {
	h := &r.m.Cfg.Hosts[2]
	h.Network, h.Isolated = "incusbr0", true
	f.ServerInfo.Extensions, f.ServerInfo.Firewall = []string{"network_acl", incus.ExtBridgeACLDevices}, "nftables"
	f.NetworkInfo = map[string]incus.Network{"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.0.100.1/24", "ipv6.address": "fd42::1/64"}}}
}

func TestIncusIsolatedCreate(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	isolate(r, box)
	box.HostAddrs = []string{"203.0.113.7"}
	// Dry-run checks preflight without creating ACL, instance, or state_dir.
	plan, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"box HasStoragePool default", "box HostAddresses", "box Network incusbr0", "box Server"}
	got := box.Calls()
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("calls = %q, want %q", got, want)
	}
	if !strings.Contains(plan.Plan, "ACL province-api") || exists(r, "api") {
		t.Fatalf("plan = %q, exists = %v", plan.Plan, exists(r, "api"))
	}
	// Apply creates ACL then instance, and destroy deletes instance then ACL.
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "api"); !md.Isolated {
		t.Fatalf("metadata = %+v", md)
	}
	if len(box.CreatedACLs) != 1 || box.CreatedACLs[0].Name != "province-api" || box.CreatedACLs[0].Egress[1].Destination != "10.0.100.1,fd42::1" {
		t.Fatalf("created ACLs = %+v", box.CreatedACLs)
	}
	if len(box.Created) != 1 || !box.Created[0].Isolated {
		t.Fatalf("created instances = %+v", box.Created)
	}
	if !strings.Contains(box.CreatedACLs[0].Egress[0].Destination, "-203.0.113.6,203.0.113.8-") {
		t.Fatalf("ACL does not block the host's own address: %+v", box.CreatedACLs[0])
	}
	if _, err := r.m.Destroy(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	calls := box.Calls()
	delInst := slices.Index(calls, "box DeleteInstance api")
	delACL := slices.Index(calls, "box DeleteACL province-api")
	if delInst < 0 || delACL < delInst {
		t.Fatalf("want DeleteInstance before DeleteACL, got %q", calls)
	}
}

func TestIncusIsolatedPreflight(t *testing.T) {
	cases := map[string]struct {
		change func(f *incustest.Fake)
		name   string
		want   string
	}{
		"old incus":    {func(f *incustest.Fake) { f.ServerInfo.Extensions = []string{"network_acl"} }, "api", "lacks API extension network_bridge_acl_devices"},
		"xtables":      {func(f *incustest.Fake) { f.ServerInfo.Firewall = "xtables" }, "api", `"xtables" firewall driver`},
		"not a bridge": {func(f *incustest.Fake) { f.NetworkInfo["incusbr0"] = incus.Network{Type: "macvlan", Managed: true} }, "api", "a macvlan network"},
		"unmanaged":    {func(f *incustest.Fake) { f.NetworkInfo["incusbr0"] = incus.Network{Type: "bridge"} }, "api", "managed bridge"},
		"no addresses": {func(f *incustest.Fake) {
			n := f.NetworkInfo["incusbr0"]
			n.Config = map[string]string{"ipv4.address": "none"}
			f.NetworkInfo["incusbr0"] = n
		}, "api", "no ipv4.address or ipv6.address"},
		"bad address": {func(f *incustest.Fake) {
			n := f.NetworkInfo["incusbr0"]
			n.Config = map[string]string{"ipv4.address": "auto"}
			f.NetworkInfo["incusbr0"] = n
		}, "api", `ipv4.address "auto"`},
		"long env name": {func(*incustest.Fake) {}, strings.Repeat("a", 55), "at most 54 characters"},
		// Without the host's own addresses the ACL could not block them:
		// refuse rather than create an env that can reach the host.
		"host addresses unreadable": {func(f *incustest.Fake) {
			f.Fail = func(call string) error {
				if call == "box HostAddresses" {
					return errors.New("resources: permission denied")
				}
				return nil
			}
		}, "api", "could not read incus remote box's own addresses"},
	}
	for name, c := range cases {
		r := newRig(t)
		box := withIncus(t, r)
		isolate(r, box)
		c.change(box)
		_, err := r.m.Create(ctx, CreateOpts{Name: c.name, Host: "box"})
		if errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want a preflight error with %q", name, err, c.want)
		}
		if r.mutations() != 0 {
			t.Errorf("%s: mutations after a failed preflight: %q", name, r.j.Entries())
		}
	}
	// IPv6 only is enough.
	r := newRig(t)
	box := withIncus(t, r)
	isolate(r, box)
	n := box.NetworkInfo["incusbr0"]
	n.Config = map[string]string{"ipv4.address": "none", "ipv6.address": "fd42::1/64"}
	box.NetworkInfo["incusbr0"] = n
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"}); err != nil {
		t.Fatal(err)
	}
}

// Incus before 6.0.6 (LTS) and 6.22 cannot start an instance in a project
// without features.networks whose bridged NIC carries a network ACL: it
// looks the ACL up in the instance's project (lxc/incus#2918). Preflight
// refuses that, before tofu, and says how to fix it.
func TestIncusIsolatedProject(t *testing.T) {
	cases := []struct {
		project, version string
		isolated, ok     bool
	}{
		{"tasks", "6.0.4", true, false},
		{"tasks", "6.21", true, false},
		{"tasks", "", true, false},
		{"tasks", "6.0.6", true, true},
		{"tasks", "6.22", true, true},
		{"tasks", "7.7", true, true},
		{"default", "6.0.4", true, true},
		{"tasks", "6.0.4", false, true},
	}
	for _, c := range cases {
		name := fmt.Sprintf("project %s, incus %q, isolated %v", c.project, c.version, c.isolated)
		r := newRig(t)
		box := withIncus(t, r)
		isolate(r, box)
		h := &r.m.Cfg.Hosts[2]
		h.Project, h.Isolated = c.project, c.isolated
		box.ServerInfo.Version = c.version
		_, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"})
		if !c.ok {
			if errs.KindOf(err) != errs.Preflight {
				t.Errorf("%s: err = %v, want a preflight error", name, err)
				continue
			}
			for _, s := range []string{"host box", "project tasks", fmt.Sprintf("Incus %q", c.version), "6.0.6", "6.22", "project:"} {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("%s: error lacks %q: %v", name, s, err)
				}
			}
			if r.mutations() != 0 {
				t.Errorf("%s: mutations after a failed preflight: %q", name, r.j.Entries())
			}
			if _, err := os.Stat(r.dir("api")); !os.IsNotExist(err) {
				t.Errorf("%s: env directory left behind: %v", name, err)
			}
			got := box.Calls()
			want := []string{"box HasStoragePool default", "box HostAddresses", "box Network incusbr0", "box Server"}
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("%s: calls = %q, want %q", name, got, want)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
	}
}

// An Incus env's expose and unexpose results name its instance and carry
// no vmid.
func TestIncusExposeResultNamesTheInstance(t *testing.T) {
	r := newRig(t)
	box := withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Host: "box", Instance: "api", Status: StatusBootstrapped, TailscaleIP: "100.64.0.9"})
	box.List = []incus.Instance{{Name: "api", Type: "container", Status: "running", Env: "api"}}
	box.ExecOuts = map[string]string{statusCmd: strings.ReplaceAll(statusFunnelOK, "demo", "api")}
	res, err := r.m.Expose(ctx, "api", 3000)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	if !strings.Contains(string(b), `"instance":"api"`) || strings.Contains(string(b), `"vmid"`) {
		t.Fatalf("expose JSON = %s", b)
	}
	un, err := r.m.Unexpose(ctx, "api")
	if err != nil {
		t.Fatal(err)
	}
	if b, _ = json.Marshal(un); !strings.Contains(string(b), `"instance":"api"`) || strings.Contains(string(b), `"vmid"`) {
		t.Fatalf("unexpose JSON = %s", b)
	}
}

// Messages about a VM env's guest call it a VM.
func TestVMEnvMessagesSayVM(t *testing.T) {
	r := newRig(t)
	withIncus(t, r)
	seed(t, r, Metadata{Name: "api", Backend: "incus", Kind: KindVM, Host: "box", Instance: "api", Status: StatusBootstrapped})
	if _, err := r.m.Unexpose(ctx, "api"); errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "env api's VM (") {
		t.Fatalf("unexpose of a missing VM: %v", err)
	}
	if _, err := r.m.Destroy(ctx, "api"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.log.String(), "api's VM is gone from box") {
		t.Fatalf("log:\n%s", r.log)
	}
}

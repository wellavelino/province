package incus

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run/runtest"
)

func TestExecArgvAndStdin(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus"}, runtest.Response{Stdout: "ok"})
	c := &CLI{Runner: f, Remote: "box", Project: "dev"}
	var out strings.Builder
	if err := c.Exec(context.Background(), "api", strings.NewReader("echo hi"), &out, "bash", "-s"); err != nil {
		t.Fatal(err)
	}
	calls := f.Calls()
	want := []string{"incus", "--project", "dev", "exec", "box:api", "-T", "--", "bash", "-s"}
	if len(calls) != 1 || !slices.Equal(calls[0].Argv, want) || calls[0].Stdin != "echo hi" || out.String() != "ok" {
		t.Fatalf("calls = %+v, out = %q", calls, out.String())
	}
}

func TestExecFailureNamesInstanceAndRemote(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus"}, runtest.Response{Code: 1, Stderr: "Error: Instance not running"})
	err := (&CLI{Runner: f, Remote: "box"}).Exec(context.Background(), "api", nil, nil, "true")
	if err == nil || !strings.Contains(err.Error(), "api on remote box") || strings.Contains(err.Error(), "not running") {
		t.Fatalf("err = %v", err)
	}
	// The guest's stderr is data, apart from province's message.
	if got := errs.GuestOutput(err); got != "Error: Instance not running" {
		t.Fatalf("guest output = %q", got)
	}
	if got := f.Calls()[0].Argv; slices.Contains(got, "--project") {
		t.Errorf("no project configured, argv = %q", got)
	}
}

func TestInstancesLowercasesStatus(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus", "query", "box:/1.0/instances?project=dev&recursion=1"},
		runtest.Response{Stdout: `[{"name":"api","type":"container","status":"Running","config":{"user.province.env":"api"}},{"name":"db","type":"container","status":"Stopped"}]`})
	got, err := (&CLI{Runner: f, Remote: "box", Project: "dev"}).Instances(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != (Instance{Name: "api", Type: "container", Status: "running", Env: "api"}) || got[1].Env != "" || got[1].Status != "stopped" {
		t.Fatalf("got %+v", got)
	}
}

func TestHasStoragePoolAndNetwork(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: `[{"name":"default"}]`})
	f.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: `[{"name":"incusbr0"}]`})
	c := &CLI{Runner: f, Remote: "local"}
	ctx := context.Background()
	if ok, err := c.HasStoragePool(ctx, "default"); !ok || err != nil {
		t.Errorf("default pool: %v %v", ok, err)
	}
	if ok, err := c.HasStoragePool(ctx, "fast"); ok || err != nil {
		t.Errorf("fast pool: %v %v", ok, err)
	}
	if ok, err := c.HasNetwork(ctx, "incusbr0"); !ok || err != nil {
		t.Errorf("network: %v %v", ok, err)
	}
}

func TestQueryBadJSON(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus", "query"}, runtest.Response{Stdout: "not json"})
	if _, err := (&CLI{Runner: f, Remote: "box"}).Instances(context.Background()); err == nil || !strings.Contains(err.Error(), "bad JSON") {
		t.Fatalf("err = %v", err)
	}
}

func TestServerAndNetwork(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus", "query", "box:/1.0?project=dev&recursion=1"},
		runtest.Response{Stdout: `{"api_extensions":["network_acl","network_bridge_acl_devices"],"environment":{"driver":"lxc | qemu","firewall":"nftables","server_version":"6.0.7"}}`})
	f.On([]string{"incus", "query", "box:/1.0/networks/incusbr0?project=dev&recursion=1"},
		runtest.Response{Stdout: `{"name":"incusbr0","type":"bridge","managed":true,"config":{"ipv4.address":"10.0.100.1/24","ipv6.address":"none"}}`})
	c := &CLI{Runner: f, Remote: "box", Project: "dev"}
	ctx := context.Background()
	s, err := c.Server(ctx)
	if err != nil || s.Firewall != "nftables" || !slices.Contains(s.Extensions, ExtBridgeACLDevices) || s.Version != "6.0.7" || s.Driver != "lxc | qemu" || !s.VMs() {
		t.Fatalf("server = %+v, %v", s, err)
	}
	n, err := c.Network(ctx, "incusbr0")
	if err != nil || n.Type != "bridge" || !n.Managed || n.Config["ipv4.address"] != "10.0.100.1/24" {
		t.Fatalf("network = %+v, %v", n, err)
	}
}

// A server runs VMs only when its instance drivers include qemu: Incus
// looks for QEMU (and /dev/kvm) when its daemon starts.
func TestServerVMs(t *testing.T) {
	for d, want := range map[string]bool{"lxc | qemu": true, "qemu": true, "lxc": false, "": false} {
		if got := (Server{Driver: d}).VMs(); got != want {
			t.Errorf("VMs() with driver %q = %v, want %v", d, got, want)
		}
	}
}

// Server decodes itself from a /1.0 document, so province init can read
// the one it already fetched.
func TestServerUnmarshalJSON(t *testing.T) {
	var s Server
	err := json.Unmarshal([]byte(`{"api_extensions":["a","b"],"environment":{"driver":"lxc","firewall":"xtables","server_version":"6.0.0"}}`), &s)
	if err != nil || !slices.Equal(s.Extensions, []string{"a", "b"}) || s.Driver != "lxc" || s.Firewall != "xtables" || s.Version != "6.0.0" {
		t.Fatalf("server = %+v, %v", s, err)
	}
}

// Incus before 6.0.6 (LTS) and 6.22 loads a bridged NIC's ACLs from the
// instance's project rather than the network's (lxc/incus#2918). Feature
// releases 6.1 to 6.21 lack the fix, so "at least 6.0.6" is not enough.
func TestNICACLsUseNetworkProject(t *testing.T) {
	for v, want := range map[string]bool{
		"6.0.4": false, "6.0.5": false, "6.1": false, "6.10": false, "6.21": false,
		"": false, "garbage": false, "6": false, "6.x": false,
		"6.0.6": true, "6.0.7": true, "6.22": true, "6.23": true, "7.0.2": true, "7.7": true,
	} {
		if got := (Server{Version: v}).NICACLsUseNetworkProject(); got != want {
			t.Errorf("NICACLsUseNetworkProject(%q) = %v, want %v", v, got, want)
		}
	}
}

// Ping is the agent probe: a VM that is still booting fails it many
// times, so its stderr stays out of the log and only reaches the error.
func TestPingKeepsStderrOutOfTheLog(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus"}, runtest.Response{Code: 1, Stderr: "Error: VM agent isn't currently running"})
	var log strings.Builder
	err := (&CLI{Runner: f, Remote: "box", Project: "dev", Log: &log}).Ping(context.Background(), "api")
	if err == nil || errs.GuestOutput(err) != "Error: VM agent isn't currently running" {
		t.Fatalf("err = %v", err)
	}
	if log.Len() != 0 {
		t.Fatalf("log = %q", log.String())
	}
	want := []string{"incus", "--project", "dev", "exec", "box:api", "-T", "--", "true"}
	if got := f.Calls()[0].Argv; !slices.Equal(got, want) {
		t.Fatalf("argv = %q", got)
	}
}

// Destroy stops a running instance at once: nothing in it is kept.
func TestForceStopArgv(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus"}, runtest.Response{})
	c := &CLI{Runner: f, Remote: "box", Project: "dev"}
	if err := c.ForceStop(context.Background(), "api"); err != nil {
		t.Fatal(err)
	}
	want := []string{"incus", "--project", "dev", "stop", "--force", "box:api"}
	if calls := f.Calls(); len(calls) != 1 || !slices.Equal(calls[0].Argv, want) {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestHostAddressesFiltersPrivateAndKeepsGlobal(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus", "query"}, runtest.Response{Stdout: `{
		"network": {
			"cards": [{
				"ports": [{
					"addresses": [
						{"address": "10.0.0.5", "scope": "global"},
						{"address": "127.0.0.1", "scope": "host"},
						{"address": "fe80::1", "scope": "link"},
						{"address": "203.0.113.5", "scope": "global"},
						{"address": "2001:db8::1", "scope": "global"},
						{"address": "203.0.113.5", "scope": "global"}
					]
				}]
			}]
		}
	}`})
	c := &CLI{Runner: f, Remote: "box"}
	got, err := c.HostAddresses(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"2001:db8::1", "203.0.113.5"}
	if !slices.Equal(got, want) {
		t.Fatalf("HostAddresses = %v, want %v", got, want)
	}
}

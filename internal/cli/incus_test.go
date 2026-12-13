package cli

import (
	"encoding/json"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
)

// incusWorld adds Incus host "box" and a recipe to the world's site config.
func incusWorld(t *testing.T) (*world, Deps, *incustest.Fake) {
	t.Helper()
	w := newWorld(t)
	b, err := os.ReadFile(w.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(b) + "  - { name: box, backend: incus, remote: box }\nrecipes:\n  go: { packages: [git], tools: { go: \"1.24\" } }\n"
	if err := os.WriteFile(w.cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	box := &incustest.Fake{Name: "box", Journal: w.j, Pools: []string{"default"}, ExecOut: "PROVINCE_TS_IP=100.64.0.9\n",
		ExecOuts: map[string]string{"nproc": "2\n"}, ServerInfo: incus.Server{Driver: "lxc | qemu"}}
	d := w.deps()
	d.NewIncus = func(h config.Host, log io.Writer) incus.Client {
		w.incusLogs = append(w.incusLogs, log)
		if h.Name == "box" {
			return box
		}
		return w.incus[h.Name]
	}
	return w, d, box
}

func TestIncusCreateWithRecipe(t *testing.T) {
	_, d, box := incusWorld(t)
	o := runCLI(t, d, "env", "create", "api", "--host", "box", "--recipe", "go", "--apply", "--json")
	if o.code != 0 {
		t.Fatalf("%+v", o)
	}
	var res struct {
		Backend  string `json:"backend"`
		Instance string `json:"instance"`
		Recipe   struct {
			Name  string   `json:"name"`
			Tools []string `json:"tools"`
		} `json:"recipe"`
	}
	if err := json.Unmarshal([]byte(o.stdout), &res); err != nil {
		t.Fatalf("%v: %s", err, o.stdout)
	}
	if res.Backend != "incus" || res.Instance != "api" || res.Recipe.Name != "go" || !slices.Equal(res.Recipe.Tools, []string{"go@1.24"}) {
		t.Fatalf("result = %+v", res)
	}
	if calls := box.Calls(); len(calls) != 4 || calls[1] != "box CreateInstance api" || calls[2] != "box Exec api bash -s" || calls[3] != "box Exec api bash -s" {
		t.Fatalf("incus calls = %v", calls)
	}
}

func TestIncusHumanOutputAndProvision(t *testing.T) {
	_, d, box := incusWorld(t)
	o := runCLI(t, d, "env", "create", "api", "--host", "box", "--recipe", "go")
	if o.code != 0 || !strings.Contains(o.stdout, "as instance api") || !strings.Contains(o.stdout, "tools     go@1.24") {
		t.Fatalf("plan: %+v", o)
	}
	o = runCLI(t, d, "env", "create", "api", "--host", "box", "--recipe", "go", "--apply")
	if o.code != 0 || !strings.Contains(o.stdout, "(instance api)") || !strings.Contains(o.stdout, "Applied recipe go") {
		t.Fatalf("apply: %+v", o)
	}
	box.List = []incus.Instance{{Name: "api", Type: "container", Status: "running", Env: "api"}}
	o = runCLI(t, d, "env", "provision", "api")
	if o.code != 0 || !strings.Contains(o.stdout, "Applied recipe go to api") {
		t.Fatalf("provision: %+v", o)
	}
	o = runCLI(t, d, "env", "list")
	if o.code != 0 || !strings.Contains(o.stdout, "GUEST") || !strings.Contains(o.stdout, "running") {
		t.Fatalf("list: %+v", o)
	}
}

func TestKindVMOnIncus(t *testing.T) {
	_, d, box := incusWorld(t)
	o := runCLI(t, d, "env", "create", "api", "--host", "box", "--kind", "vm", "--apply", "--json")
	if o.code != 0 {
		t.Fatalf("%+v", o)
	}
	var res struct {
		Kind     string `json:"kind"`
		Instance string `json:"instance"`
	}
	decodeOne(t, o.stdout, &res)
	if res.Kind != "vm" || res.Instance != "api" {
		t.Fatalf("result = %+v", res)
	}
	if calls := box.Calls(); !slices.Contains(calls, "box Exec api true") {
		t.Fatalf("no agent wait: %v", calls)
	}
}

func TestUntrustedHostCLI(t *testing.T) {
	w, d, box := incusWorld(t)
	b, _ := os.ReadFile(w.cfgPath)
	cfg := strings.Replace(string(b), "  - { name: box, backend: incus, remote: box }",
		`  - { name: box, backend: incus, remote: box, network: incusbr0, isolated: true, untrusted: true, tag: "tag:agent", auth_key_env: TS_AUTHKEY_AGENT }`, 1)
	if err := os.WriteFile(w.cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	box.Networks = []string{"incusbr0"}
	box.ServerInfo.Extensions, box.ServerInfo.Firewall = []string{"network_acl", incus.ExtBridgeACLDevices}, "nftables"
	box.NetworkInfo = map[string]incus.Network{"incusbr0": {Name: "incusbr0", Type: "bridge", Managed: true,
		Config: map[string]string{"ipv4.address": "10.0.100.1/24"}}}

	w.env["TS_AUTHKEY_AGENT"] = "tskey-auth-agent"
	o := runCLI(t, d, "env", "create", "task", "--host", "box", "--json")
	var plan map[string]any
	if err := json.Unmarshal([]byte(o.stdout), &plan); o.code != 0 || err != nil || plan["kind"] != "vm" {
		t.Fatalf("plan: %+v", o)
	}
	o = runCLI(t, d, "env", "create", "lxc1", "--host", "box", "--kind", "lxc", "--json")
	if o.code != 2 || !strings.Contains(o.stdout, `"code":"refused"`) || !strings.Contains(o.stdout, "untrusted host box") {
		t.Fatalf("--kind lxc: %+v", o)
	}
	if o := runCLI(t, d, "env", "create", "task", "--host", "box", "--apply", "--json"); o.code != 0 {
		t.Fatalf("apply: %+v", o)
	}
	o = runCLI(t, d, "env", "show", "task", "--json")
	var show map[string]any
	if err := json.Unmarshal([]byte(o.stdout), &show); err != nil || show["untrusted"] != true || show["tailscale_tag"] != "tag:agent" || show["ttl"] != "24h0m0s" {
		t.Fatalf("show: %v %s", err, o.stdout)
	}
	o = runCLI(t, d, "env", "show", "task")
	if !strings.Contains(o.stdout, "untrusted:    yes (VM, isolated, ttl capped, never published; tag tag:agent)") {
		t.Fatalf("human show: %s", o.stdout)
	}
}

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/env"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
	"github.com/wellavelino/province/internal/run/runtest"
	"github.com/wellavelino/province/internal/tofu"
	"github.com/wellavelino/province/internal/tofu/tofutest"
)

const (
	authKey = "tskey-auth-test"
	apiKey  = "tskey-api-test"
)

type world struct {
	t         *testing.T
	cfgPath   string
	stateDir  string
	env       map[string]string
	tofu      *tofutest.Fake
	tofuErr   error
	incus     map[string]*incustest.Fake
	runner    *runtest.Fake
	j         *incustest.Journal
	tailnet   *fakeTailnet
	tofuOpts  []tofu.Options // options each NewTofu call got
	incusLogs []io.Writer    // log each NewIncus call got
	unset     []string       // variables removed from the environment
}

// fakeTailnet records each delete; FindDevice answers found.
type fakeTailnet struct {
	found string
	calls []string
}

func (f *fakeTailnet) FindDevice(context.Context, string, string, string) (string, error) {
	return f.found, nil
}

func (f *fakeTailnet) DeleteDevice(_ context.Context, id string) error {
	f.calls = append(f.calls, "id "+id)
	return nil
}

func (f *fakeTailnet) DeleteDeviceByHostname(_ context.Context, h, _, _ string) (bool, error) {
	f.calls = append(f.calls, h)
	return true, nil
}

func newWorld(t *testing.T) *world {
	t.Helper()
	tmp := t.TempDir()
	key := filepath.Join(tmp, "id.pub")
	os.WriteFile(key, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEIDxYdJCsyOUBHTlVcY2pxeH+GjZSboqmwt77FzNPa dev@laptop\n"), 0o600)
	w := &world{t: t, stateDir: filepath.Join(tmp, "state"), j: &incustest.Journal{}, tailnet: &fakeTailnet{}}
	w.cfgPath = filepath.Join(tmp, "province.yaml")
	cfg := fmt.Sprintf(`state_dir: %s
user: dev
ssh_public_keys: [%s]
tailscale: { tag: "tag:dev" }
defaults: { host: box1 }
hosts:
  - { name: box1, backend: incus, remote: box1 }
  - { name: box2, backend: incus, remote: box2 }
`, w.stateDir, key)
	if err := os.WriteFile(w.cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	w.env = map[string]string{
		"PROVINCE_CONFIG": w.cfgPath,
		"TS_AUTHKEY":      authKey,
	}
	w.tofu = &tofutest.Fake{PlanText: "Plan: 1 to add", Changes: true, Outputs: map[string]json.RawMessage{"name": json.RawMessage(`"demo"`)}}
	w.tofu.OnCall = func(c string) { w.j.Add("tofu " + c) }
	w.incus = map[string]*incustest.Fake{}
	for _, h := range []string{"box1", "box2"} {
		w.incus[h] = &incustest.Fake{
			Name:       h,
			Journal:    w.j,
			Pools:      []string{"default"},
			Networks:   []string{"incusbr0"},
			ExecOut:    "PROVINCE_TS_IP=100.64.0.7\n",
			ExecOuts:   map[string]string{"nproc": "2\n"},
			ServerInfo: incus.Server{Driver: "lxc | qemu"},
		}
	}
	w.runner = &runtest.Fake{T: t, OnCall: func(c runtest.Call) { w.j.Add("run " + c.String()) }}
	return w
}

func (w *world) deps() Deps {
	return Deps{
		Getenv:   func(k string) string { return w.env[k] },
		Unsetenv: func(k string) { w.unset = append(w.unset, k) },
		Now:      func() time.Time { return time.Date(2026, 11, 8, 10, 15, 0, 0, time.UTC) },
		Runner:   w.runner,
		NewTofu: func(o tofu.Options) (tofu.Tofu, error) {
			w.tofuOpts = append(w.tofuOpts, o)
			return w.tofu, w.tofuErr
		},
		NewIncus: func(h config.Host, log io.Writer) incus.Client {
			w.incusLogs = append(w.incusLogs, log)
			return w.incus[h.Name]
		},
		NewTailnet: func(string, string) env.Tailnet { return w.tailnet },
	}
}

func (w *world) run(args ...string) outcome { return runCLI(w.t, w.deps(), args...) }

func (w *world) calls() int {
	return len(w.j.Entries())
}

func TestJSONSuccessShapes(t *testing.T) {
	w := newWorld(t)

	o := w.run("--json", "env", "create", "demo")
	var plan map[string]any
	decodeOne(t, o.stdout, &plan)
	if o.code != 0 || plan["status"] != "planned" || plan["plan"] != "Plan: 1 to add" || plan["changes"] != true {
		t.Fatalf("plan: %d %v %s", o.code, plan, o.stderr)
	}

	o = w.run("--json", "env", "create", "demo", "--apply")
	var created map[string]any
	decodeOne(t, o.stdout, &created)
	if o.code != 0 || created["status"] != "bootstrapped" || created["instance"] != "demo" || created["ssh"] != "ssh dev@demo" || created["tailscale_ip"] != "100.64.0.7" {
		t.Fatalf("apply: %d %v %s", o.code, created, o.stderr)
	}
	for doc, keys := range map[string][]string{"plan": {"tofu_init", "tofu_plan", "total"}, "apply": {"tofu_init", "tofu_apply", "prepare", "bootstrap", "total"}} {
		res := plan
		if doc == "apply" {
			res = created
		}
		timings, ok := res["timings_ms"].(map[string]any)
		if !ok || len(timings) != len(keys) {
			t.Fatalf("%s timings_ms = %v, want keys %v", doc, res["timings_ms"], keys)
		}
		for _, k := range keys {
			if _, ok := timings[k].(float64); !ok {
				t.Fatalf("%s timings_ms[%s] = %v", doc, k, timings[k])
			}
		}
	}

	w.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	o = w.run("--json", "env", "list")
	var list struct{ Envs []map[string]any }
	decodeOne(t, o.stdout, &list)
	if o.code != 0 || len(list.Envs) != 1 || list.Envs[0]["name"] != "demo" || list.Envs[0]["live_status"] != "running" {
		t.Fatalf("list: %d %v", o.code, list)
	}

	w.incus["box1"].ExecOuts["tailscale status --json --peers=false"] = `{"Self":{"DNSName":"demo.tail0000.ts.net.","CapMap":{"https":null,"funnel":null}}}`
	o = w.run("--json", "env", "expose", "demo", "--port", "3000", "--yes")
	var exposed map[string]any
	decodeOne(t, o.stdout, &exposed)
	if o.code != 0 || exposed["public_url"] != "https://demo.tail0000.ts.net/" || exposed["expose_port"] != 3000.0 || exposed["exposed"] != true {
		t.Fatalf("expose: %d %v %s", o.code, exposed, o.stderr)
	}

	o = w.run("--json", "env", "show", "demo")
	var show map[string]any
	decodeOne(t, o.stdout, &show)
	if o.code != 0 || show["live_status"] != "running" || show["ssh"] != "ssh dev@demo" || show["host"] != "box1" ||
		show["public_url"] != "https://demo.tail0000.ts.net/" || show["expose_port"] != 3000.0 {
		t.Fatalf("show: %d %v", o.code, show)
	}

	o = w.run("--json", "env", "unexpose", "demo", "--yes")
	var unexposed map[string]any
	decodeOne(t, o.stdout, &unexposed)
	if o.code != 0 || unexposed["exposed"] != false || unexposed["public_url"] != nil {
		t.Fatalf("unexpose: %d %v %s", o.code, unexposed, o.stderr)
	}

	w.env["TS_API_KEY"] = apiKey
	o = w.run("--json", "env", "destroy", "demo", "--yes")
	var destroyed map[string]any
	decodeOne(t, o.stdout, &destroyed)
	if o.code != 0 || destroyed["destroyed"] != true || len(w.tailnet.calls) != 1 {
		t.Fatalf("destroy: %d %v %s", o.code, destroyed, o.stderr)
	}
	if _, ok := destroyed["warnings"].([]any); !ok {
		t.Fatalf("destroy warnings not a list: %v", destroyed)
	}
}

func TestYesRequiredBeforeAnyCall(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{
		{"--json", "env", "destroy", "demo"},
		{"--json", "env", "expose", "demo", "--port", "3000"},
		{"--json", "env", "unexpose", "demo"},
		{"--json", "env", "create", "demo", "--expose", "3000"},
		{"--json", "env", "create", "demo", "--expose", "3000", "--apply"},
	} {
		o := w.run(args...)
		var doc errorDoc
		decodeOne(t, o.stdout, &doc)
		if o.code != 2 || doc.Code != "refused" || !strings.Contains(doc.Error, "--yes") {
			t.Errorf("%v: %d %+v", args, o.code, doc)
		}
	}
	if w.calls() != 0 {
		t.Fatalf("calls made: %v", w.j.Entries())
	}
}

// The CLI is the only --yes check of destroy, expose and unexpose: on a
// live env it still refuses before any call.
func TestYesRequiredOnALiveEnv(t *testing.T) {
	w := newWorld(t)
	if o := w.run("--json", "env", "create", "demo", "--apply"); o.code != 0 {
		t.Fatalf("apply: %d %s", o.code, o.stderr)
	}
	w.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	before := w.calls()
	for _, args := range [][]string{
		{"--json", "env", "destroy", "demo"},
		{"--json", "env", "expose", "demo", "--port", "3000"},
		{"--json", "env", "unexpose", "demo"},
	} {
		o := w.run(args...)
		var doc errorDoc
		decodeOne(t, o.stdout, &doc)
		if o.code != 2 || doc.Code != "refused" || !strings.Contains(doc.Error, "--yes") {
			t.Errorf("%v: %d %+v", args, o.code, doc)
		}
	}
	if w.calls() != before {
		t.Fatalf("calls made: %v", w.j.Entries())
	}
	if _, err := os.Stat(filepath.Join(w.stateDir, "demo", "province.json")); err != nil {
		t.Fatalf("record: %v", err)
	}
}

func TestSecretsRedactedInBothModes(t *testing.T) {
	w := newWorld(t)
	w.env["TS_API_KEY"] = apiKey
	w.incus["box1"].Fail = func(string) error {
		return errors.New("proxy said: api_key=" + apiKey + " rejected, key " + authKey)
	}
	o := w.run("--json", "env", "create", "demo")
	var doc errorDoc
	decodeOne(t, o.stdout, &doc)
	if o.code != 2 || doc.Code != "preflight" {
		t.Fatalf("json: %d %+v", o.code, doc)
	}
	for _, out := range []string{o.stdout, o.stderr} {
		if strings.Contains(out, apiKey) || strings.Contains(out, authKey) {
			t.Fatalf("secret printed: %s", out)
		}
	}
	if !strings.Contains(doc.Error, "[redacted]") {
		t.Fatalf("no redaction marker: %s", doc.Error)
	}

	o = w.run("env", "create", "demo")
	if o.code != 2 || o.stdout != "" || !strings.Contains(o.stderr, "[redacted]") || strings.Contains(o.stderr, apiKey) || strings.Contains(o.stderr, authKey) {
		t.Fatalf("human: %+v", o)
	}
}

func TestBootstrapFailureIsExit1Failed(t *testing.T) {
	w := newWorld(t)
	w.incus["box1"].Fail = func(c string) error {
		if strings.Contains(c, "Exec") {
			return errors.New("apt failed for key " + authKey)
		}
		return nil
	}
	o := w.run("--json", "env", "create", "demo", "--apply")
	var doc errorDoc
	decodeOne(t, o.stdout, &doc)
	if o.code != 1 || doc.Code != "failed" || !strings.Contains(doc.Error, "--apply") || strings.Contains(doc.Error, authKey) {
		t.Fatalf("%d %+v", o.code, doc)
	}
}

func TestConfigFlagWinsOverEnv(t *testing.T) {
	w := newWorld(t)
	good := w.cfgPath
	w.env["PROVINCE_CONFIG"] = filepath.Join(t.TempDir(), "missing.yaml")
	if o := w.run("--json", "env", "list"); o.code != 2 || !strings.Contains(o.stdout, "missing.yaml") {
		t.Fatalf("env path not used: %+v", o)
	}
	if o := w.run("--json", "--config", good, "env", "list"); o.code != 0 {
		t.Fatalf("flag not used: %+v", o)
	}
	delete(w.env, "PROVINCE_CONFIG")
	o := w.run("--json", "env", "list")
	var doc errorDoc
	decodeOne(t, o.stdout, &doc)
	if o.code != 2 || !strings.Contains(doc.Error, "PROVINCE_CONFIG") {
		t.Fatalf("no config: %d %+v", o.code, doc)
	}
}

// copyConfig copies the world's config to dir/province/province.yaml.
func copyConfig(t *testing.T, w *world, dir string) {
	t.Helper()
	b, err := os.ReadFile(w.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "province"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "province", "province.yaml"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// The file province init writes is read when neither --config nor
// PROVINCE_CONFIG names one.
func TestDefaultConfigPathIsReadWhenItExists(t *testing.T) {
	w := newWorld(t)
	delete(w.env, "PROVINCE_CONFIG")
	home := t.TempDir()
	w.env["HOME"] = home
	if o := w.run("--json", "env", "list"); o.code != 2 || !strings.Contains(o.stdout, "PROVINCE_CONFIG") || !strings.Contains(o.stdout, "province init") {
		t.Fatalf("no default file: %+v", o)
	}
	copyConfig(t, w, filepath.Join(home, ".config"))
	if o := w.run("--json", "env", "list"); o.code != 0 {
		t.Fatalf("~/.config/province/province.yaml not read: %+v", o)
	}
	xdg := t.TempDir()
	w.env["XDG_CONFIG_HOME"] = xdg
	if o := w.run("--json", "env", "list"); o.code != 2 {
		t.Fatalf("XDG_CONFIG_HOME ignored: %+v", o)
	}
	copyConfig(t, w, xdg)
	if o := w.run("--json", "env", "list"); o.code != 0 {
		t.Fatalf("$XDG_CONFIG_HOME/province/province.yaml not read: %+v", o)
	}
}

// --config and PROVINCE_CONFIG win over the default file; a
// PROVINCE_CONFIG that names a missing file does not fall back to it.
func TestFlagAndEnvWinOverTheDefaultConfigPath(t *testing.T) {
	w := newWorld(t)
	good := w.cfgPath
	home := t.TempDir()
	w.env["HOME"] = home
	dir := filepath.Join(home, ".config", "province")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "province.yaml"), []byte("bogus: [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if o := w.run("--json", "env", "list"); o.code != 0 {
		t.Fatalf("PROVINCE_CONFIG not used: %+v", o)
	}
	w.env["PROVINCE_CONFIG"] = filepath.Join(t.TempDir(), "missing.yaml")
	if o := w.run("--json", "env", "list"); o.code != 2 || !strings.Contains(o.stdout, "missing.yaml") {
		t.Fatalf("fell back from PROVINCE_CONFIG: %+v", o)
	}
	if o := w.run("--json", "--config", good, "env", "list"); o.code != 0 {
		t.Fatalf("flag not used: %+v", o)
	}
}

// A dangling symlink at the default path is a config that does not load,
// as province init sees it, not a missing one.
func TestDefaultConfigPathDanglingSymlink(t *testing.T) {
	w := newWorld(t)
	delete(w.env, "PROVINCE_CONFIG")
	home := t.TempDir()
	w.env["HOME"] = home
	dir := filepath.Join(home, ".config", "province")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "gone.yaml"), filepath.Join(dir, "province.yaml")); err != nil {
		t.Fatal(err)
	}
	if o := w.run("--json", "env", "list"); o.code == 0 || !strings.Contains(o.stdout, "province.yaml") || strings.Contains(o.stdout, "province init") {
		t.Fatalf("%+v", o)
	}
}

func TestHelpNamesTheDefaultConfigPath(t *testing.T) {
	o := runCLI(t, Deps{Getenv: noEnv}, "--help")
	if !strings.Contains(o.stdout, "province/province.yaml") {
		t.Fatalf("help:\n%s", o.stdout)
	}
}

func TestMissingTofuIsExit2(t *testing.T) {
	w := newWorld(t)
	w.tofuErr = errors.New("tofu not found on PATH: install OpenTofu")
	o := w.run("--json", "env", "create", "demo")
	var doc errorDoc
	decodeOne(t, o.stdout, &doc)
	if o.code != 2 || doc.Code != "preflight" || w.calls() != 0 {
		t.Fatalf("no tofu: %d %+v", o.code, doc)
	}
}

func TestHumanOutput(t *testing.T) {
	w := newWorld(t)
	o := w.run("env", "create", "demo")
	if o.code != 0 || !strings.Contains(o.stdout, "Plan: 1 to add") || !strings.Contains(o.stdout, "--apply") {
		t.Fatalf("%+v", o)
	}
	o = w.run("env", "list")
	if o.code != 0 || !strings.Contains(o.stdout, "NAME") || !strings.Contains(o.stdout, "demo") {
		t.Fatalf("%+v", o)
	}
}

// withAuthKeyEnv gives box2 its own auth key variable, TS_AUTHKEY_BOX2.
func withAuthKeyEnv(t *testing.T, w *world) {
	t.Helper()
	b, err := os.ReadFile(w.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(b), "remote: box2 }", "remote: box2, auth_key_env: TS_AUTHKEY_BOX2 }", 1)
	if err := os.WriteFile(w.cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestEveryAuthKeyRedactedAndUnset: every host's auth key is scrubbed and
// removed from the environment, whichever host the command uses.
func TestEveryAuthKeyRedactedAndUnset(t *testing.T) {
	const key2 = "tskey-auth-box2-only"
	w := newWorld(t)
	withAuthKeyEnv(t, w)
	w.env["TS_AUTHKEY_BOX2"] = key2
	w.incus["box1"].Fail = func(string) error {
		return errors.New("echo " + authKey + " and " + key2)
	}
	o := w.run("--json", "env", "create", "demo")
	if strings.Contains(o.stdout+o.stderr, authKey) || strings.Contains(o.stdout+o.stderr, key2) {
		t.Fatalf("auth key printed: %s %s", o.stdout, o.stderr)
	}
	if strings.Count(o.stdout, "[redacted]") != 2 {
		t.Fatalf("redactions: %s", o.stdout)
	}
	// TS_AUTHKEY itself is removed at start, by DefaultDeps.
	if !slices.Contains(w.unset, "TS_AUTHKEY_BOX2") {
		t.Errorf("TS_AUTHKEY_BOX2 not removed from the environment (unset %v)", w.unset)
	}
}

func TestCreateApplyRefusalNamesHostAuthKeyEnv(t *testing.T) {
	w := newWorld(t)
	withAuthKeyEnv(t, w) // TS_AUTHKEY is set, TS_AUTHKEY_BOX2 is not
	o := w.run("--json", "env", "create", "demo", "--host", "box2", "--apply")
	var doc errorDoc
	decodeOne(t, o.stdout, &doc)
	if o.code != 2 || doc.Code != "refused" || !strings.Contains(doc.Error, "TS_AUTHKEY_BOX2 is not set") {
		t.Fatalf("%d %+v", o.code, doc)
	}
}

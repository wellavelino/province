package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/run/runtest"
)

const (
	initPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEIDxYdJCsyOUBHTlVcY2pxeH+GjZSboqmwt77FzNPa you@example\n"
	poolsJSON  = `[{"name":"default","driver":"dir"}]`
	netsJSON   = `[{"name":"docker0","type":"bridge","managed":false},{"name":"eth0","type":"physical","managed":false},{"name":"incusbr0","type":"bridge","managed":true}]`
)

// initWorld is a machine where every check of province init passes: tofu
// and incus on PATH, the daemon answering, a pool and a managed bridge, an
// ed25519 key and both Tailscale keys.
type initWorld struct {
	t      *testing.T
	home   string
	env    map[string]string
	path   map[string]string // binary -> where LookPath finds it
	runner *runtest.Fake
}

func newInitWorld(t *testing.T) *initWorld {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home) // config.Load expands ~ with the process's HOME
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519.pub"), []byte(initPubKey), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &runtest.Fake{T: t}
	r.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9","platform":"linux_amd64"}`})
	r.On([]string{"incus", "query", "local:/1.0"}, runtest.Response{Stdout: serverJSON})
	r.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: poolsJSON})
	r.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: netsJSON})
	scriptTailscale(r)
	return &initWorld{
		t:      t,
		home:   home,
		env:    map[string]string{"HOME": home, "USER": "you", "TS_AUTHKEY": authKey, "TS_API_KEY": apiKey},
		path:   map[string]string{"tofu": "/usr/bin/tofu", "incus": "/usr/bin/incus", "tailscale": "/usr/bin/tailscale"},
		runner: r,
	}
}

// serverJSON is a local:/1.0 answer of an Incus that runs VMs and
// supports ACLs on bridge NICs.
const serverJSON = `{"api_version":"1.0","api_extensions":["network_acl","network_bridge_acl_devices"],"environment":{"driver":"qemu | lxc","server_version":"6.0.5"}}`

// scriptTailscale answers tailscale status for a machine on the tailnet.
func scriptTailscale(r *runtest.Fake) {
	r.On([]string{"/usr/bin/tailscale", "status", "--json"}, runtest.Response{Stdout: `{"BackendState":"Running","Self":{"DNSName":"laptop.tail1234.ts.net."}}`})
}

func (w *initWorld) deps() Deps {
	return Deps{
		Getenv: func(k string) string { return w.env[k] },
		Runner: w.runner,
		LookPath: func(name string) (string, error) {
			if p, ok := w.path[name]; ok {
				return p, nil
			}
			return "", errors.New("executable file not found in $PATH")
		},
	}
}

func (w *initWorld) cfgPath() string { return filepath.Join(w.home, "infra", "province.yaml") }

// initDoc is the JSON result of province init.
type initDoc struct {
	Checks []struct {
		Name     string `json:"name"`
		OK       bool   `json:"ok"`
		Required bool   `json:"required"`
		Detail   string `json:"detail"`
		Fix      string `json:"fix"`
	} `json:"checks"`
	Config struct {
		Path    string `json:"path"`
		Written bool   `json:"written"`
		Reason  string `json:"reason"`
	} `json:"config"`
	Next []string `json:"next"`
}

func (d initDoc) check(t *testing.T, name string) (ok bool, fix string) {
	t.Helper()
	for _, c := range d.Checks {
		if c.Name == name {
			return c.OK, c.Fix
		}
	}
	t.Fatalf("no check %q in %+v", name, d.Checks)
	return false, ""
}

func (d initDoc) detail(t *testing.T, name string) string {
	t.Helper()
	for _, c := range d.Checks {
		if c.Name == name {
			return c.Detail
		}
	}
	t.Fatalf("no check %q in %+v", name, d.Checks)
	return ""
}

func (w *initWorld) runJSON(args ...string) (outcome, initDoc) {
	w.t.Helper()
	o := runCLI(w.t, w.deps(), append([]string{"--json", "init"}, args...)...)
	var d initDoc
	decodeOne(w.t, o.stdout, &d)
	return o, d
}

func TestInitAllChecksPassWritesAConfigTheLoaderAccepts(t *testing.T) {
	w := newInitWorld(t)
	o, d := w.runJSON("--config", w.cfgPath())
	if o.code != 0 {
		t.Fatalf("code = %d\n%s\n%s", o.code, o.stdout, o.stderr)
	}
	for _, c := range d.Checks {
		if !c.OK {
			t.Errorf("check %s failed: %+v", c.Name, c)
		}
	}
	if !d.Config.Written || d.Config.Path != w.cfgPath() {
		t.Errorf("config = %+v", d.Config)
	}
	cfg, err := config.Load(w.cfgPath())
	if err != nil {
		t.Fatalf("the written config does not load: %v", err)
	}
	h, err := cfg.DefaultHost()
	if err != nil || !h.IsIncus() || h.Remote != "local" || h.Network != "incusbr0" || h.StoragePool != config.DefaultIncusPool {
		t.Errorf("host = %+v, %v", h, err)
	}
	if want := filepath.Join(w.home, ".ssh", "id_ed25519.pub"); len(cfg.SSHPublicKeys) != 1 || cfg.SSHPublicKeys[0] != want {
		t.Errorf("ssh_public_keys = %v, want [%s]", cfg.SSHPublicKeys, want)
	}
	if cfg.StateDir == "" || cfg.Tailscale.Tag != "tag:dev" {
		t.Errorf("cfg = %+v", cfg)
	}
	fi, err := os.Stat(w.cfgPath())
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("config file mode = %v, %v", fi, err)
	}
	// The next steps run as printed: --config names the file, since
	// PROVINCE_CONFIG does not.
	if !slices.Contains(d.Next, "province --config "+shellQuote(w.cfgPath())+" env create demo --apply") {
		t.Errorf("next = %q", d.Next)
	}
}

func TestInitNextStepsOmitConfigFlagWhenProvinceConfigNamesIt(t *testing.T) {
	w := newInitWorld(t)
	w.env["PROVINCE_CONFIG"] = w.cfgPath()
	o, d := w.runJSON()
	if o.code != 0 || d.Config.Path != w.cfgPath() || !d.Config.Written {
		t.Fatalf("code = %d, config = %+v\n%s", o.code, d.Config, o.stderr)
	}
	if !slices.Contains(d.Next, "province env create demo --apply") {
		t.Errorf("next = %q", d.Next)
	}
}

func TestInitDefaultPathIsUnderXDGConfig(t *testing.T) {
	w := newInitWorld(t)
	o, d := w.runJSON()
	want := filepath.Join(w.home, ".config", "province", "province.yaml")
	if o.code != 0 || d.Config.Path != want {
		t.Fatalf("code = %d, path = %q, want %q", o.code, d.Config.Path, want)
	}
	if _, err := os.Stat(want); err != nil {
		t.Fatal(err)
	}
	w.env["XDG_CONFIG_HOME"] = filepath.Join(w.home, "xdg")
	_, d = w.runJSON()
	if want := filepath.Join(w.home, "xdg", "province", "province.yaml"); d.Config.Path != want {
		t.Errorf("path = %q, want %q", d.Config.Path, want)
	}
}

func TestInitRefusesToOverwriteWithoutForce(t *testing.T) {
	w := newInitWorld(t)
	if err := os.MkdirAll(filepath.Dir(w.cfgPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	const mine = "# my own config\n"
	if err := os.WriteFile(w.cfgPath(), []byte(mine), 0o600); err != nil {
		t.Fatal(err)
	}
	o, d := w.runJSON("--config", w.cfgPath())
	if o.code != 2 {
		t.Fatalf("code = %d, want 2\n%s", o.code, o.stdout)
	}
	if d.Config.Written || !strings.Contains(d.Config.Reason, "--force") {
		t.Errorf("config = %+v", d.Config)
	}
	if b, _ := os.ReadFile(w.cfgPath()); string(b) != mine {
		t.Errorf("the existing file changed:\n%s", b)
	}

	o, d = w.runJSON("--config", w.cfgPath(), "--force")
	if o.code != 0 || !d.Config.Written {
		t.Fatalf("--force: code = %d, config = %+v", o.code, d.Config)
	}
	if _, err := config.Load(w.cfgPath()); err != nil {
		t.Errorf("after --force: %v", err)
	}
}

// A dangling symlink at the config path counts as existing: init without
// --force refuses and leaves the link as it is.
func TestInitRefusesDanglingSymlinkWithoutForce(t *testing.T) {
	w := newInitWorld(t)
	if err := os.MkdirAll(filepath.Dir(w.cfgPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "missing.yaml")
	if err := os.Symlink(target, w.cfgPath()); err != nil {
		t.Fatal(err)
	}
	o, d := w.runJSON("--config", w.cfgPath())
	if o.code != 2 {
		t.Fatalf("code = %d, want 2\n%s", o.code, o.stdout)
	}
	if d.Config.Written || !strings.Contains(d.Config.Reason, "--force") {
		t.Errorf("config = %+v", d.Config)
	}
	fi, err := os.Lstat(w.cfgPath())
	if err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("config path is no longer a symlink: %v, %v", fi, err)
	}
	if got, _ := os.Readlink(w.cfgPath()); got != target {
		t.Errorf("link target = %q, want %q", got, target)
	}
	if _, err := os.Stat(target); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("link target was created: %v", err)
	}
}

// requiredFails runs init on a world one change away from passing and
// asserts the check fails with fix, the exit is 2 and no config is written.
func requiredFails(t *testing.T, w *initWorld, name, fix string) initDoc {
	t.Helper()
	o, d := w.runJSON("--config", w.cfgPath())
	if o.code != 2 {
		t.Fatalf("code = %d, want 2\n%s", o.code, o.stdout)
	}
	ok, gotFix := d.check(t, name)
	if ok || !strings.Contains(gotFix, fix) {
		t.Errorf("%s: ok = %v, fix = %q, want it to contain %q", name, ok, gotFix, fix)
	}
	if d.Config.Written || len(d.Next) != 0 {
		t.Errorf("config written after a failed check: %+v, next %q", d.Config, d.Next)
	}
	if _, err := os.Stat(w.cfgPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("config file exists after a failed check: %v", err)
	}
	return d
}

func TestInitTofuMissing(t *testing.T) {
	w := newInitWorld(t)
	delete(w.path, "tofu")
	requiredFails(t, w, "tofu", "opentofu.org")
}

func TestInitTofuBroken(t *testing.T) {
	w := newInitWorld(t)
	w.runner = &runtest.Fake{T: t}
	w.runner.On([]string{"/usr/bin/tofu"}, runtest.Response{Code: 1, Stderr: "boom"})
	scriptTailscale(w.runner)
	w.runner.On([]string{"incus", "query", "local:/1.0"}, runtest.Response{Stdout: `{}`})
	w.runner.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: poolsJSON})
	w.runner.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: netsJSON})
	requiredFails(t, w, "tofu", "opentofu.org")
}

func TestInitIncusMissingSkipsItsOtherChecks(t *testing.T) {
	w := newInitWorld(t)
	delete(w.path, "incus")
	w.runner = &runtest.Fake{T: t} // fails the test on any incus command
	w.runner.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9"}`})
	scriptTailscale(w.runner)
	d := requiredFails(t, w, "incus", "linuxcontainers.org/incus")
	for _, n := range []string{"incus_daemon", "incus_storage_pool", "incus_bridge", "incus_version", "incus_vm"} {
		if ok, _ := d.check(t, n); ok {
			t.Errorf("%s ok without incus", n)
		}
	}
}

// incusDown makes the daemon query fail and scripts id's answers.
func incusDown(t *testing.T, w *initWorld, sessionGroups, dbGroups string) {
	incusDownWith(t, w, sessionGroups, dbGroups, "Error: permission denied")
}

func incusDownWith(t *testing.T, w *initWorld, sessionGroups, dbGroups, stderr string) {
	w.runner = &runtest.Fake{T: t}
	w.runner.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9"}`})
	scriptTailscale(w.runner)
	w.runner.On([]string{"incus", "query"}, runtest.Response{Code: 1, Stderr: stderr})
	w.runner.On([]string{"id", "-un"}, runtest.Response{Stdout: "you\n"})
	w.runner.On([]string{"id", "-nG", "you"}, runtest.Response{Stdout: dbGroups + "\n"})
	w.runner.On([]string{"id", "-nG"}, runtest.Response{Stdout: sessionGroups + "\n"})
}

func TestInitIncusUserNotInGroup(t *testing.T) {
	w := newInitWorld(t)
	incusDown(t, w, "you sudo", "you sudo")
	requiredFails(t, w, "incus_daemon", "sudo usermod -aG incus-admin you")
}

func TestInitIncusGroupNeedsRelogin(t *testing.T) {
	w := newInitWorld(t)
	incusDown(t, w, "you sudo", "you sudo incus-admin")
	requiredFails(t, w, "incus_daemon", "sg incus-admin")
}

func TestInitIncusDaemonDown(t *testing.T) {
	w := newInitWorld(t)
	incusDown(t, w, "you incus-admin", "you incus-admin")
	requiredFails(t, w, "incus_daemon", "systemctl start incus")
}

func TestInitIncusNotInitialised(t *testing.T) {
	w := newInitWorld(t)
	w.runner = &runtest.Fake{T: t}
	w.runner.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9"}`})
	scriptTailscale(w.runner)
	w.runner.On([]string{"incus", "query", "local:/1.0"}, runtest.Response{Stdout: `{}`})
	w.runner.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: `[]`})
	// Unmanaged bridges (Docker's) do not count.
	w.runner.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: `[{"name":"docker0","type":"bridge","managed":false}]`})
	d := requiredFails(t, w, "incus_storage_pool", "incus admin init --minimal")
	if ok, fix := d.check(t, "incus_bridge"); ok || !strings.Contains(fix, "incus admin init --minimal") {
		t.Errorf("incus_bridge: ok = %v, fix = %q", ok, fix)
	}
}

func TestInitPicksAnotherPoolAndBridge(t *testing.T) {
	w := newInitWorld(t)
	w.runner = &runtest.Fake{T: t}
	w.runner.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9"}`})
	scriptTailscale(w.runner)
	w.runner.On([]string{"incus", "query", "local:/1.0"}, runtest.Response{Stdout: `{}`})
	w.runner.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: `[{"name":"tank"}]`})
	w.runner.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: `[{"name":"lxdbr1","type":"bridge","managed":true}]`})
	if o, _ := w.runJSON("--config", w.cfgPath()); o.code != 0 {
		t.Fatalf("code = %d\n%s", o.code, o.stdout)
	}
	cfg, err := config.Load(w.cfgPath())
	if err != nil {
		t.Fatal(err)
	}
	if h := cfg.Hosts[0]; h.StoragePool != "tank" || h.Network != "lxdbr1" {
		t.Errorf("host = %+v", h)
	}
}

func TestInitSSHKeyMissing(t *testing.T) {
	w := newInitWorld(t)
	if err := os.Remove(filepath.Join(w.home, ".ssh", "id_ed25519.pub")); err != nil {
		t.Fatal(err)
	}
	requiredFails(t, w, "ssh_key", "ssh-keygen -t ed25519 -f ~/.ssh/id_ed25519 -N ''")
}

func TestInitSSHKeyInvalidIsSkipped(t *testing.T) {
	w := newInitWorld(t)
	// A file that is not a public key does not count.
	if err := os.WriteFile(filepath.Join(w.home, ".ssh", "id_ed25519.pub"), []byte("not a key\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	requiredFails(t, w, "ssh_key", "ssh-keygen")
}

func TestInitTailscaleKeys(t *testing.T) {
	w := newInitWorld(t)
	delete(w.env, "TS_API_KEY")
	o, d := w.runJSON("--config", w.cfgPath())
	if o.code != 0 {
		t.Fatalf("a missing TS_API_KEY is only recommended: code = %d", o.code)
	}
	if ok, fix := d.check(t, "TS_API_KEY"); ok || !strings.Contains(fix, "TS_API_KEY") {
		t.Errorf("TS_API_KEY: ok = %v, fix = %q", ok, fix)
	}

	w = newInitWorld(t)
	delete(w.env, "TS_AUTHKEY")
	requiredFails(t, w, "TS_AUTHKEY", "export TS_AUTHKEY=")
}

func TestInitNeverPrintsKeyValues(t *testing.T) {
	w := newInitWorld(t)
	for _, args := range [][]string{{"init"}, {"--json", "init"}} {
		o := runCLI(t, w.deps(), append(args, "--config", filepath.Join(t.TempDir(), "p.yaml"))...)
		for _, v := range []string{authKey, apiKey} {
			if strings.Contains(o.stdout+o.stderr, v) {
				t.Errorf("%v printed a key value:\n%s\n%s", args, o.stdout, o.stderr)
			}
		}
	}
}

func TestInitTextOutput(t *testing.T) {
	w := newInitWorld(t)
	delete(w.path, "tofu")
	o := runCLI(t, w.deps(), "init", "--config", w.cfgPath())
	if o.code != 2 {
		t.Fatalf("code = %d", o.code)
	}
	for _, want := range []string{"missing", "tofu", "fix: ", "ok", "TS_AUTHKEY", "not written"} {
		if !strings.Contains(o.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, o.stdout)
		}
	}
	if !strings.Contains(o.stderr, "province: ") || !strings.Contains(o.stderr, "tofu") {
		t.Errorf("stderr = %q", o.stderr)
	}

	w = newInitWorld(t)
	o = runCLI(t, w.deps(), "init", "--config", w.cfgPath())
	if o.code != 0 || !strings.Contains(o.stdout, "Wrote "+w.cfgPath()) || !strings.Contains(o.stdout, "env create demo --apply") {
		t.Errorf("code = %d\n%s\n%s", o.code, o.stdout, o.stderr)
	}
}

// The file init writes by default is read by default, so the next steps
// leave --config out; they keep it when PROVINCE_CONFIG names another file.
func TestInitNextStepsOmitConfigFlagForTheDefaultPath(t *testing.T) {
	w := newInitWorld(t)
	def := filepath.Join(w.home, ".config", "province", "province.yaml")
	o, d := w.runJSON()
	if o.code != 0 || d.Config.Path != def || !slices.Contains(d.Next, "province env create demo --apply") {
		t.Fatalf("code = %d, path = %q, next = %q", o.code, d.Config.Path, d.Next)
	}
	o, d = w.runJSON("--config", def, "--force")
	if o.code != 0 || !slices.Contains(d.Next, "province env create demo --apply") {
		t.Fatalf("--config <default>: code = %d, next = %q", o.code, d.Next)
	}
	w.env["XDG_CONFIG_HOME"] = filepath.Join(w.home, "xdg")
	xdgDef := filepath.Join(w.home, "xdg", "province", "province.yaml")
	o, d = w.runJSON()
	if o.code != 0 || d.Config.Path != xdgDef || !slices.Contains(d.Next, "province env create demo --apply") {
		t.Fatalf("XDG_CONFIG_HOME: code = %d, path = %q, next = %q", o.code, d.Config.Path, d.Next)
	}
	o, d = w.runJSON("--config", def, "--force")
	if o.code != 0 || !slices.Contains(d.Next, "province --config "+shellQuote(def)+" env create demo --apply") {
		t.Fatalf("~/.config under another XDG_CONFIG_HOME: code = %d, next = %q", o.code, d.Next)
	}
	w.env["PROVINCE_CONFIG"] = filepath.Join(w.home, "other.yaml")
	o, d = w.runJSON("--config", def, "--force")
	if o.code != 0 || !slices.Contains(d.Next, "province --config "+shellQuote(def)+" env create demo --apply") {
		t.Fatalf("PROVINCE_CONFIG elsewhere: code = %d, next = %q", o.code, d.Next)
	}
}

func TestInitTagFlag(t *testing.T) {
	w := newInitWorld(t)
	if o, _ := w.runJSON("--config", w.cfgPath(), "--tag", "tag:ci"); o.code != 0 {
		t.Fatalf("code = %d\n%s", o.code, o.stdout)
	}
	cfg, err := config.Load(w.cfgPath())
	if err != nil || cfg.Tailscale.Tag != "tag:ci" {
		t.Fatalf("tag = %q, %v", cfg.Tailscale.Tag, err)
	}
	w = newInitWorld(t)
	delete(w.env, "TS_AUTHKEY")
	o, d := w.runJSON("--config", w.cfgPath(), "--tag", "tag:ci")
	if _, fix := d.check(t, "TS_AUTHKEY"); o.code != 2 || !strings.Contains(fix, "tag:ci") || strings.Contains(fix, "tag:dev") {
		t.Fatalf("code = %d, fix = %q", o.code, fix)
	}
}

func TestInitBadTagRefusedBeforeAnyCheck(t *testing.T) {
	w := newInitWorld(t)
	o := runCLI(t, w.deps(), "--json", "init", "--config", w.cfgPath(), "--tag", "dev")
	if o.code != 2 || !strings.Contains(o.stdout, `"code":"refused"`) || !strings.Contains(o.stdout, "must look like tag:") {
		t.Fatalf("code = %d\n%s", o.code, o.stdout)
	}
	if n := len(w.runner.Calls()); n != 0 {
		t.Fatalf("%d commands ran", n)
	}
	if _, err := os.Stat(w.cfgPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("config written: %v", err)
	}
}

// incus's first-run hints (incus admin init, launch ubuntu/22.04) are not
// what province wants, and their lines broke the table: keep the Error line.
func TestInitDaemonErrorKeepsOnlyIncusErrorLine(t *testing.T) {
	const firstRun = "If this is your first time running Incus on this machine, you should also run: incus admin init\n" +
		"To start your first container, try: incus launch images:ubuntu/22.04\n" +
		"Or for a virtual machine: incus launch images:ubuntu/22.04 --vm\n\n" +
		"Error: You don't have the needed permissions to talk to the incus daemon (socket path: /var/lib/incus/unix.socket)\n"
	w := newInitWorld(t)
	incusDownWith(t, w, "you sudo", "you sudo", firstRun)
	d := requiredFails(t, w, "incus_daemon", "sudo usermod -aG incus-admin you")
	det := d.detail(t, "incus_daemon")
	if !strings.Contains(det, "You don't have the needed permissions") || strings.Contains(det, "\n") || strings.Contains(det, "incus launch") {
		t.Fatalf("detail = %q", det)
	}
	o := runCLI(t, w.deps(), "init", "--config", w.cfgPath())
	if strings.Contains(o.stdout, "incus launch") {
		t.Fatalf("text output:\n%s", o.stdout)
	}

	w = newInitWorld(t)
	incusDownWith(t, w, "you incus-admin", "you incus-admin", "first line\nlast line\n\n")
	defer func() {
		w = newInitWorld(t)
		incusDownWith(t, w, "you incus-admin", "you incus-admin", "Error: first\nhint\nError: second\n")
		if det := requiredFails(t, w, "incus_daemon", "systemctl start incus").detail(t, "incus_daemon"); !strings.HasSuffix(det, "Error: second") {
			t.Errorf("detail = %q, want the last Error line", det)
		}
	}()
	d = requiredFails(t, w, "incus_daemon", "systemctl start incus")
	if det := d.detail(t, "incus_daemon"); !strings.Contains(det, "last line") || strings.Contains(det, "first line") {
		t.Fatalf("detail = %q", det)
	}
}

// advised runs init on a world whose required checks pass and returns the
// named advisory check, which must not change the exit code.
func advised(t *testing.T, w *initWorld, name string) (ok bool, detail, fix, stdout string) {
	t.Helper()
	o, d := w.runJSON("--config", w.cfgPath())
	if o.code != 0 || !d.Config.Written {
		t.Fatalf("code = %d, config = %+v\n%s", o.code, d.Config, o.stdout)
	}
	for _, c := range d.Checks {
		if c.Name == name {
			if c.Required {
				t.Errorf("%s is required", name)
			}
			return c.OK, c.Detail, c.Fix, o.stdout
		}
	}
	t.Fatalf("no check %q", name)
	return
}

func scriptServer(w *initWorld, server string) {
	w.runner = &runtest.Fake{T: w.t}
	w.runner.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9"}`})
	w.runner.On([]string{"incus", "query", "local:/1.0"}, runtest.Response{Stdout: server})
	w.runner.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: poolsJSON})
	w.runner.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: netsJSON})
	scriptTailscale(w.runner)
}

// Ubuntu 24.04's own incus, without qemu-system: containers work, VMs do not.
func TestInitAdvisesQEMUForVMs(t *testing.T) {
	w := newInitWorld(t)
	scriptServer(w, `{"api_extensions":["network_bridge_acl_devices"],"environment":{"driver":"lxc","server_version":"6.0.5"}}`)
	ok, _, fix, _ := advised(t, w, "incus_vm")
	if ok || !strings.Contains(fix, "qemu-system") || !strings.Contains(fix, "systemctl restart incus") {
		t.Fatalf("incus_vm: ok = %v, fix = %q", ok, fix)
	}
	if ok, _, _, _ := advised(t, newInitWorld(t), "incus_vm"); !ok {
		t.Fatal("incus_vm not ok with qemu")
	}
}

func TestInitAdvisesNewerIncusForIsolatedHosts(t *testing.T) {
	w := newInitWorld(t)
	scriptServer(w, `{"api_extensions":["network_acl"],"environment":{"driver":"lxc | qemu","server_version":"6.0.0"}}`)
	ok, detail, fix, _ := advised(t, w, "incus_version")
	if ok || !strings.Contains(detail, "6.0.0") || !strings.Contains(fix, "Zabbly") || !strings.Contains(fix, "6.0.4") {
		t.Fatalf("incus_version: ok = %v, detail = %q, fix = %q", ok, detail, fix)
	}
	if ok, detail, _, _ := advised(t, newInitWorld(t), "incus_version"); !ok || !strings.Contains(detail, "6.0.5") {
		t.Fatalf("incus_version with the extension: ok = %v, detail = %q", ok, detail)
	}
}

func TestInitIncusDownSkipsTheAdvisedIncusRows(t *testing.T) {
	w := newInitWorld(t)
	incusDown(t, w, "you incus-admin", "you incus-admin")
	d := requiredFails(t, w, "incus_daemon", "systemctl start incus")
	for _, n := range []string{"incus_version", "incus_vm"} {
		if det := d.detail(t, n); !strings.HasPrefix(det, "not checked") {
			t.Errorf("%s detail = %q", n, det)
		}
	}
}

// ssh dev@<env> needs this machine on the tailnet; init advises it and
// never prints the status output, which names the tailnet's machines.
func TestInitAdvisesTailscale(t *testing.T) {
	cases := map[string]struct {
		onPath bool
		resp   runtest.Response
		ok     bool
		want   string // in detail or fix
	}{
		"not installed": {false, runtest.Response{}, false, "tailscale.com/download"},
		"down":          {true, runtest.Response{Code: 1, Stderr: "failed to connect to local tailscaled"}, false, "tailscale up"},
		"logged out":    {true, runtest.Response{Stdout: `{"BackendState":"NeedsLogin","Self":{"DNSName":"laptop.tail1234.ts.net."}}`}, false, "NeedsLogin"},
		"running":       {true, runtest.Response{Stdout: `{"BackendState":"Running","Self":{"DNSName":"laptop.tail1234.ts.net."}}`}, true, "Running"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			w := newInitWorld(t)
			w.runner = &runtest.Fake{T: t}
			w.runner.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9"}`})
			w.runner.On([]string{"incus", "query", "local:/1.0"}, runtest.Response{Stdout: serverJSON})
			w.runner.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: poolsJSON})
			w.runner.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: netsJSON})
			if c.onPath {
				w.runner.On([]string{"/usr/bin/tailscale", "status", "--json"}, c.resp)
			} else {
				delete(w.path, "tailscale")
			}
			ok, detail, fix, stdout := advised(t, w, "tailscale")
			if ok != c.ok || !strings.Contains(detail+" "+fix, c.want) {
				t.Fatalf("ok = %v, detail = %q, fix = %q", ok, detail, fix)
			}
			if !ok && !strings.Contains(fix, "tailscale up") {
				t.Errorf("fix = %q", fix)
			}
			if strings.Contains(stdout, "tail1234") {
				t.Errorf("printed the status output:\n%s", stdout)
			}
		})
	}
}

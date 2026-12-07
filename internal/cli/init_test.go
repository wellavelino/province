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
	r.On([]string{"incus", "query", "local:/1.0"}, runtest.Response{Stdout: `{"api_version":"1.0"}`})
	r.On([]string{"incus", "query", "local:/1.0/storage-pools?recursion=1"}, runtest.Response{Stdout: poolsJSON})
	r.On([]string{"incus", "query", "local:/1.0/networks?recursion=1"}, runtest.Response{Stdout: netsJSON})
	return &initWorld{
		t:      t,
		home:   home,
		env:    map[string]string{"HOME": home, "USER": "you", "TS_AUTHKEY": authKey, "TS_API_KEY": apiKey},
		path:   map[string]string{"tofu": "/usr/bin/tofu", "incus": "/usr/bin/incus"},
		runner: r,
	}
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
	if !slices.Contains(d.Next, "province --config "+w.cfgPath()+" env create demo --apply") {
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
	if d.Config.Written {
		t.Errorf("config written after a failed check: %+v", d.Config)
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
	d := requiredFails(t, w, "incus", "linuxcontainers.org/incus")
	for _, n := range []string{"incus_daemon", "incus_storage_pool", "incus_bridge"} {
		if ok, _ := d.check(t, n); ok {
			t.Errorf("%s ok without incus", n)
		}
	}
}

// incusDown makes the daemon query fail and scripts id's answers.
func incusDown(t *testing.T, w *initWorld, sessionGroups, dbGroups string) {
	w.runner = &runtest.Fake{T: t}
	w.runner.On([]string{"/usr/bin/tofu", "version", "-json"}, runtest.Response{Stdout: `{"terraform_version":"1.13.9"}`})
	w.runner.On([]string{"incus", "query"}, runtest.Response{Code: 1, Stderr: "Error: permission denied"})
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
	requiredFails(t, w, "ssh_key", "ssh-keygen -t ed25519")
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

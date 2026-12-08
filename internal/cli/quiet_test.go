package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/proxmox"
	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/run/runtest"
	"github.com/wellavelino/province/internal/tofu"
)

// By default tofu is quiet and the env manager's host clients stream only
// the guests' step lines; -v and --verbose restore both streams.
func TestVerboseFlagReachesTofuAndHosts(t *testing.T) {
	for _, flag := range []string{"", "-v", "--verbose"} {
		w := newWorld(t)
		args := []string{"env", "create", "demo", "--apply"}
		if flag != "" {
			args = append(args, flag)
		}
		if o := w.run(args...); o.code != 0 {
			t.Fatalf("%q: %+v", flag, o)
		}
		verbose := flag != ""
		if len(w.tofuOpts) != 1 || w.tofuOpts[0].Verbose != verbose || w.tofuOpts[0].Log == nil || w.tofuOpts[0].Now == nil {
			t.Fatalf("%q: tofu options = %+v", flag, w.tofuOpts)
		}
		// The plugin cache lives under state_dir, in a name no env can have.
		if c := w.tofuOpts[0].PluginCacheDir; c != filepath.Join(w.stateDir, ".tofu-plugin-cache") {
			t.Fatalf("plugin cache dir = %q", c)
		}
		if len(w.hostLogs) == 0 {
			t.Fatalf("%q: no host built", flag)
		}
		for _, l := range w.hostLogs {
			if _, steps := l.(*stepLines); l == nil || steps == verbose {
				t.Fatalf("%q: host log = %v, want step lines only %v", flag, l, !verbose)
			}
		}
	}
}

func TestIncusHostsQuietByDefault(t *testing.T) {
	for _, flag := range []string{"", "--verbose"} {
		w, d, _ := incusWorld(t)
		args := []string{"env", "create", "api", "--host", "box", "--recipe", "go", "--apply"}
		if flag != "" {
			args = append(args, flag)
		}
		if o := runCLI(t, d, args...); o.code != 0 {
			t.Fatalf("%q: %+v", flag, o)
		}
		if len(w.incusLogs) == 0 {
			t.Fatalf("%q: no incus client built", flag)
		}
		for _, l := range w.incusLogs {
			if _, steps := l.(*stepLines); l == nil || steps != (flag == "") {
				t.Fatalf("%q: incus log = %v", flag, l)
			}
		}
	}
}

// guest move keeps streaming host stderr: vzdump progress is its only sign
// of life on a long transfer.
func TestGuestMoveStreamsHostOutputWithoutVerbose(t *testing.T) {
	w := newWorld(t)
	w.api["pve1"].Guests = []proxmox.Guest{{VMID: 105, Name: "demo", Status: "running", Type: "lxc"}}
	w.api["pve1"].Configs[105] = map[string]string{"rootfs": "local-lvm:vm-105-disk-0,size=8G", "net0": "name=eth0,bridge=vmbr0"}
	w.hosts["pve1"].State = "running"
	if o := w.run("guest", "move", "105", "--from", "pve1", "--to", "pve2", "--yes"); o.code != 0 {
		t.Fatalf("%+v", o)
	}
	if len(w.hostLogs) == 0 {
		t.Fatal("no host built")
	}
	for i, l := range w.hostLogs {
		if l == nil {
			t.Fatalf("host %d of the move got no log: %v", i, w.hostLogs)
		}
	}
}

// stdout is the result contract: -v changes stderr only.
func TestVerboseLeavesStdoutAlone(t *testing.T) {
	for _, json := range []bool{false, true} {
		for _, cmd := range [][]string{
			{"env", "create", "demo"},
			{"env", "create", "demo", "--apply"},
			{"env", "destroy", "demo", "--yes"},
		} {
			var outs [2]string
			for i, flags := range [][]string{nil, {"-v"}} {
				w := newWorld(t)
				if cmd[1] == "destroy" {
					if o := w.run("env", "create", "demo", "--apply"); o.code != 0 {
						t.Fatalf("setup: %+v", o)
					}
				}
				args := append(append([]string{}, cmd...), flags...)
				if json {
					args = append(args, "--json")
				}
				o := w.run(args...)
				if o.code != 0 {
					t.Fatalf("%v: %+v", args, o)
				}
				outs[i] = strings.ReplaceAll(o.stdout, w.stateDir, "<state>")
			}
			if outs[0] != outs[1] {
				t.Errorf("%v json=%v: stdout differs\nquiet:\n%s\nverbose:\n%s", cmd, json, outs[0], outs[1])
			}
		}
	}
}

// -v is verbose now; --version still prints the version, and the flag is
// on every command.
func TestVerboseFlagAndVersion(t *testing.T) {
	o := runCLI(t, Deps{Getenv: noEnv}, "--version")
	if o.code != 0 || !strings.HasPrefix(o.stdout, "province version ") {
		t.Fatalf("--version: %+v", o)
	}
	o = runCLI(t, Deps{Getenv: noEnv}, "env", "create", "--help")
	if o.code != 0 || !strings.Contains(o.stdout, "-v, --verbose") {
		t.Fatalf("help lacks -v, --verbose: %+v", o)
	}
}

// realTofu swaps the world's fake tofu for the real Exec over the scripted
// runner, so the CLI's stderr writer handles tofu's own output.
func realTofu(w *world, d *Deps) {
	d.NewTofu = func(token string, o tofu.Options) (tofu.Tofu, error) {
		w.tofuOpts = append(w.tofuOpts, o)
		return tofu.New(w.runner, func(string) (string, error) { return "/usr/bin/tofu", nil }, []string{"PATH=/usr/bin"}, token, o)
	}
}

const tofuBin = "/usr/bin/tofu"

func TestQuietApplyStderr(t *testing.T) {
	w := newWorld(t)
	d := w.deps()
	realTofu(w, &d)
	w.runner.On([]string{tofuBin, "init"}, runtest.Response{Stdout: "Initializing the backend...\nOpenTofu has been successfully initialized!\n"})
	w.runner.On([]string{tofuBin, "apply"}, runtest.Response{Stdout: "proxmox_virtual_environment_container.env: Creating...\nApply complete! Resources: 1 added.\n"})
	w.runner.On([]string{tofuBin, "output"}, runtest.Response{Stdout: `{"vmid":{"value":105}}`})
	o := runCLI(t, d, "env", "create", "demo", "--apply")
	if o.code != 0 {
		t.Fatalf("%+v", o)
	}
	t.Logf("stderr of a quiet env create demo --apply:\n%s", o.stderr)
	for _, want := range []string{"province: tofu init\u2026 done (0s)\n", "province: tofu apply\u2026 done (0s)\n", "province: timings: "} {
		if !strings.Contains(o.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, o.stderr)
		}
	}
	for _, noise := range []string{"Initializing", "Creating...", "Apply complete", "tofu output"} {
		if strings.Contains(o.stderr, noise) {
			t.Errorf("stderr has %q:\n%s", noise, o.stderr)
		}
	}
}

// A failed apply dumps tofu's whole output through the redacting stderr
// writer: the token in it never reaches the terminal, and --json still
// prints exactly one document on stdout.
func TestQuietApplyFailureDumpIsRedacted(t *testing.T) {
	for _, json := range []bool{false, true} {
		w := newWorld(t)
		d := w.deps()
		realTofu(w, &d)
		w.runner.On([]string{tofuBin, "init"}, runtest.Response{Stdout: "OpenTofu has been successfully initialized!\n"})
		w.runner.On([]string{tofuBin, "apply"}, runtest.Response{Code: 1,
			Stdout: "provider config: api_token = \"" + apiToken + "\"\nproxmox_virtual_environment_container.env: Creating...\n",
			Stderr: "Error: 596 Broken pipe\n"})
		args := []string{"env", "create", "demo", "--apply"}
		if json {
			args = append(args, "--json")
		}
		o := runCLI(t, d, args...)
		if o.code != 1 {
			t.Fatalf("json=%v: %+v", json, o)
		}
		if !json {
			t.Logf("stderr of a failing quiet apply:\n%s", o.stderr)
		}
		if strings.Contains(o.stderr+o.stdout, apiToken) || strings.Contains(o.stderr+o.stdout, "FAKE-EXAMPLE-0000") {
			t.Fatalf("json=%v: token leaked:\nstdout=%s\nstderr=%s", json, o.stdout, o.stderr)
		}
		dump := "province: tofu apply\u2026 failed (0s)\nprovider config: api_token = \"[redacted]\"\nproxmox_virtual_environment_container.env: Creating...\nError: 596 Broken pipe\n"
		if !strings.Contains(o.stderr, dump) {
			t.Fatalf("json=%v: stderr lacks the dump:\n%s", json, o.stderr)
		}
		if json {
			var doc errorDoc
			decodeOne(t, o.stdout, &doc)
			if doc.Code != "failed" || !strings.Contains(doc.Error, "596 Broken pipe") {
				t.Fatalf("doc = %+v", doc)
			}
		} else if o.stdout != "" {
			t.Fatalf("stdout = %q", o.stdout)
		}
	}
}

// failLogout makes tailscale logout in pve1's guest exit 1 with stderr.
func failLogout(w *world, stderr string) {
	w.hosts["pve1"].State = "running"
	w.api["pve1"].Guests = []proxmox.Guest{{VMID: 105, Name: "demo", Status: "running", Type: "lxc"}}
	w.hosts["pve1"].Fail = func(c string) error {
		if strings.Contains(c, "tailscale logout") {
			return fmt.Errorf("pct exec 105 on pve1: %w", run.MarkGuest(&run.ExitError{Cmd: "ssh -- pve1 pct exec 105 -- tailscale logout", Code: 1, Stderr: stderr}))
		}
		return nil
	}
}

const logoutStderr = "logout: \x1b[2Kbackend error key " + authKey + "\n"

// Quiet mode streams nothing from the guest, so a failed logout's stderr
// is in the destroy result: labelled, escaped and redacted in text, the
// guest_output field in JSON, never spliced into the warning.
func TestDestroyShowsLogoutGuestOutput(t *testing.T) {
	for _, json := range []bool{false, true} {
		w := newWorld(t)
		if o := w.run("env", "create", "demo", "--apply"); o.code != 0 {
			t.Fatalf("create: %+v", o)
		}
		failLogout(w, logoutStderr)
		args := []string{"env", "destroy", "demo", "--yes"}
		if json {
			args = append(args, "--json")
		}
		o := w.run(args...)
		if o.code != 0 || strings.Contains(o.stdout+o.stderr, authKey) {
			t.Fatalf("json=%v: %+v", json, o)
		}
		if json {
			var res struct {
				Warnings    []string `json:"warnings"`
				GuestOutput string   `json:"guest_output"`
			}
			decodeOne(t, o.stdout, &res)
			if res.GuestOutput != "logout: \x1b[2Kbackend error key [redacted]" || strings.Contains(strings.Join(res.Warnings, " "), "backend error") {
				t.Fatalf("json: %+v", res)
			}
			continue
		}
		want := "guest output:\n  logout: \\x1b[2Kbackend error key [redacted]\n"
		if !strings.Contains(o.stdout, want) || strings.Contains(o.stdout, "\x1b") {
			t.Fatalf("text stdout = %q", o.stdout)
		}
	}
}

func TestGCShowsLogoutGuestOutput(t *testing.T) {
	w := newWorld(t)
	t0 := time.Date(2026, 11, 8, 10, 15, 0, 0, time.UTC)
	if o := w.runAt(t0, "env", "create", "demo", "--apply", "--ttl", "1h"); o.code != 0 {
		t.Fatalf("create: %+v", o)
	}
	failLogout(w, logoutStderr)
	o := w.runAt(t0.Add(2*time.Hour), "env", "gc", "--yes")
	want := "guest output:\n  logout: \\x1b[2Kbackend error key [redacted]\n"
	if o.code != 0 || !strings.Contains(o.stdout, want) || strings.Contains(o.stdout+o.stderr, authKey) {
		t.Fatalf("gc: %+v", o)
	}
}

// twentyLines is a logout stderr long enough for its tail to be cut.
func twentyLines() string {
	var b strings.Builder
	for i := range 20 {
		fmt.Fprintf(&b, "logout step %d\n", i)
	}
	return b.String()
}

// A destroyed env's guest output never brings the --verbose hint, and
// stdout is the same with and without -v.
func TestDestroyedEnvNoHintAndSameStdout(t *testing.T) {
	var outs [2]string
	for i, flags := range [][]string{nil, {"-v"}} {
		w := newWorld(t)
		if o := w.run("env", "create", "demo", "--apply"); o.code != 0 {
			t.Fatalf("create: %+v", o)
		}
		failLogout(w, twentyLines())
		o := w.run(append([]string{"env", "destroy", "demo", "--yes"}, flags...)...)
		if o.code != 0 || !strings.Contains(o.stdout, "guest output:\n  (5 earlier stderr lines omitted)\n") || strings.Contains(o.stdout+o.stderr, "--verbose") {
			t.Fatalf("%v: %+v", flags, o)
		}
		outs[i] = strings.ReplaceAll(o.stdout, w.stateDir, "<state>")
	}
	if outs[0] != outs[1] {
		t.Fatalf("stdout differs:\n%s\n---\n%s", outs[0], outs[1])
	}
}

// A failed logout and then a failed tofu destroy: the guest output reaches
// writeError and gc's FAILED entry; the hint goes to stderr only.
func TestFailedDestroyKeepsLogoutGuestOutput(t *testing.T) {
	const hint = "province: re-run with --verbose to see the guest's full output\n"
	setup := func(t0 time.Time) *world {
		w := newWorld(t)
		if o := w.runAt(t0, "env", "create", "demo", "--apply", "--ttl", "1h"); o.code != 0 {
			t.Fatalf("create: %+v", o)
		}
		failLogout(w, twentyLines())
		w.tofu.Fail = func(c string) error {
			if strings.HasPrefix(c, "Destroy ") {
				return errors.New("tofu destroy failed")
			}
			return nil
		}
		return w
	}
	t0 := time.Date(2026, 11, 8, 10, 15, 0, 0, time.UTC)
	w := setup(t0)
	o := w.runAt(t0, "env", "destroy", "demo", "--yes")
	if o.code != 1 || o.stdout != "" || !strings.Contains(o.stderr, "guest output:\n  (5 earlier stderr lines omitted)\n") || !strings.HasSuffix(o.stderr, "logout step 19\n"+hint) {
		t.Fatalf("destroy: %+v", o)
	}
	w = setup(t0)
	o = w.runAt(t0.Add(2*time.Hour), "env", "gc", "--yes")
	if o.code != 1 || !strings.Contains(o.stdout, "FAILED demo") || !strings.Contains(o.stdout, "guest output:\n  (5 earlier stderr lines omitted)\n") ||
		strings.Contains(o.stdout, "--verbose") || !strings.Contains(o.stderr, hint) {
		t.Fatalf("gc: %+v", o)
	}
	o = w.runAt(t0.Add(2*time.Hour), "--json", "env", "gc", "--yes")
	var res struct{ Envs []map[string]any }
	decodeOne(t, o.stdout, &res)
	if o.code != 1 || len(res.Envs) != 1 || res.Envs[0]["outcome"] != "failed" {
		t.Fatalf("gc json: %d %+v", o.code, res)
	}
	if g, _ := res.Envs[0]["guest_output"].(string); !strings.HasSuffix(g, "logout step 19") {
		t.Fatalf("gc json: %+v", res)
	}
}

// tofu destroy succeeded but the state dir could not be removed: the guest
// is gone, so its output is shown without the re-run hint.
func TestRemovalFailureShowsGuestOutputWithoutHint(t *testing.T) {
	skipIfDirsWritable(t)
	t0 := time.Date(2026, 11, 8, 10, 15, 0, 0, time.UTC)
	setup := func() *world {
		w := newWorld(t)
		if o := w.runAt(t0, "env", "create", "demo", "--apply", "--ttl", "1h"); o.code != 0 {
			t.Fatalf("create: %+v", o)
		}
		failLogout(w, twentyLines())
		w.tofu.Fail = func(c string) error {
			if strings.HasPrefix(c, "Destroy ") {
				sub := filepath.Join(strings.TrimPrefix(c, "Destroy "), "locked")
				os.MkdirAll(sub, 0o700)
				os.WriteFile(filepath.Join(sub, "f"), nil, 0o600)
				os.Chmod(sub, 0o500)
				t.Cleanup(func() { os.Chmod(sub, 0o700) })
			}
			return nil
		}
		return w
	}
	o := setup().runAt(t0, "env", "destroy", "demo", "--yes")
	if o.code != 1 || !strings.Contains(o.stderr, "could not be removed") || !strings.Contains(o.stderr, "guest output:\n  (5 earlier stderr lines omitted)\n") || strings.Contains(o.stderr, "--verbose") {
		t.Fatalf("destroy: %+v", o)
	}
	o = setup().runAt(t0.Add(2*time.Hour), "env", "gc", "--yes")
	if o.code != 1 || !strings.Contains(o.stdout, "FAILED demo") || !strings.Contains(o.stdout, "guest output:\n") || strings.Contains(o.stdout+o.stderr, "--verbose") {
		t.Fatalf("gc: %+v", o)
	}
}

// skipIfDirsWritable skips the test where a read-only directory is
// writable anyway (root): it could not make a removal fail.
func skipIfDirsWritable(t *testing.T) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "ro")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
	if err := os.WriteFile(filepath.Join(dir, "probe"), nil, 0o600); err == nil {
		t.Skip("read-only directories are writable here (root?); cannot make the removal fail")
	}
}

package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/wellavelino/province/internal/proxmox"
	"github.com/wellavelino/province/internal/run"
)

// F14: a flag's help shows a value name only for a flag that takes one.
func TestFlagHelpValueNames(t *testing.T) {
	o := runCLI(t, Deps{Getenv: noEnv}, "env", "create", "--help")
	if o.code != 0 || !strings.Contains(o.stdout, "--ttl duration") || strings.Contains(o.stdout, "--protect env") || strings.Contains(o.stdout, "--ttl env") {
		t.Errorf("env create --help:\n%s", o.stdout)
	}
	a := &app{deps: Deps{Getenv: noEnv}}
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		c.LocalFlags().VisitAll(func(f *pflag.Flag) {
			name, _ := pflag.UnquoteUsage(f)
			if f.Value.Type() == "bool" && name != "" {
				t.Errorf("%s --%s: bool flag shows value name %q", c.CommandPath(), f.Name, name)
			}
			if strings.Contains(name, " ") {
				t.Errorf("%s --%s: value name %q is not one word", c.CommandPath(), f.Name, name)
			}
		})
		for _, s := range c.Commands() {
			walk(s)
		}
	}
	walk(a.rootCmd())
}

// F24: env gc's usage line shows --yes as optional; init's help names the
// storage pool and bridge checks.
func TestHelpMatchesREADME(t *testing.T) {
	if o := runCLI(t, Deps{Getenv: noEnv}, "env", "gc", "--help"); !strings.Contains(o.stdout, "env gc [--yes]") {
		t.Errorf("env gc --help:\n%s", o.stdout)
	}
	if o := runCLI(t, Deps{Getenv: noEnv}, "init", "--help"); !strings.Contains(o.stdout, "storage pool") || !strings.Contains(o.stdout, "bridge") {
		t.Errorf("init --help:\n%s", o.stdout)
	}
}

func writeRecord(t *testing.T, w *world, name, md string) {
	t.Helper()
	dir := filepath.Join(w.stateDir, name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "province.json"), []byte(md), 0o600); err != nil {
		t.Fatal(err)
	}
}

// F12, F36: every key: line of env show has its value in one column, and
// show and list name the guest kind, lxc for a record from before kinds.
func TestShowAlignedWithKind(t *testing.T) {
	w := newWorld(t)
	common := `"status":"planned","recipe":"go","isolated":true,"untrusted":true,"tag":"tag:x","expose_port":3000,"ttl":"2h","protected":true,"cpu":2,"ram":2048,"disk":8,"created_at":"2026-11-08T10:15:00Z","updated_at":"2026-11-08T10:15:00Z"`
	writeRecord(t, w, "old", `{"name":"old","host":"gone","node":"gone","vmid":105,`+common+`}`)
	writeRecord(t, w, "vm1", `{"name":"vm1","kind":"vm","host":"box","backend":"incus",`+common+`}`)
	for name, kind := range map[string]string{"old": "lxc", "vm1": "vm"} {
		o := w.run("env", "show", name)
		if o.code != 0 {
			t.Fatalf("show %s: %+v", name, o)
		}
		if !strings.Contains(o.stdout, "kind:         "+kind+"\n") {
			t.Errorf("show %s: no kind %s:\n%s", name, kind, o.stdout)
		}
		for _, l := range strings.Split(strings.TrimRight(o.stdout, "\n"), "\n") {
			k, v, ok := strings.Cut(l, ":")
			if !ok || len(k)+1 > 13 || len(l) < 14 || strings.TrimLeft(v, " ") != l[14:] {
				t.Errorf("show %s: line not aligned at column 14: %q", name, l)
			}
		}
	}
	o := w.run("env", "list")
	lines := strings.Split(o.stdout, "\n")
	if o.code != 0 || !strings.Contains(lines[0], " KIND ") || !strings.Contains(o.stdout, " lxc ") || !strings.Contains(o.stdout, " vm ") {
		t.Fatalf("list: %+v", o)
	}
	o = w.run("--json", "env", "show", "old")
	var v map[string]any
	decodeOne(t, o.stdout, &v)
	if v["kind"] != "lxc" {
		t.Fatalf("json kind = %v", v["kind"])
	}
}

// F33: an unknown env is refused (exit 2): nothing was attempted.
func TestUnknownEnvRefused(t *testing.T) {
	w := newWorld(t)
	for _, args := range [][]string{
		{"--json", "env", "show", "nosuch"},
		{"--json", "env", "destroy", "nosuch", "--yes"},
		{"--json", "env", "protect", "nosuch"},
		{"--json", "env", "provision", "nosuch"},
		{"--json", "env", "expose", "nosuch", "--port", "3000", "--yes"},
		{"--json", "env", "unexpose", "nosuch", "--yes"},
	} {
		o := w.run(args...)
		var doc errorDoc
		decodeOne(t, o.stdout, &doc)
		if o.code != 2 || doc.Code != "refused" || !strings.Contains(doc.Error, "not found") {
			t.Errorf("%v: %d %+v", args, o.code, doc)
		}
	}
}

// F16: JSON output keeps <, > and & as they are.
func TestJSONNotHTMLEscaped(t *testing.T) {
	w := newWorld(t)
	writeRecord(t, w, "demo", `{"name":"demo","kind":"lxc","host":"pve1","node":"pve1","status":"planned","recipe":"a<b>&c","created_at":"2026-11-08T10:15:00Z","updated_at":"2026-11-08T10:15:00Z"}`)
	o := w.run("--json", "env", "show", "demo")
	if o.code != 0 || !strings.Contains(o.stdout, `"recipe": "a<b>&c"`) || strings.Contains(o.stdout, `\u003c`) {
		t.Fatalf("show: %+v", o)
	}
	o = w.run("--json", "env", "show", "x&y")
	if !strings.Contains(o.stdout, "x&y") || strings.Contains(o.stdout, `\u0026`) || !strings.HasSuffix(o.stdout, "}\n") || strings.Count(o.stdout, "\n") != 1 {
		t.Fatalf("error doc: %q", o.stdout)
	}
}

const notRevoked = "NOT revoked (TS_API_KEY is not set)"

// F11: a warning is printed once, on stderr, in text mode; --json keeps it
// in warnings.
func TestWarningsOnceOnStderr(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 10, 15, 0, 0, time.UTC)
	for _, json := range []bool{false, true} {
		for _, cmd := range []string{"destroy", "gc"} {
			w := newWorld(t)
			if o := w.runAt(t0, "env", "create", "demo", "--apply", "--ttl", "1h"); o.code != 0 {
				t.Fatalf("create: %+v", o)
			}
			w.hosts["pve1"].State = "running"
			args := []string{"env", "destroy", "demo", "--yes"}
			if cmd == "gc" {
				args = []string{"env", "gc", "--yes"}
			}
			if json {
				args = append(args, "--json")
			}
			o := w.runAt(t0.Add(2*time.Hour), args...)
			if o.code != 0 {
				t.Fatalf("%s json=%v: %+v", cmd, json, o)
			}
			checkWarnedOnce(t, cmd, json, o, notRevoked)
		}

		w := newWorld(t)
		w.env["TS_API_KEY"] = apiKey
		args := []string{"env", "create", "demo", "--apply"}
		if json {
			args = append(args, "--json")
		}
		o := w.run(args...)
		if o.code != 0 {
			t.Fatalf("create json=%v: %+v", json, o)
		}
		checkWarnedOnce(t, "create", json, o, "no tailnet device named demo")
	}
}

// checkWarnedOnce asserts text mode has warn once on stderr and no
// warning on stdout, and --json lists it in warnings.
func checkWarnedOnce(t *testing.T, cmd string, json bool, o outcome, warn string) {
	t.Helper()
	if !strings.Contains(o.stderr, "province: warning: ") {
		t.Errorf("%s json=%v: no warning on stderr: %q", cmd, json, o.stderr)
	}
	if json {
		if !strings.Contains(o.stdout, `"warnings"`) || !strings.Contains(o.stdout, warn) {
			t.Errorf("%s: json warnings missing: %s", cmd, o.stdout)
		}
		return
	}
	if strings.Contains(o.stdout, "warning:") {
		t.Errorf("%s: warning repeated on stdout: %q", cmd, o.stdout)
	}
	if strings.Count(o.stderr, warn) != 1 {
		t.Errorf("%s: %q not once on stderr: %q", cmd, warn, o.stderr)
	}
}

// encodeJSON matches json.Marshal and MarshalIndent byte for byte, apart
// from <, > and &.
func TestEncodeJSONMatchesMarshal(t *testing.T) {
	v := map[string]any{"a": []int{1, 2}, "b": "x y\x1b", "c": map[string]string{}}
	for _, indent := range []string{"", "  "} {
		want, _ := json.MarshalIndent(v, "", indent)
		if indent == "" {
			want, _ = json.Marshal(v)
		}
		got, err := encodeJSON(v, indent)
		if err != nil || got != string(want)+"\n" {
			t.Errorf("indent %q: %q, want %q", indent, got, want)
		}
	}
	if got, _ := encodeJSON("echo x > /etc/f && a < b", ""); got != "\"echo x > /etc/f && a < b\"\n" {
		t.Errorf("got %q", got)
	}
}

// F15: a failed env provision names the step in error, keeps the guest's
// lines in guest_output, and exits 1.
func TestProvisionFailureJSON(t *testing.T) {
	w := newWorld(t)
	f, err := os.OpenFile(w.cfgPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString("recipes:\n  rp: { run: [\"true\", \"echo x > /etc/f && false\"] }\n")
	f.Close()
	if o := w.run("env", "create", "demo", "--apply"); o.code != 0 {
		t.Fatalf("create: %+v", o)
	}
	w.hosts["pve1"].State = "running"
	w.api["pve1"].Guests = []proxmox.Guest{{VMID: 105, Name: "demo", Status: "running", Type: "lxc"}}
	stderr := "province-recipe: run[1]: echo x > /etc/f && false\nprovince-recipe: failed at run[1] (exit 1)\n"
	w.hosts["pve1"].Fail = func(c string) error {
		if strings.HasSuffix(c, "bash -s") {
			return fmt.Errorf("pct exec 105 on pve1: %w", run.MarkGuest(&run.ExitError{Cmd: "pct exec 105 -- bash -s", Code: 1, Stderr: stderr}))
		}
		return nil
	}
	o := w.run("--json", "env", "provision", "demo", "--recipe", "rp")
	var doc errorDoc
	decodeOne(t, o.stdout, &doc)
	if o.code != 1 || doc.Code != "failed" || !strings.HasPrefix(doc.Error, "recipe rp failed at run[1] (exit 1); fix it, then run `province env provision demo --recipe rp`: ") ||
		!strings.Contains(doc.GuestOutput, "echo x > /etc/f && false") || strings.Contains(doc.Error, "echo") {
		t.Fatalf("provision: %d %+v", o.code, doc)
	}
}

// F11 for guest move: a preflight warning and a dump left behind are each
// printed once, on stderr; --json keeps both in warnings.
func TestGuestMoveWarningsOnce(t *testing.T) {
	for _, json := range []bool{false, true} {
		w := newWorld(t)
		w.api["pve1"].Guests = []proxmox.Guest{{VMID: 105, Name: "demo", Status: "running", Type: "lxc"}}
		w.api["pve1"].Configs[105] = map[string]string{"rootfs": "local-lvm:vm-105-disk-0,size=8G", "net0": "name=eth0,bridge=vmbr0", "lxc.cgroup2.devices.allow": "c 10:200 rwm"}
		w.hosts["pve1"].State = "running"
		w.hosts["pve2"].Fail = func(c string) error {
			if strings.Contains(c, " Remove ") {
				return fmt.Errorf("rm: permission denied")
			}
			return nil
		}
		args := []string{"guest", "move", "105", "--from", "pve1", "--to", "pve2", "--yes"}
		if json {
			args = append(args, "--json")
		}
		o := w.run(args...)
		if o.code != 0 {
			t.Fatalf("json=%v: %+v", json, o)
		}
		for _, warn := range []string{"lxc.cgroup2.devices.allow: c 10:200 rwm is tied to pve1", "not removed: rm: permission denied"} {
			if strings.Count(o.stderr, warn) != 1 || strings.Count(o.stdout, warn) != map[bool]int{false: 0, true: 1}[json] {
				t.Errorf("json=%v: %q: stdout %q stderr %q", json, warn, o.stdout, o.stderr)
			}
		}
	}
}

package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/run/runtest"
)

func TestGroupExecAndTunnel(t *testing.T) {
	w := newWorld(t)
	cfg, err := os.ReadFile(w.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg = append(cfg, "  - { name: vt, backend: virtax, network: n1 }\n"...)
	if err := os.WriteFile(w.cfgPath, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(w.stateDir, ".groups")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"name":"c1","host":"vt","network":"w1","ready":true,"machines":[{"env":"db","instance":"m1"}]}`
	if err := os.WriteFile(filepath.Join(dir, "c1.json"), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	exec := []string{"vx", "machine", "exec", "m1", "--no-terminal", "--"}
	w.runner.On(append(exec, "ok"), runtest.Response{Stdout: "row " + authKey})
	w.runner.On(append(exec, "bad"), runtest.Response{Code: 7, Stderr: "bad thing\n"})
	w.runner.On(append(exec, "gone"), runtest.Response{Code: vxExecFailed, Stderr: "no such machine"})
	w.runner.On([]string{"vx", "machine", "tunnel", "m1", "5432", "--listen", "15432"}, runtest.Response{})
	w.runner.On([]string{"vx", "machine", "tunnel", "m1", "5432", "--listen", "0"}, runtest.Response{})

	for _, c := range []struct {
		args   string
		code   int
		stdout string
		stderr string
	}{
		{"exec c1 db -- ok", 0, "row ", ""},
		{"exec c1 db -- bad", 7, "", "bad thing\n"},
		{"exec c1 db -- gone", 1, "", "province: "},
		{"exec c1 web -- ok", 2, "", "it has db"},
		{"exec c2 db -- ok", 2, "", "copy c2 not found"},
		{"exec c1 db", 2, "", "<command>"},
		{"tunnel c1 db 5432 --listen 15432", 0, "", ""},
		{"tunnel c1 db 5432", 0, "", ""},
		{"tunnel c1 db 99999", 2, "", "65535"},
		{"door c1 --env db", 2, "", "--to"},
		{"door c1 --to wiki:80", 2, "", "--env"},
		{"door c1 --env db --to wiki", 2, "", "<name>:<port>"},
		{"door c1 --env db --to wiki:80 --to WIKI:80=other:80", 2, "", "twice"},
		{"door c1 --env web --to wiki:80", 2, "", "it has db"},
		{"door c1 --env db --to db:5432", 2, "", "machine db of its own"},
		{"door c1 c1 --env db --to wiki:80", 2, "", "twice"},
		{"door c1 --env db --to wiki:443 --key wiki=NO_SUCH_KEY", 2, "", "not set"},
		{"door c1 --env db --to wiki:443 --key pay=NO_SUCH_KEY", 2, "", "no service of that name"},
		{"destroy c1", 2, "", "--yes"},
	} {
		o := w.run(append([]string{"group"}, strings.Fields(c.args)...)...)
		if o.code != c.code || !strings.HasPrefix(o.stdout, c.stdout) || !strings.Contains(o.stderr, c.stderr) || strings.Contains(o.stdout, authKey) {
			t.Errorf("%s: %+v", c.args, o)
		}
		if c.code == 7 && o.stderr != c.stderr {
			t.Errorf("%s: province added to the command's stderr: %q", c.args, o.stderr)
		}
	}
	if o := w.run("--json", "group", "list"); o.code != 0 || !strings.Contains(o.stdout, `"copies"`) || !strings.Contains(o.stdout, `"instance": "m1"`) {
		t.Errorf("list: %+v", o)
	}
}

func TestGroupOnAlertRefusals(t *testing.T) {
	w := newWorld(t)
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("a-token-of-enough-length"), 0o600); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{
		"r1 --env app":                    "--token-file",
		"r1 --env app --token-file /none": "/none",
		"r1 --env app --token-file " + token + " --listen 0.0.0.0:9":   "private network",
		"r1 --env app --token-file " + token + " -- no-such-command":   "no-such-command",
		"r1 --env app --token-file " + token + " --":                   "no command after --",
		"--env app --token-file " + token:                              "at least one copy",
		"r1 --token-file " + token:                                     "--env",
		"r1 --env nope --token-file " + token + " -- true with --json": "nope",
	} {
		if o := w.run(append([]string{"group", "on-alert"}, strings.Fields(args)...)...); o.code != 2 || !strings.Contains(o.stderr, want) {
			t.Errorf("%s: %+v", args, o)
		}
	}
	if o := w.run("--json", "group", "on-alert", "r1", "--env", "app"); o.code != 2 || !strings.Contains(o.stdout, "no --json") {
		t.Errorf("--json: %+v", o)
	}
}

func TestRunCommand(t *testing.T) {
	var out strings.Builder
	at := time.Date(2026, 12, 23, 9, 0, 0, 5e6, time.UTC)
	if err := runCommand(t.Context(), []string{"sh", "-c", `echo "$PROVINCE_COPIES at $PROVINCE_TAKEN_AT"`}, &out, "PROVINCE_COPIES=r1 r2", takenAtVar(at)); err != nil {
		t.Fatal(err)
	}
	if want := "r1 r2 at 2026-12-23T09:00:00.005Z\n"; out.String() != want {
		t.Errorf("%q, want %q", out.String(), want)
	}
	if err := runCommand(t.Context(), []string{"false"}, io.Discard); err == nil {
		t.Error("a command that failed gave no error")
	}

	// What the command started ends with it, and gets the time to clean up.
	pidFile, cleaned := filepath.Join(t.TempDir(), "pid"), filepath.Join(t.TempDir(), "cleaned")
	child := "(trap 'sleep 0.3; echo >" + cleaned + "; exit' TERM; echo >" + pidFile + "; while :; do sleep 0.1; done) >/dev/null 2>&1 &"
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		for {
			if b, _ := os.ReadFile(pidFile); strings.HasSuffix(string(b), "\n") {
				cancel()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	began := time.Now()
	if err := runCommand(ctx, []string{"sh", "-c", child + " wait"}, io.Discard); err == nil {
		t.Error("a canceled command gave no error")
	}
	if d := time.Since(began); d > 5*time.Second {
		t.Errorf("it took %s to end", d)
	}
	if _, err := os.Stat(cleaned); err != nil {
		t.Errorf("the child was killed during its cleanup: %v", err)
	}
	if err := runCommand(ctx, []string{"true"}, io.Discard); err == nil {
		t.Error("a command started after the cancel")
	}
}

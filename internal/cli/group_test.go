package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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

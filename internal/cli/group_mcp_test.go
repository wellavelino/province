package cli

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestParseDoors(t *testing.T) {
	open, reach, err := parseDoors([]string{"app=wiki:443", "app=pay:80=localhost:9000", "db=wiki:443"}, []string{"app", "db"})
	if err != nil {
		t.Fatal(err)
	}
	if len(open["app"]) != 2 || len(open["db"]) != 1 || open["app"][1].Target != "localhost:9000" {
		t.Errorf("doors = %v", open)
	}
	if want := []string{"wiki:443 from app", "pay:80 from app", "wiki:443 from db"}; !slices.Equal(reach, want) {
		t.Errorf("reach = %q, want %q", reach, want)
	}
}

func TestGroupMCPRefusals(t *testing.T) {
	w := newWorld(t)
	for args, want := range map[string]string{
		"--env app check.sh":                                  "after --",
		"--env app --":                                        "no check after --",
		"--env app -- /no/such/check":                         "the check after --",
		"--env app --max 0":                                   "from 1 to 20",
		"--env app --door wiki:443":                           "<env>=<name>:<port>",
		"--env app --door db=wiki:443":                        "one of the --env names",
		"--env app --door app=wiki":                           "<name>:<port>",
		"--env app --door app=wiki:80 --door app=wiki:80=x:1": "twice",
	} {
		o := w.run(append([]string{"group", "mcp"}, strings.Fields(args)...)...)
		if o.code != 2 || o.stdout != "" || !strings.Contains(o.stderr, want) {
			t.Errorf("%s: %+v, want %q", args, o, want)
		}
	}
}

// fakeVx is a cluster with the running machines m1 and m2, and as many copies
// as asked for. It talks on stderr, as vx does.
const fakeVx = `#!/bin/bash
echo "$1 $2 ${*: -1}" >&2
echo "$*" >>"$(dirname "$0")/calls"
case "$1 $2" in
"machine list")
  case "$*" in
  *--label* | *--disk*) echo '{"machines":[]}' ;;
  *) echo '{"machines":[{"id":"m1","phase":"running","labels":{"province-env":"app"}},{"id":"m2","phase":"running","labels":{"province-env":"db"}}]}' ;;
  esac ;;
"disk list") echo '{"disks":[]}' ;;
"point get") echo '{"disks":[{"name":"boot","disk":"f1"}]}' ;;
"machine capture" | "network create" | "disk copy" | "machine create") echo "{\"id\":\"x$RANDOM$RANDOM\"}" ;;
esac
`

// A client may kill the server as soon as it is done with it, with nobody left
// to read what it prints. The copies must go all the same.
func TestGroupMCPKilled(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "province")
	if out, err := exec.Command("go", "build", "-o", bin, "../../cmd/province").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	write := func(name, text string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("bin/vx", fakeVx, 0o700)
	write("province.yaml", "state_dir: "+dir+"/envs\nuser: dev\ntailscale: { tag: \"tag:dev\" }\n"+
		"ssh_public_keys: [\"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA x\"]\n"+
		"hosts:\n  - { name: vt, backend: virtax, network: n1 }\n", 0o600)
	for env, id := range map[string]string{"app": "m1", "db": "m2"} {
		write("envs/"+env+"/province.json", `{"name":"`+env+`","kind":"vm","backend":"virtax","host":"vt","instance":"`+id+`","status":"bootstrapped"}`, 0o600)
	}

	for i, verbose := range []string{"--verbose=false", "--verbose"} {
		// Names of its own: the server before still holds its locks for a
		// moment after its last record is gone.
		c := exec.Command(bin, verbose, "--config", dir+"/province.yaml", "group", "mcp", "--env", "app", "--env", "db", "--name", fmt.Sprint("run", i))
		c.Env = append(os.Environ(), "PATH="+dir+"/bin:"+os.Getenv("PATH"))
		in, err := c.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := c.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		messages, err := c.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		go func() { _, _ = io.Copy(io.Discard, messages) }()
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		s, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(t.Context(), &mcp.IOTransport{Reader: out, Writer: in}, nil)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.CallTool(t.Context(), &mcp.CallToolParams{Name: "make_copies", Arguments: map[string]any{"count": 2}})
		if err != nil || res.IsError {
			t.Fatalf("make_copies: %s, %v", said(res), err)
		}
		records := func() []string {
			found, err := filepath.Glob(dir + "/envs/.groups/*.json")
			if err != nil {
				t.Fatal(err)
			}
			return found
		}
		if n := len(records()); n != 2 {
			t.Fatalf("%d copies", n)
		}
		if err := c.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		for _, p := range []io.Closer{messages, out, in} {
			_ = p.Close()
		}
		_ = c.Wait()
		for deadline := time.Now().Add(20 * time.Second); len(records()) > 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: left %q", verbose, records())
			}
		}
	}
}

// said is the text of a tool's answer.
func said(res *mcp.CallToolResult) string {
	if res == nil {
		return ""
	}
	var all []string
	for _, c := range res.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			all = append(all, t.Text)
		}
	}
	return strings.Join(all, "\n")
}

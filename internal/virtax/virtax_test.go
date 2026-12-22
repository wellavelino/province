package virtax

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/run/runtest"
)

var ctx = context.Background()

func newClient(t *testing.T) (*Client, *runtest.Fake, *bytes.Buffer) {
	f, log := &runtest.Fake{T: t}, &bytes.Buffer{}
	return &Client{Runner: f, Log: log}, f, log
}

func wantCommands(t *testing.T, f *runtest.Fake, want ...string) {
	t.Helper()
	if got := f.Commands(); !slices.Equal(got, want) {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestMachines(t *testing.T) {
	c, f, _ := newClient(t)
	f.On([]string{"vx", "machine", "list"}, runtest.Response{Stdout: `{"machines":[{"id":"m1","name":"api","phase":"running","labels":{"province-env":"api"}},{"id":"m2","name":"x","phase":"stopped"}]}`})
	ms, err := c.Machines(ctx)
	if err != nil || len(ms) != 2 || ms[0].Env() != "api" || ms[0].Phase != PhaseRunning || ms[1].Env() != "" {
		t.Fatalf("machines = %+v, %v", ms, err)
	}
	wantCommands(t, f, "vx machine list --json")
}

func TestEnvLeftovers(t *testing.T) {
	c, f, _ := newClient(t)
	f.On([]string{"vx", "machine"}, runtest.Response{Stdout: `{"machines":[{"id":"m1"}]}`})
	f.On([]string{"vx", "disk"}, runtest.Response{Stdout: `{"disks":[{"id":"d1"},{"id":"d2"}]}`})
	ms, merr := c.EnvMachines(ctx, "api")
	ds, derr := c.EnvDisks(ctx, "api")
	if merr != nil || derr != nil || !slices.Equal(ms, []string{"m1"}) || !slices.Equal(ds, []string{"d1", "d2"}) {
		t.Fatalf("machines %v %v, disks %v %v", ms, merr, ds, derr)
	}
	wantCommands(t, f, "vx machine list --label province-env=api --json", "vx disk list --label province-env=api --json")
}

func TestBadJSONIsAnError(t *testing.T) {
	c, f, _ := newClient(t)
	f.On([]string{"vx"}, runtest.Response{Stdout: "no machines"})
	if _, err := c.Machines(ctx); err == nil || !strings.Contains(err.Error(), "bad JSON") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckNetwork(t *testing.T) {
	c, f, _ := newClient(t)
	f.Once([]string{"vx", "network", "get"}, runtest.Response{Code: 3})
	f.On([]string{"vx", "network", "get"}, runtest.Response{Code: 7})
	if err := c.CheckNetwork(ctx, "n1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("exit 3: err = %v", err)
	}
	if err := c.CheckNetwork(ctx, "n1"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("exit 7: err = %v", err)
	}
}

func TestCreateDisk(t *testing.T) {
	from := "vx disk from-image debian:13 --name api-boot --label province-env=api --json"
	for _, tc := range []struct {
		gib  int
		want []string
	}{
		{10, []string{from, "vx disk wait d1"}},
		{40, []string{from, "vx disk wait d1", "vx disk grow d1 40G"}},
	} {
		c, f, _ := newClient(t)
		f.On([]string{"vx", "disk", "from-image"}, runtest.Response{Stdout: `{"id":"d1"}`})
		f.On([]string{"vx", "disk"}, runtest.Response{})
		if id, err := c.CreateDisk(ctx, "api", "debian:13", tc.gib); err != nil || id != "d1" {
			t.Fatalf("disk = %q, %v", id, err)
		}
		wantCommands(t, f, tc.want...)
	}
}

// Ctrl-C during a create must not lose the id of what the cluster made.
func TestCreateFinishesAfterCancel(t *testing.T) {
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	c := &Client{Runner: ctxRunner{}, Log: io.Discard}
	if id, err := c.CreateMachine(canceled, MachineSpec{Name: "api"}); err != nil || id != "m1" {
		t.Fatalf("machine = %q, %v", id, err)
	}
	if err := c.Ping(canceled, "m1"); !errors.Is(err, context.Canceled) {
		t.Fatalf("ping: err = %v", err)
	}
}

// ctxRunner answers {"id":"m1"} unless its context is canceled.
type ctxRunner struct{ run.Runner }

func (ctxRunner) Run(ctx context.Context, c run.Cmd) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	_, err := io.WriteString(c.Stdout, `{"id":"m1"}`)
	return err
}

func TestCreateDiskRemovesAFailedDisk(t *testing.T) {
	c, f, _ := newClient(t)
	f.On([]string{"vx", "disk", "from-image"}, runtest.Response{Stdout: `{"id":"d1"}`})
	f.On([]string{"vx", "disk", "wait"}, runtest.Response{Code: 4, Stderr: "image not found"})
	f.On([]string{"vx", "disk", "remove"}, runtest.Response{})
	if _, err := c.CreateDisk(ctx, "api", "debian:13", 40); err == nil {
		t.Fatal("no error")
	}
	if cmds := f.Commands(); cmds[len(cmds)-1] != "vx disk remove d1" {
		t.Fatalf("commands = %v", cmds)
	}
}

func TestCreateMachineKeepsTheCommandLast(t *testing.T) {
	c, f, _ := newClient(t)
	f.On([]string{"vx"}, runtest.Response{Stdout: `{"id":"m1"}`})
	id, err := c.CreateMachine(ctx, MachineSpec{Name: "api", Env: "api", KnownAs: "api", Disk: "d1", Network: "n1", CPU: 2, RAM: 2048, Command: []string{"/bin/x", "--json"}})
	if err != nil || id != "m1" {
		t.Fatalf("machine = %q, %v", id, err)
	}
	wantCommands(t, f, "vx machine create d1 --name api --label province-env=api --cpus 2 --memory 2048M --net eth0=n1 --known-as eth0=api --json -- /bin/x --json")
}

func TestCreateWithoutAnIDFails(t *testing.T) {
	c, f, _ := newClient(t)
	f.On([]string{"vx"}, runtest.Response{Stdout: `{}`})
	if _, err := c.CreateMachine(ctx, MachineSpec{}); err == nil || !strings.Contains(err.Error(), "no id") {
		t.Fatalf("err = %v", err)
	}
}

func TestDeleteMachine(t *testing.T) {
	for name, tc := range map[string]struct {
		stop, remove int
		ok           bool
	}{
		"running":         {0, 0, true},
		"already stopped": {4, 0, true},
		"already gone":    {3, 3, true},
		"refused":         {4, 4, false},
		"cluster down":    {7, 7, false},
	} {
		c, f, _ := newClient(t)
		f.On([]string{"vx", "machine", "stop"}, runtest.Response{Code: tc.stop})
		f.On([]string{"vx", "machine", "remove"}, runtest.Response{Code: tc.remove})
		if err := c.DeleteMachine(ctx, "m1"); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v", name, err)
		}
		wantCommands(t, f, "vx machine stop m1 --force --wait", "vx machine remove m1 --disks boot")
	}
}

func TestExec(t *testing.T) {
	c, f, log := newClient(t)
	f.On([]string{"vx", "machine", "exec"}, runtest.Response{Stdout: "out", Stderr: "err"})
	var out bytes.Buffer
	if err := c.Exec(ctx, "m1", strings.NewReader("in"), &out, "bash", "-s"); err != nil {
		t.Fatal(err)
	}
	if out.String() != "out" || log.String() != "err" || f.Calls()[0].Stdin != "in" {
		t.Fatalf("out %q, log %q, stdin %q", out.String(), log.String(), f.Calls()[0].Stdin)
	}
	log.Reset()
	if err := c.Ping(ctx, "m1"); err != nil || log.Len() != 0 {
		t.Fatalf("ping: %v, log %q", err, log.String())
	}
	wantCommands(t, f, "vx machine exec m1 --no-terminal --input -- bash -s", "vx machine exec m1 --no-terminal -- true")
}

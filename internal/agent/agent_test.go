package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// host stands in for the machines.
type host struct {
	mu      sync.Mutex
	copies  []string
	remade  map[string]bool // copies that someone else made anew
	execs   []string
	open    map[string]bool
	forkErr error
	broken  error    // what Destroy returns
	left    []string // copies a failed fork leaves
}

func (h *host) server() *Server {
	h.open = map[string]bool{}
	return &Server{
		Version: "test", Envs: []string{"app", "db"}, Prefix: "agent", Max: 3,
		Now: time.Now, Logf: func(string, ...any) {},
		Find: func(name string) (string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			switch {
			case !slices.Contains(h.copies, name):
				return "", nil
			case h.remade[name]:
				return "theirs", nil
			}
			return "id of " + name, nil
		},
		Fork: func(ctx context.Context, names []string) (time.Time, map[string]string, error) {
			at := time.Now()
			ids := func(names []string) map[string]string {
				all := map[string]string{}
				for _, n := range names {
					all[n] = "id of " + n
				}
				return all
			}
			select {
			case <-ctx.Done():
				return at, nil, ctx.Err()
			case <-time.After(10 * time.Second):
			}
			if h.forkErr != nil {
				h.copies = append(h.copies, h.left...)
				return at, ids(h.left), h.forkErr
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			h.copies = append(h.copies, names...)
			return at, ids(names), nil
		},
		Exec: func(ctx context.Context, name, env string, out io.Writer, argv ...string) (int, error) {
			h.mu.Lock()
			h.execs = append(h.execs, name+" "+env+" "+strings.Join(argv, " "))
			h.mu.Unlock()
			switch cmd := argv[len(argv)-1]; cmd {
			case "false":
				return 1, nil
			case "hang":
				<-ctx.Done()
				return 0, ctx.Err()
			case "much":
				_, err := io.WriteString(out, "first"+strings.Repeat("x", 3*maxOutput)+"last")
				return 0, err
			}
			_, err := io.WriteString(out, "hello\n")
			return 0, err
		},
		Destroy: func(ctx context.Context, name string) error {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Second):
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			i := slices.Index(h.copies, name)
			if i < 0 {
				return errors.New(name + " not found") // as province does
			}
			if h.broken != nil {
				return h.broken
			}
			h.copies = slices.Delete(h.copies, i, i+1)
			return nil
		},
	}
}

type client struct {
	t    *testing.T
	s    *mcp.ClientSession
	done chan error // what Run returned
	stop context.CancelFunc
	gone func() // disconnects at once, whatever is under way
}

func connect(t *testing.T, s *Server) *client {
	t.Helper()
	fromClient, toServer := io.Pipe()
	fromServer, toClient := io.Pipe()
	ours, theirs := &mcp.IOTransport{Reader: fromClient, Writer: toClient}, &mcp.IOTransport{Reader: fromServer, Writer: toServer}
	ctx, cancel := context.WithCancel(context.Background())
	c := &client{t: t, done: make(chan error, 1), stop: cancel, gone: func() { _ = toServer.Close(); _ = fromServer.Close() }}
	go func() { c.done <- s.Run(ctx, ours) }()
	var err error
	c.s, err = mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(context.Background(), theirs, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// call returns a tool's result as JSON, or its error.
func (c *client) call(tool string, args map[string]any) (string, error) {
	res, err := c.s.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return "", err
	}
	if res.IsError {
		return "", errors.New(res.Content[0].(*mcp.TextContent).Text)
	}
	b, err := json.Marshal(res.StructuredContent)
	return string(b), err
}

func (c *client) ok(tool string, args map[string]any, want string) {
	c.t.Helper()
	if got, err := c.call(tool, args); err != nil || !strings.Contains(got, want) {
		c.t.Errorf("%s %v = %s, %v; want %s", tool, args, got, err, want)
	}
}

func (c *client) refused(tool string, args map[string]any, want string) {
	c.t.Helper()
	if got, err := c.call(tool, args); err == nil || !strings.Contains(err.Error(), want) {
		c.t.Errorf("%s %v = %s, %v; want an error with %q", tool, args, got, err, want)
	}
}

// end disconnects and waits for the server.
func (c *client) end() {
	c.t.Helper()
	c.gone()
	if err := <-c.done; err != nil {
		c.t.Errorf("Run = %v", err)
	}
	c.stop()
	_ = c.s.Close()
}

type m = map[string]any

func TestAgentWorksInItsOwnCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &host{copies: []string{"agent-2", "theirs"}}
		c := connect(t, h.server())
		c.ok("list_copies", nil, `"copies":[]`)
		c.refused("make_copies", m{"count": 0}, "at least 1")
		c.refused("make_copies", m{"count": 4}, "at most 3")
		c.ok("make_copies", m{"count": 2}, `"copies":["agent-1","agent-3"]`) // agent-2 exists
		c.refused("make_copies", m{"count": 1}, "try again in 6")
		time.Sleep(betweenForks)
		c.refused("make_copies", m{"count": 2}, "you have 2")
		c.refused("make_copies", m{"count": math.MaxInt64}, "you have 2")
		c.ok("make_copies", m{"count": 1}, `"agent-4"`)

		c.ok("run", m{"copy": "agent-3", "machine": "db", "command": "hi there"}, `"output":"hello\n"`)
		c.ok("run", m{"copy": "agent-3", "machine": "db", "command": "false", "timeout_seconds": 5}, `"exit_code":1`)
		if want := []string{"agent-3 db timeout -k 5 120 sh -c hi there", "agent-3 db timeout -k 5 5 sh -c false"}; !slices.Equal(h.execs, want) {
			t.Errorf("ran %q, want %q", h.execs, want)
		}
		c.refused("run", m{"copy": "agent-3", "machine": "web", "command": "x"}, "it has app, db")
		c.refused("run", m{"copy": "agent-3", "machine": "db", "command": "x", "timeout_seconds": 601}, "600")
		c.refused("run", m{"copy": "agent-3", "machine": "db", "command": "x", "timeout_seconds": 18446744074}, "600")
		for _, name := range []string{"theirs", "agent-2", "app", ""} {
			c.refused("run", m{"copy": name, "machine": "db", "command": "x"}, "you have no copy")
			c.refused("throw_away", m{"copies": []string{"agent-3", name}}, "you have no copy")
		}
		c.refused("check", m{"copy": "agent-3"}, "unknown tool") // there is none

		c.ok("throw_away", m{"copies": []string{"agent-4", "agent-4"}}, `["agent-4"]`)
		c.refused("run", m{"copy": "agent-4", "machine": "db", "command": "x"}, "you have no copy")
		c.end()
		if want := []string{"agent-2", "theirs"}; !slices.Equal(h.copies, want) {
			t.Errorf("left %q, want %q", h.copies, want)
		}
	})
}

func TestOutputIsCut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := connect(t, (&host{}).server())
		c.ok("make_copies", m{"count": 1}, "agent-1")
		got, err := c.call("run", m{"copy": "agent-1", "machine": "app", "command": "much"})
		if err != nil || len(got) > maxOutput+200 || !strings.Contains(got, `"first`) || !strings.Contains(got, `last"`) || !strings.Contains(got, "bytes left out") || !strings.Contains(got, `"cut":true`) {
			t.Errorf("run = %d bytes, %v", len(got), err)
		}
		c.end()
	})
}

func TestCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := (&host{}).server()
		start := time.Now()
		code, fail := 0, error(nil)
		running := 0
		s.Check = func(_ context.Context, name string, at time.Time, out io.Writer) (int, error) {
			if running++; running > 1 {
				t.Error("two checks at once")
			}
			time.Sleep(time.Second)
			running--
			fmt.Fprintf(out, "%s %s", name, at.Sub(start))
			return code, fail
		}
		c := connect(t, s)
		c.ok("make_copies", m{"count": 2}, "agent-1")
		var wg sync.WaitGroup
		for _, n := range []string{"agent-1", "agent-2"} {
			wg.Go(func() { c.ok("check", m{"copy": n}, `{"output":"`+n+` 0s","passed":true}`) })
		}
		wg.Wait()
		code = 1
		c.ok("check", m{"copy": "agent-1"}, `"passed":false`)
		code, fail = 0, errors.New("no such file")
		c.refused("check", m{"copy": "agent-1"}, "no such file")
		c.refused("check", m{"copy": "app"}, "you have no copy")
		c.end()
	})
}

func TestFailedForkCountsNoCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &host{forkErr: errors.New("no room")}
		c := connect(t, h.server())
		c.refused("make_copies", m{"count": 3}, "no room")
		c.refused("make_copies", m{"count": 3}, "once a minute")
		h.forkErr = nil
		time.Sleep(betweenForks)
		c.ok("make_copies", m{"count": 3}, `["agent-4","agent-5","agent-6"]`)
		c.end()
	})
}

func TestAtMostSoManyCommands(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := connect(t, (&host{}).server())
		c.ok("make_copies", m{"count": 1}, "agent-1")
		for range maxRuns {
			go func() { _, _ = c.call("run", m{"copy": "agent-1", "machine": "app", "command": "hang"}) }()
		}
		synctest.Wait()
		c.refused("run", m{"copy": "agent-1", "machine": "app", "command": "x"}, "run already")
		c.end()
	})
}

func TestOneForkAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := connect(t, (&host{}).server())
		var wg sync.WaitGroup
		wg.Go(func() { c.ok("make_copies", m{"count": 1}, "agent-1") })
		synctest.Wait()
		c.refused("make_copies", m{"count": 1}, "being made already")
		wg.Wait()
		c.end()
	})
}

// One copy that is gone or can't be removed must not keep the others.
func TestThrowAwayFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &host{broken: errors.New("busy")}
		c := connect(t, h.server())
		c.ok("make_copies", m{"count": 3}, "agent-1")
		c.refused("throw_away", m{"copies": []string{"agent-1", "agent-2"}}, "busy")
		h.broken = nil
		h.copies = slices.DeleteFunc(h.copies, func(n string) bool { return n == "agent-1" }) // by someone else
		time.Sleep(betweenForks)
		c.refused("make_copies", m{"count": 1}, "you have 3")
		c.ok("throw_away", m{"copies": []string{"agent-1"}}, "agent-1")
		c.ok("make_copies", m{"count": 1}, "agent-4")
		h.copies = slices.DeleteFunc(h.copies, func(n string) bool { return n == "agent-2" })
		c.end()
		if len(h.copies) > 0 {
			t.Errorf("left %q", h.copies)
		}
	})
}

func TestDisconnectWhileThrowingAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &host{}
		c := connect(t, h.server())
		c.ok("make_copies", m{"count": 3}, "agent-1")
		go func() { _, _ = c.call("throw_away", m{"copies": []string{"agent-1", "agent-2"}}) }()
		time.Sleep(500 * time.Millisecond)
		c.end()
		if len(h.copies) > 0 {
			t.Errorf("left %q", h.copies)
		}
	})
}

// Copies that a failed fork left count, can't be used, and go at the end.
func TestFailedForkLeavesCopies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &host{forkErr: errors.New("no login reset"), left: []string{"agent-1", "agent-2"}}
		c := connect(t, h.server())
		c.refused("make_copies", m{"count": 2}, "no login reset")
		h.forkErr = nil
		time.Sleep(betweenForks)
		c.ok("list_copies", nil, `"broken":true`)
		c.refused("make_copies", m{"count": 2}, "you have 2")
		c.refused("run", m{"copy": "agent-1", "machine": "db", "command": "x"}, "throw it away")
		c.ok("throw_away", m{"copies": []string{"agent-1"}}, "agent-1")
		c.end()
		if len(h.copies) > 0 {
			t.Errorf("left %q", h.copies)
		}
	})
}

// A copy that someone else made under the name of one the agent had is not
// the agent's.
func TestNameUsedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &host{}
		c := connect(t, h.server())
		c.ok("make_copies", m{"count": 2}, "agent-1")
		h.remade = map[string]bool{"agent-1": true, "agent-2": true}
		c.refused("run", m{"copy": "agent-1", "machine": "db", "command": "x"}, "is gone")
		c.ok("throw_away", m{"copies": []string{"agent-1"}}, "agent-1")
		c.end()
		if want := []string{"agent-1", "agent-2"}; !slices.Equal(h.copies, want) || len(h.execs) > 0 {
			t.Errorf("left %q, ran %q", h.copies, h.execs)
		}
	})
}

// However it ends, the copies go, unless they are to be kept.
func TestEnd(t *testing.T) {
	for _, how := range []string{"disconnect", "signal"} {
		for _, keep := range []bool{false, true} {
			t.Run(fmt.Sprint(how, " keep ", keep), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					h := &host{}
					s := h.server()
					s.Keep = keep
					c := connect(t, s)
					c.ok("make_copies", m{"count": 1}, "agent-1")
					go func() { _, _ = c.call("run", m{"copy": "agent-1", "machine": "app", "command": "hang"}) }()
					synctest.Wait()
					if how == "signal" {
						c.stop()
					}
					start := time.Now()
					c.end()
					if d := time.Since(start); d > 2*time.Second {
						t.Errorf("ending took %s", d)
					}
					if got := len(h.copies) == 1; got != keep {
						t.Errorf("left %q", h.copies)
					}
				})
			})
		}
	}
}

func TestDoors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &host{}
		s := h.server()
		s.Reach = []string{"wiki:443 from app", "mirror:80 from app"}
		s.Doors = func(ctx context.Context, name string, opened func()) error {
			time.Sleep(5 * time.Second)
			if name == "agent-2" {
				return errors.New("no python3")
			}
			h.mu.Lock()
			h.open[name] = true
			h.mu.Unlock()
			opened()
			<-ctx.Done()
			h.mu.Lock()
			h.open[name] = false
			h.mu.Unlock()
			return ctx.Err()
		}
		c := connect(t, s)
		if about := c.s.InitializeResult().Instructions; !strings.Contains(about, "wiki:443 from app, mirror:80 from app") {
			t.Errorf("instructions: %s", about)
		}
		c.ok("make_copies", m{"count": 3}, `"door_errors":{"agent-2":"no python3"}`)
		if !h.open["agent-1"] || !h.open["agent-3"] {
			t.Errorf("open doors: %v", h.open) // they are open once the agent knows of the copies
		}
		c.ok("list_copies", nil, `"door_error":"no python3","name":"agent-2"`)
		c.ok("throw_away", m{"copies": []string{"agent-1"}}, "agent-1")
		synctest.Wait()
		if h.open["agent-1"] || !h.open["agent-3"] {
			t.Errorf("open doors: %v", h.open)
		}
		c.end()
		if h.open["agent-3"] || len(h.copies) > 0 {
			t.Errorf("open doors: %v, copies: %v", h.open, h.copies)
		}
	})
}

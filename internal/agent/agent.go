// Package agent lets an AI agent ask for copies of running envs: an MCP server
// with a few tools, whose limits the person who starts it sets.
package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	// betweenForks is how long after one fork the next may start: each pauses
	// the originals.
	betweenForks = time.Minute
	// defaultRun and maxRun are how long a command may run in a copy.
	defaultRun = 2 * time.Minute
	maxRun     = 10 * time.Minute
	// maxRuns is how many commands may run at once.
	maxRuns = 16
	// maxOutput is how many bytes of a command's output an agent gets.
	maxOutput = 20_000
	// cleanupTime is how long removing the copies may take at the end.
	cleanupTime = 5 * time.Minute
)

// Server serves one agent. The agent can reach only copies it made itself.
type Server struct {
	Version string
	Envs    []string // what a copy holds
	Prefix  string   // the copies are named <prefix>-1, <prefix>-2 and so on
	Max     int      // how many copies may exist at once
	Keep    bool     // leave the copies when the agent disconnects
	Now     func() time.Time
	Logf    func(format string, args ...any)

	// Find returns the id of the copy called name, or "" if there is none. A
	// name can come back for someone else's copy, an id cannot.
	Find func(name string) (id string, err error)
	// Fork returns the ids of the copies by name. With an error those are the
	// ones that it made and could not remove.
	Fork func(ctx context.Context, names []string) (takenAt time.Time, ids map[string]string, err error)
	// Exec runs argv in env's machine of a copy and returns its exit code.
	Exec    func(ctx context.Context, name, env string, out io.Writer, argv ...string) (int, error)
	Destroy func(ctx context.Context, name string) error
	// Check judges a copy from outside, and returns 0 for one that is right.
	// It is nil if there is no check.
	Check func(ctx context.Context, name string, takenAt time.Time, out io.Writer) (int, error)

	// Doors lets copy name reach the services in Reach until ctx is canceled. It
	// calls opened once they can be reached.
	Doors    func(ctx context.Context, name string, opened func()) error
	Internet bool     // copies have full internet access
	Reach    []string // such as "wiki.corp.example:443 from app"; may be empty

	mu       sync.Mutex
	copies   map[string]*copied
	next     int // the number of the last copy
	forking  int // copies being made
	lastFork time.Time
	checking chan struct{} // holds one: checks may use fixed ports
	running  chan struct{} // holds one for each command in a copy
	calls    sync.WaitGroup
	life     context.Context // ends when the agent is gone
}

// copied is a copy that the agent made.
type copied struct {
	id      string
	takenAt time.Time
	broken  bool               // its fork failed, and it could not be removed
	shut    context.CancelFunc // closes its doors
	opened  chan struct{}      // closed once its doors are open
	doors   chan struct{}      // closed once they are shut
	doorErr error              // why they closed; set before doors is closed
}

type copiesOut struct {
	Copies   []string  `json:"copies"`
	Machines []string  `json:"machines" jsonschema:"the machines each copy has"`
	TakenAt  time.Time `json:"taken_at" jsonschema:"the moment the copies are from"`
	// Doors has the copies that do not reach the services.
	Doors map[string]string `json:"door_errors,omitempty" jsonschema:"copies that reach no service, and why"`
}

type listed struct {
	Name    string    `json:"name"`
	TakenAt time.Time `json:"taken_at"`
	Broken  bool      `json:"broken,omitempty" jsonschema:"it was not made properly: throw it away"`
	Door    string    `json:"door_error,omitempty" jsonschema:"why the copy reaches no service any more"`
}

type listOut struct {
	Copies   []listed `json:"copies"`
	Machines []string `json:"machines"`
	Max      int      `json:"max_copies"`
	Internet bool     `json:"internet" jsonschema:"copies have full internet access"`
	Reach    []string `json:"reachable_services" jsonschema:"what a copy can reach outside itself without internet access"`
}

type commandOut struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	Cut      bool   `json:"cut,omitempty" jsonschema:"the middle of the output was left out"`
}

type checkOut struct {
	Passed bool   `json:"passed"`
	Output string `json:"output"`
	Cut    bool   `json:"cut,omitempty"`
}

type destroyedOut struct {
	Destroyed []string `json:"destroyed"`
}

type (
	noArgs   struct{}
	makeArgs struct {
		Count int `json:"count" jsonschema:"how many copies to make, all from the same moment"`
	}
	runArgs struct {
		Copy    string `json:"copy"`
		Machine string `json:"machine"`
		Command string `json:"command" jsonschema:"a command line for sh, run as root"`
		Seconds int    `json:"timeout_seconds,omitempty" jsonschema:"stop it after this long: 120 if not given, at most 600"`
	}
	copyArgs struct {
		Copy string `json:"copy"`
	}
	copiesArgs struct {
		Copies []string `json:"copies"`
	}
)

func (s *Server) mcpServer(ctx context.Context) *mcp.Server {
	reach := "A copy has no internet access and reaches nothing outside itself."
	switch {
	case s.Internet:
		reach = "A copy has full internet access, so what it sends to the outside is real: don't send emails, payments or changes to real services."
		if len(s.Reach) > 0 {
			reach += " It also reaches " + strings.Join(s.Reach, ", ") + "."
		}
	case len(s.Reach) > 0:
		reach = "A copy has no internet access. Outside itself it reaches only these real services, and what you send them counts: " + strings.Join(s.Reach, ", ") + "."
	}
	about := fmt.Sprintf(`Private copies of a running system, to try things out in. A copy holds the machines %s with their memory and programs as they were at one moment. In a copy they find each other by those names. %s Nothing done in a copy changes the original.

Make a copy for each idea, at most %d at once, try the idea with run, and throw the copy away. Copies hold real data: don't repeat passwords or personal data from them.`, strings.Join(s.Envs, ", "), reach, s.Max)
	if s.Check != nil {
		about += "\n\nUse check to have a copy judged from outside. It decides whether an idea works, not you."
	}
	if !s.Keep {
		about += "\n\nAll copies are thrown away when this session ends. So report what you did in the copy that worked: a person has to do the same on the original."
	}
	srv := mcp.NewServer(&mcp.Implementation{Name: "province", Version: s.Version}, &mcp.ServerOptions{Instructions: about, Capabilities: &mcp.ServerCapabilities{}})
	addTool(ctx, s, srv, "make_copies", "Copy the running system, memory included. The original stands still for a moment, so ask for all the copies you need at once. Can take minutes.", s.makeCopies)
	addTool(ctx, s, srv, "list_copies", "List your copies and the names of the machines in each.", s.list)
	addTool(ctx, s, srv, "run", "Run a command line as root in one machine of a copy. There is no terminal and no input. To leave a program running, start it with setsid and send its output to a file.", s.run)
	if s.Check != nil {
		addTool(ctx, s, srv, "check", "Have a copy judged from outside.", s.check)
	}
	addTool(ctx, s, srv, "throw_away", "Remove copies for good. The original is not touched.", s.throwAway)
	return srv
}

// addTool adds a tool whose calls also end when ctx is canceled, and that Run
// waits for.
func addTool[In, Out any](ctx context.Context, s *Server, srv *mcp.Server, name, about string, f func(context.Context, In) (Out, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: about}, func(call context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		var none Out
		s.mu.Lock()
		if ctx.Err() != nil {
			s.mu.Unlock()
			return nil, none, errors.New("province is stopping")
		}
		s.calls.Add(1)
		s.mu.Unlock()
		defer s.calls.Done()
		call, cancel := context.WithCancel(call)
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		out, err := f(call, in)
		if err != nil {
			return nil, none, err
		}
		return nil, out, nil
	})
}

// Run serves until the agent disconnects or ctx is canceled. Then it ends what
// is under way and, unless Keep is set, removes the copies.
func (s *Server) Run(ctx context.Context, t mcp.Transport) error {
	s.copies = map[string]*copied{}
	calls, cancel := context.WithCancel(ctx)
	defer cancel()
	s.life, s.checking, s.running = calls, make(chan struct{}, 1), make(chan struct{}, maxRuns)
	err := s.mcpServer(calls).Run(ctx, untilClosed{t, cancel})
	if ctx.Err() != nil || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, syscall.EPIPE) {
		err = nil // that is how it ends
	}
	s.mu.Lock()
	cancel() // with the lock held: no call starts after this
	s.mu.Unlock()
	s.calls.Wait()

	var left []string
	for name, c := range s.copies {
		<-c.doors
		left = append(left, name)
	}
	slices.Sort(left)
	if len(left) == 0 {
		return err
	}
	if s.Keep {
		s.Logf("the agent is gone; its copies stay: %s", strings.Join(left, " "))
		return err
	}
	s.Logf("the agent is gone: removing %s", strings.Join(left, " "))
	clean, cancelClean := context.WithTimeout(context.WithoutCancel(ctx), cleanupTime)
	defer cancelClean()
	return errors.Join(err, s.remove(clean, left))
}

// find reports whether the copy the agent made as name is still there.
func (s *Server) find(name string, c *copied) (bool, error) {
	id, err := s.Find(name)
	return id == c.id, err
}

// remove destroys copies each on its own, so that one that fails, or that someone
// else has destroyed already, does not keep the others.
func (s *Server) remove(ctx context.Context, names []string) error {
	failed := make([]error, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Go(func() {
			s.mu.Lock()
			c := s.copies[n]
			s.mu.Unlock()
			if c == nil {
				return // removed since
			}
			there, err := s.find(n, c)
			if err == nil && there {
				err = s.Destroy(ctx, n)
			}
			if failed[i] = err; err != nil {
				return
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			delete(s.copies, n)
		})
	}
	wg.Wait()
	return errors.Join(failed...)
}

// untilClosed is a transport that calls gone when the agent has disconnected.
// The SDK would let the calls under way finish first.
type untilClosed struct {
	mcp.Transport
	gone func()
}

type connection struct {
	mcp.Connection
	gone func()
}

func (t untilClosed) Connect(ctx context.Context) (mcp.Connection, error) {
	c, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return connection{c, t.gone}, nil
}

func (c connection) Read(ctx context.Context) (jsonrpc.Message, error) {
	msg, err := c.Connection.Read(ctx)
	if err != nil {
		c.gone()
	}
	return msg, err
}

func (s *Server) makeCopies(ctx context.Context, in makeArgs) (out copiesOut, err error) {
	names, err := s.reserve(in.Count)
	if err != nil {
		return out, err
	}
	s.Logf("the agent asks for %s", strings.Join(names, " "))
	at, ids, err := s.Fork(ctx, names)
	made, err := s.keep(names, ids, at, err)
	if err != nil {
		return out, err
	}
	out = copiesOut{Copies: names, Machines: s.Envs, TakenAt: at, Doors: map[string]string{}}
	for i, c := range made {
		select {
		case <-c.opened:
		case <-c.doors:
			if c.doorErr != nil {
				out.Doors[names[i]] = c.doorErr.Error()
			}
		case <-ctx.Done():
			return out, ctx.Err()
		}
	}
	return out, nil
}

// keep records what a fork made, or what it left if it failed with err.
func (s *Server) keep(names []string, ids map[string]string, at time.Time, err error) ([]*copied, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forking, s.lastFork = 0, s.Now()
	if err != nil {
		// What could not be removed still counts, and goes at the end.
		for n, id := range ids {
			s.copies[n] = &copied{id: id, broken: true, shut: func() {}, doors: closed}
		}
		return nil, err
	}
	var made []*copied
	for _, n := range names {
		s.copies[n] = s.open(n, ids[n], at)
		made = append(made, s.copies[n])
	}
	return made, nil
}

// open returns the record of new copy name, with its doors opening.
func (s *Server) open(name, id string, at time.Time) *copied {
	c := &copied{id: id, takenAt: at, opened: make(chan struct{}), doors: make(chan struct{})}
	ctx, cancel := context.WithCancel(s.life)
	c.shut = cancel
	if s.Doors == nil {
		close(c.doors)
		return c
	}
	go func() {
		defer close(c.doors)
		defer cancel()
		if err := s.Doors(ctx, name, func() { close(c.opened) }); err != nil && ctx.Err() == nil {
			c.doorErr = err
			s.Logf("%s reaches no service any more: %v", name, err)
		}
	}()
	return c
}

// reserve picks the names of n new copies, if that many may be made now.
func (s *Server) reserve(n int) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch wait := betweenForks - s.Now().Sub(s.lastFork); {
	case s.forking > 0:
		return nil, errors.New("copies are being made already: wait for them")
	case n < 1:
		return nil, errors.New("count must be at least 1")
	case n > s.Max-len(s.copies):
		return nil, fmt.Errorf("at most %d copies may exist at once, and you have %d: throw some away first, or ask for fewer", s.Max, len(s.copies))
	case !s.lastFork.IsZero() && wait > 0:
		return nil, fmt.Errorf("making copies pauses the original, so it is possible once a minute: try again in %d s", int(wait.Seconds())+1)
	}
	var names []string
	for next := s.next; ; {
		next++
		name := fmt.Sprintf("%s-%d", s.Prefix, next)
		id, err := s.Find(name)
		if err != nil {
			return nil, err
		}
		if id == "" {
			names = append(names, name)
		}
		if len(names) == n {
			s.next, s.forking = next, n
			return names, nil
		}
	}
}

var closed = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// own returns the moment that copy name is from, if the agent made it.
func (s *Server) own(name string) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.copies[name]
	if !ok {
		return time.Time{}, fmt.Errorf("you have no copy %q: see list_copies", name)
	}
	if c.broken {
		return time.Time{}, fmt.Errorf("copy %s was not made properly: throw it away", name)
	}
	if there, err := s.find(name, c); err != nil || !there {
		return time.Time{}, errors.Join(fmt.Errorf("copy %s is gone: someone else removed it", name), err)
	}
	return c.takenAt, nil
}

func (s *Server) list(context.Context, noArgs) (listOut, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := listOut{Copies: []listed{}, Machines: s.Envs, Max: s.Max, Internet: s.Internet, Reach: append([]string{}, s.Reach...)}
	for name, c := range s.copies {
		l := listed{Name: name, TakenAt: c.takenAt, Broken: c.broken}
		select {
		case <-c.doors:
			if c.doorErr != nil {
				l.Door = c.doorErr.Error()
			}
		default:
		}
		out.Copies = append(out.Copies, l)
	}
	slices.SortFunc(out.Copies, func(a, b listed) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

func (s *Server) run(ctx context.Context, in runArgs) (out commandOut, err error) {
	if _, err := s.own(in.Copy); err != nil {
		return out, err
	}
	if !slices.Contains(s.Envs, in.Machine) {
		return out, fmt.Errorf("a copy has no machine %q: it has %s", in.Machine, strings.Join(s.Envs, ", "))
	}
	limit := defaultRun
	switch most := int(maxRun.Seconds()); {
	case in.Seconds < 0 || in.Seconds > most:
		return out, fmt.Errorf("timeout_seconds must be from 1 to %d", most)
	case in.Seconds > 0:
		limit = time.Duration(in.Seconds) * time.Second
	}
	select {
	case s.running <- struct{}{}:
		defer func() { <-s.running }()
	default:
		return out, fmt.Errorf("%d commands run already: wait for one to end", maxRuns)
	}
	s.Logf("%s %s$ %s", in.Copy, in.Machine, oneLine(in.Command))
	// The guest stops the command itself; the context is for a guest that hangs.
	ctx, cancel := context.WithTimeout(ctx, limit+15*time.Second)
	defer cancel()
	var buf ends
	out.ExitCode, err = s.Exec(ctx, in.Copy, in.Machine, &buf, "timeout", "-k", "5", fmt.Sprint(int(limit.Seconds())), "sh", "-c", in.Command)
	out.Output, out.Cut = buf.String()
	if out.ExitCode == 124 || out.ExitCode == 137 {
		out.Output += fmt.Sprintf("\n(exit code %d: probably stopped because it took more than %s)", out.ExitCode, limit)
	}
	return out, withOutput(err, out.Output)
}

// withOutput adds to err what the command had printed.
func withOutput(err error, output string) error {
	if err == nil || output == "" {
		return err
	}
	return fmt.Errorf("%w; the output until then:\n%s", err, output)
}

func (s *Server) check(ctx context.Context, in copyArgs) (out checkOut, err error) {
	select {
	case s.checking <- struct{}{}:
		defer func() { <-s.checking }()
	case <-ctx.Done():
		return out, ctx.Err()
	}
	at, err := s.own(in.Copy)
	if err != nil {
		return out, err
	}
	var buf ends
	code, err := s.Check(ctx, in.Copy, at, &buf)
	out.Passed = err == nil && code == 0
	out.Output, out.Cut = buf.String()
	s.Logf("%s: the check ended with exit code %d", in.Copy, code)
	return out, withOutput(err, out.Output)
}

func (s *Server) throwAway(ctx context.Context, in copiesArgs) (out destroyedOut, err error) {
	if len(in.Copies) == 0 {
		return out, errors.New("name the copies to throw away")
	}
	names := slices.Compact(slices.Sorted(slices.Values(in.Copies)))
	s.mu.Lock()
	for _, n := range names {
		if s.copies[n] == nil {
			s.mu.Unlock()
			return out, fmt.Errorf("you have no copy %q: see list_copies", n)
		}
	}
	for _, n := range names {
		s.copies[n].shut()
	}
	s.mu.Unlock()
	if err := s.remove(ctx, names); err != nil {
		return out, err // what is left still counts, and the end tries again
	}
	return destroyedOut{names}, nil
}

// oneLine shortens a command for the log.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 150 {
		s = string(r[:150]) + "..."
	}
	return s
}

// ends keeps the first and the last half of maxOutput bytes: a log's cause is
// often at its start, and its result at its end.
type ends struct {
	mu         sync.Mutex
	head, tail []byte
	dropped    int
}

func (b *ends) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	k := min(n, maxOutput/2-len(b.head))
	b.head = append(b.head, p[:k]...)
	b.tail = append(b.tail, p[k:]...)
	if over := len(b.tail) - maxOutput/2; over > 0 {
		b.tail = append(b.tail[:0], b.tail[over:]...)
		b.dropped += over
	}
	return n, nil
}

func (b *ends) String() (text string, cut bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.dropped == 0 {
		return strings.ToValidUTF8(string(b.head)+string(b.tail), "?"), false
	}
	return strings.ToValidUTF8(fmt.Sprintf("%s\n(%d bytes left out)\n%s", b.head, b.dropped, b.tail), "?"), true
}

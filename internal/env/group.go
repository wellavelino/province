package env

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/door"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/virtax"
)

// groupsDir is the directory in state_dir with one record per group copy,
// <name>.json. The dot keeps it apart from the env state dirs.
const groupsDir = ".groups"

// GroupCopy is a copy of a group of envs, all taken at the same moment, on a
// network of its own without internet access.
type GroupCopy struct {
	Name      string         `json:"name"`
	Host      string         `json:"host"`
	Network   string         `json:"network"` // virtax network id
	CreatedAt time.Time      `json:"created_at"`
	Machines  []GroupMachine `json:"machines"`
	// Connections is how many TCP connections between the machines were open
	// at the copy and go on in it.
	Connections int `json:"connections"`
	// Points are the captures the copy is started from, while it is made.
	Points []string `json:"points,omitempty"`
	// Ready is false for a copy whose fork was cut off.
	Ready bool `json:"ready"`
}

// ID tells the copy from a later one with the same name.
func (g *GroupCopy) ID() string { return g.CreatedAt.Format(time.RFC3339Nano) }

// GroupMachine is the copy of one env.
type GroupMachine struct {
	Env      string `json:"env"`
	Instance string `json:"instance"`
	// Internet is true once the machine may reach the internet.
	Internet bool `json:"internet"`
}

// GroupForkResult is the outcome of group fork.
type GroupForkResult struct {
	Host string   `json:"host"`
	Envs []string `json:"envs"`
	// TakenAt is just before the first env was paused: the copies hold
	// everything the envs had done by then.
	TakenAt time.Time `json:"taken_at"`
	// PausedMs is how long each env stood still, at most.
	PausedMs map[string]int64 `json:"paused_ms"`
	Copies   []*GroupCopy     `json:"copies"`
	Warnings []string         `json:"warnings"`
	Timings  map[string]int64 `json:"timings_ms"`
}

// GroupDestroyResult is the outcome of group destroy.
type GroupDestroyResult struct {
	Destroyed []string `json:"destroyed"`
}

// machineName is the host name of env's machine in the copy.
func (g *GroupCopy) machineName(env string) string { return g.Name + "-" + env }

// machineLabel is the env label of env's machine in the copy. No env has it:
// env names hold no dot.
func (g *GroupCopy) machineLabel(env string) string { return g.Name + "." + env }

// networkName names the copy's network, for a person who looks for it.
func (g *GroupCopy) networkName() string { return "province-" + g.Name }

func (m *Manager) groupFile(name string) string {
	return filepath.Join(m.Cfg.StateDir, groupsDir, name+".json")
}

func (m *Manager) lockGroup(name string) (unlock func(), err error) {
	if err := config.ValidName(name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	return m.lockFile("copy "+name, "group."+name+".lock")
}

func (m *Manager) writeGroup(g *GroupCopy) error {
	if err := mkdirAll(filepath.Join(m.Cfg.StateDir, groupsDir)); err != nil {
		return err
	}
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(m.groupFile(g.Name), append(b, '\n'))
}

func (m *Manager) readGroup(name string) (*GroupCopy, error) {
	b, err := os.ReadFile(m.groupFile(name))
	if err != nil {
		return nil, err
	}
	var g GroupCopy
	if err := json.Unmarshal(b, &g); err != nil {
		return nil, fmt.Errorf("%s: %w", m.groupFile(name), err)
	}
	return &g, nil
}

// GroupShow returns the record of copy name.
func (m *Manager) GroupShow(name string) (*GroupCopy, error) {
	if err := config.ValidName(name); err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	g, err := m.readGroup(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errs.Refusedf("copy %s not found in %s", name, filepath.Join(m.Cfg.StateDir, groupsDir))
	}
	return g, err
}

// GroupList returns the records of all copies, by name.
func (m *Manager) GroupList() ([]*GroupCopy, error) {
	files, err := os.ReadDir(filepath.Join(m.Cfg.StateDir, groupsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	out := []*GroupCopy{}
	for _, f := range files {
		name, ok := strings.CutSuffix(f.Name(), ".json")
		if !ok { // left by a write that was cut off
			continue
		}
		g, err := m.readGroup(name)
		switch {
		case errors.Is(err, fs.ErrNotExist): // destroyed since
		case err != nil:
			return nil, err
		default:
			out = append(out, g)
		}
	}
	return out, nil
}

// groupBackend returns the virtax host copy g is on, checked to be the
// cluster vx uses: on another one its machines would look gone.
func (m *Manager) groupBackend(ctx context.Context, g *GroupCopy) (virtaxBackend, *virtax.Client, error) {
	h, err := m.hostOf(&Metadata{Name: g.Name, Host: g.Host, Backend: config.BackendVirtax})
	if err != nil {
		return virtaxBackend{}, nil, err
	}
	b := virtaxBackend{m: m, h: h}
	c, err := b.client()
	if err == nil {
		err = b.checkCluster(ctx, c)
	}
	return b, c, err
}

// inParallel runs f(0) to f(n-1) at once and joins their errors.
func inParallel(n int, f func(i int) error) error {
	all := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { all[i] = f(i) })
	}
	wg.Wait()
	return errors.Join(all...)
}

// repeated returns the first name that is in names twice, or "".
func repeated(names []string) string {
	for i, n := range names {
		if slices.Contains(names[:i], n) {
			return n
		}
	}
	return ""
}

// checkGroupNames refuses names that group fork can't use.
func checkGroupNames(envs, names []string) error {
	switch {
	case len(names) == 0:
		return errs.Refusedf("group fork needs the name of at least one copy")
	case len(envs) == 0:
		return errs.Refusedf("group fork needs --env, once for each env to copy")
	case repeated(names) != "":
		return errs.Refusedf("copy %s is named twice", repeated(names))
	case repeated(envs) != "":
		return errs.Refusedf("--env %s is given twice", repeated(envs))
	}
	for _, name := range names {
		if err := config.ValidName(name); err != nil {
			return &errs.Error{Kind: errs.Refused, Err: err}
		}
		for _, env := range envs {
			if err := config.ValidName((&GroupCopy{Name: name}).machineName(env)); err != nil {
				return &errs.Error{Kind: errs.Refused, Err: err}
			}
		}
	}
	return nil
}

// groupSource loads env for a group fork and checks that it runs.
func (m *Manager) groupSource(ctx context.Context, env string) (*Metadata, virtaxBackend, *virtax.Client, error) {
	md, b, c, err := m.virtaxEnv(env, "group fork")
	if err == nil {
		_, err = m.runningGuest(ctx, md, "group fork")
	}
	return md, b, c, err
}

func sameHost(a, b *Metadata) error {
	if a.Host != b.Host {
		return errs.Refusedf("env %s is on %s and env %s on %s: a group must be on one host", a.Name, a.Host, b.Name, b.Host)
	}
	return nil
}

// GroupForkCheck finds out, without changing anything, whether GroupFork can
// copy envs under names once the copies in GroupHeld are gone.
func (m *Manager) GroupForkCheck(ctx context.Context, envs, names []string) error {
	if err := checkGroupNames(envs, names); err != nil {
		return err
	}
	var first *Metadata
	for _, env := range envs {
		md, _, _, err := m.groupSource(ctx, env)
		if err != nil {
			return err
		}
		if first == nil {
			first = md
		}
		if err := sameHost(first, md); err != nil {
			return err
		}
	}
	return nil
}

// GroupID returns the ID of copy name, or "" if there is none.
func (m *Manager) GroupID(name string) (string, error) {
	g, err := m.readGroup(name)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return g.ID(), nil
}

// GroupHeld returns those of names that a copy has.
func (m *Manager) GroupHeld(names []string) ([]string, error) {
	copies, err := m.GroupList()
	var held []string
	for _, g := range copies {
		if slices.Contains(names, g.Name) {
			held = append(held, g.Name)
		}
	}
	return held, err
}

// GroupFork copies running envs, memory included, as they all were at one
// moment, once for each of names. Each copy has a network of its own, on which
// its machines find each other by the envs' names, and the connections that were
// open between them go on; if that fails, it is a warning. A copy keeps the envs'
// identities, Tailscale logins included, so it has no internet access: GroupOpen
// gives it that. All copies are made, or none. With an error, the
// result is nil or has only the copies that could not be removed again.
func (m *Manager) GroupFork(ctx context.Context, envs, names []string) (out *GroupForkResult, err error) {
	start := m.Now()
	if err := checkGroupNames(envs, names); err != nil {
		return nil, err
	}
	copies := make([]*GroupCopy, len(names))
	for i, name := range names {
		unlock, err := m.lockGroup(name)
		if err != nil {
			return nil, err
		}
		defer unlock()
		copies[i] = &GroupCopy{Name: name, CreatedAt: start.UTC()}
		for _, env := range envs {
			copies[i].Machines = append(copies[i].Machines, GroupMachine{Env: env})
		}
		switch _, err := m.readGroup(name); {
		case err == nil:
			return nil, errs.Refusedf("copy %s already exists: choose another name, or destroy it first", name)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
	}

	var b virtaxBackend
	var c *virtax.Client
	src := make([]*Metadata, len(envs))
	for i, env := range envs {
		unlock, err := m.lock(env, false)
		if err != nil {
			return nil, err
		}
		defer unlock()
		if src[i], b, c, err = m.virtaxEnv(env, "group fork"); err != nil {
			return nil, err
		}
		if err := sameHost(src[0], src[i]); err != nil {
			return nil, err
		}
	}
	for _, g := range copies {
		g.Host = b.h.Name
	}
	if err := inParallel(len(envs)*(1+len(copies)), func(i int) error {
		k := i % len(envs)
		if i < len(envs) {
			_, err := m.runningGuest(ctx, src[k], "group fork")
			return err
		}
		g := copies[i/len(envs)-1]
		return b.checkLeftovers(ctx, c, &Metadata{Name: g.machineLabel(envs[k])})
	}); err != nil {
		return nil, err
	}

	res := &GroupForkResult{Host: b.h.Name, Envs: envs, PausedMs: map[string]int64{}, Copies: copies, Warnings: []string{}, Timings: map[string]int64{}}
	phase := start
	timed := func(name string) {
		now := m.Now()
		res.Timings[name], phase = now.Sub(phase).Milliseconds(), now
	}
	timed("preflight")
	// Each step is recorded before the next, so that group destroy can remove
	// what a fork that was cut off left.
	defer func() {
		if err == nil {
			return
		}
		all := []error{err}
		out = &GroupForkResult{}
		for _, g := range copies {
			ctx, cancel := virtax.CleanupContext(ctx)
			defer cancel()
			if derr := m.destroyGroup(ctx, b, c, g); derr != nil {
				out.Copies = append(out.Copies, g)
				all = append(all, fmt.Errorf("copy %s is not fully removed; run `province group destroy %s --yes`: %w", g.Name, g.Name, derr))
			}
		}
		err = &errs.Error{Kind: errs.Failed, Err: errors.Join(all...)}
	}()
	if err = inParallel(len(copies), func(i int) error {
		g := copies[i]
		if err := m.writeGroup(g); err != nil {
			return err
		}
		id, err := c.CreateNetwork(ctx, g.networkName())
		if err != nil {
			return fmt.Errorf("%w (if `vx network list` shows a network %s, remove it)", err, g.networkName())
		}
		g.Network = id
		return m.writeGroup(g)
	}); err != nil {
		return nil, err
	}
	timed("networks")

	m.logf("pausing %s to copy them at one moment", strings.Join(envs, ", "))
	points, err := m.freeze(ctx, c, src, res)
	timed("pause")
	for _, g := range copies {
		g.Points = slices.DeleteFunc(slices.Clone(points), func(p string) bool { return p == "" })
		err = errors.Join(err, m.writeGroup(g))
	}
	if err != nil {
		return nil, err
	}
	m.logf("%s run again; saving their state", strings.Join(envs, ", "))
	boots := make([]string, len(points))
	if err = inParallel(len(points), func(i int) (err error) {
		if err := c.WaitPoint(ctx, points[i]); err != nil {
			return err
		}
		boots[i], err = c.BootDisk(ctx, points[i])
		return err
	}); err != nil {
		return nil, err
	}
	timed("save")

	m.logf("starting %s without internet access", strings.Join(names, ", "))
	var mu sync.Mutex // guards the copies' machines
	if err = inParallel(len(copies)*len(envs), func(i int) error {
		g, k := copies[i/len(envs)], i%len(envs)
		_, err := b.startCopy(ctx, c, points[k], boots[k], virtax.MachineSpec{
			Name: g.machineName(envs[k]), Env: g.machineLabel(envs[k]), KnownAs: envs[k], Network: g.Network,
		}, func(id string) error {
			mu.Lock()
			defer mu.Unlock()
			g.Machines[k].Instance = id
			return m.writeGroup(g)
		})
		if err != nil {
			return fmt.Errorf("copy %s of env %s: %w", g.Name, envs[k], err)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	timed("start")

	// What is started from a point keeps what it shares with it.
	clean, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	var perr error
	kerrs := make([]error, len(copies))
	_ = inParallel(2, func(i int) error {
		if i == 0 {
			perr = inParallel(len(points), func(i int) error { return c.RemovePoint(clean, points[i]) })
			return nil
		}
		list, err := c.Machines(ctx)
		return inParallel(len(copies), func(i int) error {
			nets, nerr := connNets(list, src, copies[i])
			if kerrs[i] = cmp.Or(err, nerr); kerrs[i] == nil {
				copies[i].Connections, kerrs[i] = m.keepConnections(ctx, c, copies[i], nets)
			}
			return nil
		})
	})
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	for i, kerr := range kerrs {
		if kerr == nil {
			continue
		}
		msg := fmt.Sprintf("connections that were open between the envs are dead in copy %s, so its programs must connect again: %v", copies[i].Name, kerr)
		res.Warnings = append(res.Warnings, msg)
		m.logf("warning: %s", msg)
	}
	if perr != nil {
		msg := fmt.Sprintf("the points %s are left behind and hold the envs' memory; group destroy of a copy removes them: %v", strings.Join(points, ", "), perr)
		res.Warnings = append(res.Warnings, msg)
		m.logf("warning: %s", msg)
	}
	for _, g := range copies {
		g.Ready = true
		if perr == nil {
			g.Points = nil
		}
		if err = m.writeGroup(g); err != nil {
			return nil, err
		}
	}
	timed("finish")
	res.Timings["total"] = m.Now().Sub(start).Milliseconds()
	return res, nil
}

// freezeTimeout is how long freeze waits for the pauses and captures together
// before it lets the envs run again. A pause of virtax can take some 9 s.
var freezeTimeout = 30 * time.Second

// freeze pauses all of envs, captures each and lets them run again: also when
// a step fails, and also when ctx is canceled. It returns a point per env, ""
// for one that was not captured, and sets res's TakenAt and PausedMs. It
// prints nothing while the envs stand still, vx's messages included: if
// nobody reads stderr any more, a write would end province there.
func (m *Manager) freeze(ctx context.Context, c *virtax.Client, envs []*Metadata, res *GroupForkResult) ([]string, error) {
	by := time.Now().Add(freezeTimeout)
	c = &virtax.Client{Runner: c.Runner, CreateBy: by}
	points := make([]string, len(envs))
	if err := ctx.Err(); err != nil {
		return points, err
	}
	began := m.Now()
	res.TakenAt = began.UTC()
	work, cancel := context.WithDeadline(context.WithoutCancel(ctx), by)
	defer cancel()
	err := inParallel(len(envs), func(i int) error {
		id := envs[i].Instance
		if err := c.PauseMachine(work, id); err != nil {
			// The cluster may still carry the pause out after the resume.
			return fmt.Errorf("pause env %s: %w (check `vx machine get %s`; if it is paused, run `vx machine resume %s`)", envs[i].Name, err, id, id)
		}
		return nil
	})
	if err == nil {
		err = inParallel(len(envs), func(i int) (err error) {
			points[i], err = c.StartCapture(work, envs[i].Instance, "province-group-"+envs[i].Name)
			return err
		})
	}
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("pausing and capturing took longer than %s: %w", freezeTimeout, err)
	}
	var mu sync.Mutex // guards PausedMs
	rerr := inParallel(len(envs), func(i int) error {
		if err := m.resume(ctx, c, envs[i]); err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		res.PausedMs[envs[i].Name] = m.Now().Sub(began).Milliseconds()
		return nil
	})
	return points, errors.Join(err, rerr, ctx.Err())
}

// resumeTries is how often resume tries.
const resumeTries = 3

// resume lets env md run again. Its machine may never have been paused, if
// that is what failed.
func (m *Manager) resume(ctx context.Context, c *virtax.Client, md *Metadata) error {
	ctx, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	var err error
	for try := range resumeTries {
		if try > 0 {
			_ = m.sleep(ctx, time.Second)
		}
		if err = c.ResumeMachine(ctx, md.Instance); err == nil {
			return nil
		}
		list, lerr := c.Machines(ctx)
		if lerr == nil && slices.ContainsFunc(list, func(v virtax.Machine) bool {
			return v.ID == md.Instance && v.Phase == virtax.PhaseRunning
		}) {
			return nil
		}
	}
	return fmt.Errorf("env %s may still be paused: run `vx machine resume %s`: %w", md.Name, md.Instance, err)
}

// GroupDestroy removes copies: their machines, disks and networks. It goes on
// past a copy that fails. The envs they were made from are not touched.
func (m *Manager) GroupDestroy(ctx context.Context, names []string) (*GroupDestroyResult, error) {
	res := &GroupDestroyResult{Destroyed: []string{}}
	if len(names) == 0 || repeated(names) != "" {
		return res, errs.Refusedf("group destroy needs the names of one or more different copies")
	}
	copies := make([]*GroupCopy, len(names))
	for i, name := range names {
		unlock, err := m.lockGroup(name)
		if err != nil {
			return res, err
		}
		defer unlock()
		if copies[i], err = m.GroupShow(name); err != nil {
			return res, err
		}
	}
	failed := make([]error, len(copies))
	_ = inParallel(len(copies), func(i int) error {
		b, c, err := m.groupBackend(ctx, copies[i])
		if err == nil {
			err = m.destroyGroup(ctx, b, c, copies[i])
		}
		failed[i] = err
		return nil
	})
	for i, g := range copies {
		if failed[i] != nil {
			failed[i] = fmt.Errorf("copy %s is not fully removed: %w", g.Name, failed[i])
			continue
		}
		m.logf("destroyed copy %s", g.Name)
		res.Destroyed = append(res.Destroyed, g.Name)
	}
	if err := errors.Join(failed...); err != nil {
		return res, &errs.Error{Kind: errs.Failed, Err: err}
	}
	return res, nil
}

// destroyGroup removes everything recorded for copy g, and its record last. It
// names what it finds of g that is not recorded, and then keeps the record.
func (m *Manager) destroyGroup(ctx context.Context, b virtaxBackend, c *virtax.Client, g *GroupCopy) error {
	err := inParallel(len(g.Machines), func(i int) error {
		if id := g.Machines[i].Instance; id != "" {
			return c.DeleteMachine(ctx, id)
		}
		return nil
	})
	for _, p := range g.Points {
		err = errors.Join(err, c.RemovePoint(ctx, p))
	}
	if !g.Ready {
		for _, gm := range g.Machines {
			err = errors.Join(err, b.checkLeftovers(ctx, c, &Metadata{Name: g.machineLabel(gm.Env)}))
		}
	}
	if err == nil && g.Network != "" {
		err = c.RemoveNetwork(ctx, g.Network)
	}
	if err != nil {
		return err
	}
	if err := os.Remove(m.groupFile(g.Name)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// groupMachine finds the machine of env in copy name.
func (m *Manager) groupMachine(name, env string) (*virtax.Client, string, error) {
	g, err := m.GroupShow(name)
	if err != nil {
		return nil, "", err
	}
	if !g.Ready {
		return nil, "", errs.Refusedf("copy %s was cut off while it was made: run `province group destroy %s --yes`", name, name)
	}
	i := slices.IndexFunc(g.Machines, func(gm GroupMachine) bool { return gm.Env == env })
	if i < 0 {
		var have []string
		for _, gm := range g.Machines {
			have = append(have, gm.Env)
		}
		return nil, "", errs.Refusedf("copy %s has no env %s: it has %s", name, env, strings.Join(have, ", "))
	}
	h, err := m.hostOf(&Metadata{Name: name, Host: g.Host, Backend: config.BackendVirtax})
	if err != nil {
		return nil, "", err
	}
	c, err := virtaxBackend{m: m, h: h}.client()
	return c, g.Machines[i].Instance, err
}

// GroupOpen gives every machine of copies full internet access. A copy holds
// the envs' identities, and two machines online with one Tailscale login break
// each other. So they are removed first, and nothing is opened until every
// machine has confirmed that they are gone. What fails is closed again.
func (m *Manager) GroupOpen(ctx context.Context, names []string) error {
	if n := repeated(names); n != "" {
		return errs.Refusedf("copy %s is named twice", n)
	}
	type machine struct {
		g *GroupCopy
		c *virtax.Client
		*GroupMachine
	}
	var all, twins []machine // twins still have the originals' identity
	for _, name := range names {
		unlock, err := m.lockGroup(name)
		if err != nil {
			return err
		}
		defer unlock()
		g, err := m.GroupShow(name)
		if err != nil {
			return err
		}
		for i := range g.Machines {
			gm := &g.Machines[i]
			c, _, err := m.groupMachine(name, gm.Env)
			if err != nil {
				return err
			}
			all = append(all, machine{g, c, gm})
			if !gm.Internet {
				twins = append(twins, machine{g, c, gm})
			}
		}
	}
	record := func(internet bool) error {
		for _, t := range twins {
			t.Internet = internet
		}
		var failed []error
		for _, t := range twins {
			failed = append(failed, m.writeGroup(t.g))
		}
		return errors.Join(failed...)
	}
	m.logf("removing the originals' logins from %s", strings.Join(names, ", "))
	if err := inParallel(len(twins), func(i int) error {
		t := twins[i]
		var out strings.Builder
		err := t.c.Exec(ctx, t.Instance, bytes.NewReader(bootstrap.IdentityScript()), &out, "bash", "-s")
		if err == nil && !bootstrap.IdentityReset(out.String()) {
			err = errors.New("the machine did not confirm it")
		}
		if err != nil {
			return fmt.Errorf("copy %s, env %s stays without internet access, because the original's identity could not be removed: %w", t.g.Name, t.Env, err)
		}
		return nil
	}); err != nil {
		return err
	}
	// Recorded first: a province that is killed here leaves a record that says
	// too much, not too little. Once more opens what is not open yet.
	err := record(true)
	if err == nil {
		err = inParallel(len(all), func(i int) error { return all[i].c.OpenEgress(ctx, all[i].Instance) })
	}
	if err == nil {
		m.logf("%s: full internet access", strings.Join(names, ", "))
		return nil
	}
	clean, cancel := virtax.CleanupContext(ctx)
	defer cancel()
	cerr := inParallel(len(twins), func(i int) error {
		t := twins[i]
		if err := t.c.CloseEgress(clean, t.Instance); err != nil {
			return fmt.Errorf("copy %s, env %s may have internet access now: %w", t.g.Name, t.Env, err)
		}
		return nil
	})
	if cerr == nil {
		cerr = record(false)
	}
	return errors.Join(err, cerr)
}

// GroupExec runs argv as root in env's machine of copy name. The error of a
// command that failed holds a *run.ExitError with its exit code.
func (m *Manager) GroupExec(ctx context.Context, name, env string, stdin io.Reader, stdout, stderr io.Writer, argv ...string) error {
	c, id, err := m.groupMachine(name, env)
	if err != nil {
		return err
	}
	return (&virtax.Client{Runner: c.Runner, Log: stderr}).Exec(ctx, id, stdin, stdout, argv...)
}

// GroupTunnel reaches port of env's machine in copy name at the local port
// listen, or at a free one if that is 0, until ctx is canceled.
func (m *Manager) GroupTunnel(ctx context.Context, name, env string, port, listen int, log io.Writer) error {
	c, id, err := m.groupMachine(name, env)
	if err != nil {
		return err
	}
	return (&virtax.Client{Runner: c.Runner, Log: log}).Tunnel(ctx, id, port, listen)
}

// GroupDoor lets env's machine in each copy of names reach services, and
// nothing else outside its copy, until ctx is canceled. The machines stay
// without network access: province itself connects to the services, from this
// computer, and puts keys into the calls to theirs. If one machine's door
// fails, all close.
// opened, if not nil, is called once all of them can be reached.
func (m *Manager) GroupDoor(ctx context.Context, names []string, env string, services []door.Service, keys door.Keys, opened func()) error {
	if n := repeated(names); n != "" {
		return errs.Refusedf("copy %s is named twice", n)
	}
	doors := make([]*door.Door, len(names))
	var shut atomic.Int64
	shut.Store(int64(len(names)))
	for i, name := range names {
		c, id, err := m.groupMachine(name, env)
		if err != nil {
			return err
		}
		g, err := m.GroupShow(name)
		if err != nil {
			return err
		}
		for _, s := range services {
			// The copy would leave its own machine for another, maybe the original.
			if slices.ContainsFunc(g.Machines, func(gm GroupMachine) bool { return gm.Env == strings.TrimSuffix(s.Name, ".") }) {
				return errs.Refusedf("copy %s has a machine %s of its own, which a door would hide: choose another name", name, s.Name)
			}
		}
		doors[i] = &door.Door{
			Services: services,
			Keys:     keys,
			Opened: func() {
				if shut.Add(-1) == 0 && opened != nil {
					opened()
				}
			},
			Exec: func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
				return (&virtax.Client{Runner: c.Runner}).Session(ctx, id, stdin, stdout, argv...)
			},
			Logf: func(format string, args ...any) {
				m.logf("%s %s: %s", name, env, fmt.Sprintf(format, args...))
			},
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	return inParallel(len(doors), func(i int) error {
		if err := doors[i].Run(ctx); err != nil {
			cancel()
			return fmt.Errorf("copy %s, env %s: %w", names[i], env, err)
		}
		return nil
	})
}

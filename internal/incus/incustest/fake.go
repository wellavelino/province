// Package incustest provides a recording fake incus.Client.
package incustest

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"

	"github.com/wellavelino/province/internal/incus"
)

// Fake records each call as "<Name> <Method> <args>" in Calls and, when
// set, in Journal. Fail decides per call whether it errors.
type Fake struct {
	Name     string
	Journal  *Journal
	Fail     func(call string) error
	List     []incus.Instance
	Pools    []string
	Networks []string
	ExecOut  string
	// ExecOuts, keyed by the space-joined argv, overrides ExecOut per command.
	ExecOuts map[string]string
	// ServerInfo is what Server returns; NetworkInfo is what Network
	// returns, by name (a missing name is an error).
	ServerInfo  incus.Server
	NetworkInfo map[string]incus.Network
	// HostAddrs is what HostAddresses returns.
	HostAddrs []string
	// ImageList is what Images returns; Publish adds to it.
	ImageList []incus.Image
	// Created records each CreateInstance spec; CreatedACLs records each CreateACL spec.
	Created     []incus.InstanceSpec
	CreatedACLs []incus.ACLSpec

	mu        sync.Mutex
	calls     []string
	execStdin []string
}

func (f *Fake) record(parts ...string) error {
	call := strings.Join(append([]string{f.Name}, parts...), " ")
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	if f.Journal != nil {
		f.Journal.Add(call)
	}
	if f.Fail != nil {
		return f.Fail(call)
	}
	return nil
}

// Calls returns the recorded calls.
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// ExecStdins returns the stdin of each Exec call that had one.
func (f *Fake) ExecStdins() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.execStdin)
}

// Exec implements incus.Client.
func (f *Fake) Exec(_ context.Context, name string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	if stdin != nil {
		b, _ := io.ReadAll(stdin)
		f.mu.Lock()
		f.execStdin = append(f.execStdin, string(b))
		f.mu.Unlock()
	}
	if err := f.record(append([]string{"Exec", name}, argv...)...); err != nil {
		return err
	}
	if stdout != nil {
		out := f.ExecOut
		if o, ok := f.ExecOuts[strings.Join(argv, " ")]; ok {
			out = o
		}
		io.WriteString(stdout, out)
	}
	return nil
}

// Ping implements incus.Client; it is recorded as Exec of true.
func (f *Fake) Ping(_ context.Context, name string) error {
	return f.record("Exec", name, "true")
}

// ForceStop implements incus.Client.
func (f *Fake) ForceStop(_ context.Context, name string) error { return f.record("ForceStop", name) }

// Instances implements incus.Client.
func (f *Fake) Instances(context.Context) ([]incus.Instance, error) {
	if err := f.record("Instances"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.List), nil
}

// CreateInstance implements incus.Client.
func (f *Fake) CreateInstance(_ context.Context, spec incus.InstanceSpec) error {
	if err := f.record("CreateInstance", spec.Name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Created = append(f.Created, spec)
	typ := incus.TypeContainer
	if spec.VM {
		typ = incus.TypeVM
	}
	// Replace or append in List so subsequent Instances() sees the created guest.
	inst := incus.Instance{Name: spec.Name, Type: typ, Status: "running", Env: spec.Name}
	if i := slices.IndexFunc(f.List, func(x incus.Instance) bool { return x.Name == spec.Name }); i >= 0 {
		f.List[i] = inst
	} else {
		f.List = append(f.List, inst)
	}
	return nil
}

// CreateACL implements incus.Client.
func (f *Fake) CreateACL(_ context.Context, spec incus.ACLSpec) error {
	if err := f.record("CreateACL", spec.Name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.CreatedACLs = append(f.CreatedACLs, spec)
	return nil
}

// DeleteACL implements incus.Client.
func (f *Fake) DeleteACL(_ context.Context, name string) error {
	return f.record("DeleteACL", name)
}

// HasStoragePool implements incus.Client.
func (f *Fake) HasStoragePool(_ context.Context, pool string) (bool, error) {
	if err := f.record("HasStoragePool", pool); err != nil {
		return false, err
	}
	return slices.Contains(f.Pools, pool), nil
}

// HasNetwork implements incus.Client.
func (f *Fake) HasNetwork(_ context.Context, network string) (bool, error) {
	if err := f.record("HasNetwork", network); err != nil {
		return false, err
	}
	return slices.Contains(f.Networks, network), nil
}

// Server implements incus.Client.
func (f *Fake) Server(context.Context) (incus.Server, error) {
	if err := f.record("Server"); err != nil {
		return incus.Server{}, err
	}
	return f.ServerInfo, nil
}

// Network implements incus.Client.
func (f *Fake) HostAddresses(context.Context) ([]string, error) {
	if err := f.record("HostAddresses"); err != nil {
		return nil, err
	}
	return f.HostAddrs, nil
}

func (f *Fake) Network(_ context.Context, name string) (incus.Network, error) {
	if err := f.record("Network", name); err != nil {
		return incus.Network{}, err
	}
	n, ok := f.NetworkInfo[name]
	if !ok {
		return incus.Network{}, fmt.Errorf("network %s: not found", name)
	}
	return n, nil
}

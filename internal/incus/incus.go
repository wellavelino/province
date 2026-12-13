// Package incus talks to an Incus server through the local incus CLI and a
// remote the operator set up once with `incus remote add`. The remote holds
// the client certificate, so no secret passes through province.
package incus

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"strconv"
	"strings"

	"github.com/wellavelino/province/internal/run"
)

// EnvKey is the instance config key province sets to the env's name.
const EnvKey = "user.province.env"

// Instance types as the server reports them.
const (
	TypeContainer = "container"
	TypeVM        = "virtual-machine"
)

// Instance is one instance as the server reports it.
type Instance struct {
	Name   string
	Type   string // TypeContainer | TypeVM
	Status string // lowercase: running, stopped, frozen, error, ...
	Env    string // config user.province.env: the env that created it, if any
}

// Client is what province asks of one Incus host.
type Client interface {
	// Exec runs argv in instance name as root (incus exec).
	Exec(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, argv ...string) error
	// Ping runs true in instance name, quietly: the agent probe of a VM
	// that is still booting, whose stderr goes only into the error.
	Ping(ctx context.Context, name string) error
	// Instances lists the instances of the host's project.
	Instances(ctx context.Context) ([]Instance, error)
	// CreateInstance creates and starts an instance described by spec.
	CreateInstance(ctx context.Context, spec InstanceSpec) error
	// DeleteInstance deletes instance name, running or not.
	DeleteInstance(ctx context.Context, name string) error
	// CreateACL creates or updates a network ACL described by spec.
	CreateACL(ctx context.Context, spec ACLSpec) error
	// DeleteACL deletes network ACL name (ignoring not found).
	DeleteACL(ctx context.Context, name string) error
	// ForceStop stops instance name at once (incus stop --force).
	ForceStop(ctx context.Context, name string) error
	// HasStoragePool reports whether the server has pool.
	HasStoragePool(ctx context.Context, pool string) (bool, error)
	// HasNetwork reports whether the project sees network.
	HasNetwork(ctx context.Context, network string) (bool, error)
	// Server reports the server's API extensions and firewall driver.
	Server(ctx context.Context) (Server, error)
	// Network returns the network called name.
	Network(ctx context.Context, name string) (Network, error)
	// HostAddresses returns the server's own global, non-private IP
	// addresses, which an isolated env's network ACL blocks.
	HostAddresses(ctx context.Context) ([]string, error)
}

// Server is what an Incus server reports about itself.
type Server struct {
	Extensions []string
	Firewall   string // the firewall driver: nftables or xtables
	Version    string // server_version: 6.0.7 on the LTS, 6.22 or 7.7 on feature releases
	Driver     string // the instance drivers: "lxc | qemu", or "lxc" without QEMU
}

// UnmarshalJSON decodes a server from its /1.0 document.
func (s *Server) UnmarshalJSON(b []byte) error {
	var raw struct {
		Extensions  []string `json:"api_extensions"`
		Environment struct {
			Driver   string `json:"driver"`
			Firewall string `json:"firewall"`
			Version  string `json:"server_version"`
		} `json:"environment"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	*s = Server{Extensions: raw.Extensions, Firewall: raw.Environment.Firewall, Version: raw.Environment.Version, Driver: raw.Environment.Driver}
	return nil
}

// VMs reports whether the server can run virtual machines. Incus looks for
// QEMU (and /dev/kvm) only when its daemon starts, so a server where QEMU
// was installed later lists only lxc until incus is restarted.
func (s Server) VMs() bool {
	for _, d := range strings.Split(s.Driver, "|") {
		if strings.TrimSpace(d) == "qemu" {
			return true
		}
	}
	return false
}

// Network is one network as the server reports it.
type Network struct {
	Name    string
	Type    string // bridge, ovn, macvlan, physical, ...
	Managed bool
	Config  map[string]string
}

// ExtBridgeACLDevices is the API extension for network ACLs on the NICs of
// a bridge network (Incus 6.0.4 and 6.4 onward).
const ExtBridgeACLDevices = "network_bridge_acl_devices"

// NICACLsUseNetworkProject reports whether the server loads a bridged
// NIC's network ACLs from the network's project. Before Incus 6.0.6 (LTS)
// and 6.22 it used the instance's project, so an instance in a project
// without features.networks failed to start with "Network ACL not found"
// (lxc/incus#2918). Feature releases 6.1 to 6.21 lack the fix. An
// unparseable version counts as lacking it.
func (s Server) NICACLsUseNetworkProject() bool {
	parts := strings.Split(s.Version, ".")
	if len(parts) < 2 {
		return false
	}
	nums := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return false
		}
		nums[i] = n
	}
	switch {
	case nums[0] != 6:
		return nums[0] > 6
	case nums[1] == 0: // the 6.0 LTS
		return len(nums) > 2 && nums[2] >= 6
	default:
		return nums[1] >= 22
	}
}

// CLI implements Client with the incus binary.
type CLI struct {
	Runner  run.Runner
	Remote  string
	Project string // empty: the remote's default project
	Log     io.Writer
}

func (c *CLI) cmd(stdin io.Reader, stdout io.Writer, args ...string) run.Cmd {
	var global []string
	if c.Project != "" {
		global = append(global, "--project", c.Project)
	}
	return run.Cmd{Name: "incus", Args: append(global, args...), Stdin: stdin, Stdout: stdout, Stderr: c.Log}
}

// Exec implements Client. -T: stdin is a script, not a terminal.
func (c *CLI) Exec(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	args := append([]string{"exec", c.Remote + ":" + name, "-T", "--"}, argv...)
	if err := run.MarkGuest(c.Runner.Run(ctx, c.cmd(stdin, stdout, args...))); err != nil {
		return fmt.Errorf("incus exec in %s on remote %s: %w", name, c.Remote, err)
	}
	return nil
}

// Ping implements Client.
func (c *CLI) Ping(ctx context.Context, name string) error {
	cmd := c.cmd(nil, nil, "exec", c.Remote+":"+name, "-T", "--", "true")
	cmd.Stderr = nil
	if err := run.MarkGuest(c.Runner.Run(ctx, cmd)); err != nil {
		return fmt.Errorf("incus exec in %s on remote %s: %w", name, c.Remote, err)
	}
	return nil
}

// ForceStop implements Client.
func (c *CLI) ForceStop(ctx context.Context, name string) error {
	if err := c.Runner.Run(ctx, c.cmd(nil, nil, "stop", "--force", c.Remote+":"+name)); err != nil {
		return fmt.Errorf("incus stop --force %s on remote %s: %w", name, c.Remote, err)
	}
	return nil
}

// query GETs an API path on the remote and decodes the JSON answer.
func (c *CLI) query(ctx context.Context, path string, v any) error {
	q := url.Values{}
	q.Set("recursion", "1")
	if c.Project != "" {
		q.Set("project", c.Project)
	}
	var out bytes.Buffer
	cmd := run.Cmd{Name: "incus", Args: []string{"query", c.Remote + ":" + path + "?" + q.Encode()}, Stdout: &out, Stderr: c.Log}
	if err := c.Runner.Run(ctx, cmd); err != nil {
		return fmt.Errorf("incus query %s on remote %s: %w", path, c.Remote, err)
	}
	if err := json.Unmarshal(out.Bytes(), v); err != nil {
		return fmt.Errorf("incus query %s on remote %s: bad JSON: %w", path, c.Remote, err)
	}
	return nil
}

// Instances implements Client.
func (c *CLI) Instances(ctx context.Context) ([]Instance, error) {
	var raw []struct {
		Name   string            `json:"name"`
		Type   string            `json:"type"`
		Status string            `json:"status"`
		Config map[string]string `json:"config"`
	}
	if err := c.query(ctx, "/1.0/instances", &raw); err != nil {
		return nil, err
	}
	out := make([]Instance, 0, len(raw))
	for _, r := range raw {
		out = append(out, Instance{Name: r.Name, Type: r.Type, Status: strings.ToLower(r.Status), Env: r.Config[EnvKey]})
	}
	return out, nil
}

func (c *CLI) hasNamed(ctx context.Context, path, name string) (bool, error) {
	var raw []struct {
		Name string `json:"name"`
	}
	if err := c.query(ctx, path, &raw); err != nil {
		return false, err
	}
	for _, r := range raw {
		if r.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// HasStoragePool implements Client.
func (c *CLI) HasStoragePool(ctx context.Context, pool string) (bool, error) {
	return c.hasNamed(ctx, "/1.0/storage-pools", pool)
}

// HasNetwork implements Client.
func (c *CLI) HasNetwork(ctx context.Context, network string) (bool, error) {
	return c.hasNamed(ctx, "/1.0/networks", network)
}

// Server implements Client.
func (c *CLI) Server(ctx context.Context) (Server, error) {
	var s Server
	if err := c.query(ctx, "/1.0", &s); err != nil {
		return Server{}, err
	}
	return s, nil
}

// HostAddresses returns the Incus host's own global non-private IP addresses
// from /1.0/resources, so isolated env ACLs can block egress to the host's
// public IP(s) as well as RFC1918/LAN ranges.
func (c *CLI) HostAddresses(ctx context.Context) ([]string, error) {
	var raw resourcesDoc
	if err := c.query(ctx, "/1.0/resources", &raw); err != nil {
		return nil, err
	}
	return extractGlobalAddrs(raw), nil
}

func parseGlobalIP(s string) (string, error) {
	ip, err := netip.ParseAddr(strings.TrimSpace(s))
	if err != nil {
		return "", err
	}
	ip = ip.Unmap()
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return "", fmt.Errorf("not global")
	}
	return ip.String(), nil
}

// CreateInstance implements Client via `incus query` / `incus start`.
func (c *CLI) CreateInstance(ctx context.Context, spec InstanceSpec) error {
	src := InstanceSource{Type: "image", Alias: spec.Image}
	if strings.Contains(spec.Image, ":") {
		rem, alias, _ := strings.Cut(spec.Image, ":")
		if d, ok := defaultImageRemotes[rem]; ok {
			src = InstanceSource{Type: "image", Mode: "pull", Server: d.server, Protocol: d.protocol, Alias: alias}
		} else if rem == c.Remote {
			src = InstanceSource{Type: "image", Alias: alias}
		}
	}
	post, err := BuildInstancePost(spec, src)
	if err != nil {
		return err
	}
	b, err := json.Marshal(post)
	if err != nil {
		return err
	}
	path := "/1.0/instances"
	if c.Project != "" {
		path += "?project=" + url.QueryEscape(c.Project)
	}
	if err := c.Runner.Run(ctx, run.Cmd{
		Name:   "incus",
		Args:   []string{"query", "--wait", "-X", "POST", "-d", string(b), c.Remote + ":" + path},
		Stderr: c.Log,
	}); err != nil {
		return fmt.Errorf("incus create %s on remote %s: %w", spec.Name, c.Remote, err)
	}
	return c.run(ctx, "start", "start", c.Remote+":"+spec.Name)
}

// CreateACL implements Client via `incus query`.
func (c *CLI) CreateACL(ctx context.Context, spec ACLSpec) error {
	b, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	path := "/1.0/network-acls"
	if c.Project != "" {
		path += "?project=" + url.QueryEscape(c.Project)
	}
	if err := c.Runner.Run(ctx, run.Cmd{
		Name:   "incus",
		Args:   []string{"query", "-X", "POST", "-d", string(b), c.Remote + ":" + path},
		Stderr: c.Log,
	}); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "already exists") {
			putPath := "/1.0/network-acls/" + url.PathEscape(spec.Name)
			if c.Project != "" {
				putPath += "?project=" + url.QueryEscape(c.Project)
			}
			return c.Runner.Run(ctx, run.Cmd{
				Name:   "incus",
				Args:   []string{"query", "-X", "PUT", "-d", string(b), c.Remote + ":" + putPath},
				Stderr: c.Log,
			})
		}
		return fmt.Errorf("incus create ACL %s on remote %s: %w", spec.Name, c.Remote, err)
	}
	return nil
}

// DeleteACL implements Client via `incus query`.
func (c *CLI) DeleteACL(ctx context.Context, name string) error {
	path := "/1.0/network-acls/" + url.PathEscape(name)
	if c.Project != "" {
		path += "?project=" + url.QueryEscape(c.Project)
	}
	err := notFound(c.Runner.Run(ctx, run.Cmd{
		Name:   "incus",
		Args:   []string{"query", "-X", "DELETE", c.Remote + ":" + path},
		Stderr: c.Log,
	}))
	if err != nil && !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("incus delete ACL %s on remote %s: %w", name, c.Remote, err)
	}
	return nil
}

// Network implements Client.
func (c *CLI) Network(ctx context.Context, name string) (Network, error) {
	var raw struct {
		Name    string            `json:"name"`
		Type    string            `json:"type"`
		Managed bool              `json:"managed"`
		Config  map[string]string `json:"config"`
	}
	if err := c.query(ctx, "/1.0/networks/"+url.PathEscape(name), &raw); err != nil {
		return Network{}, err
	}
	return Network{Name: raw.Name, Type: raw.Type, Managed: raw.Managed, Config: raw.Config}, nil
}

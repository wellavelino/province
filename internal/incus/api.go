package incus

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/wellavelino/province/internal/run"
)

// Default image remotes built into Incus.
var defaultImageRemotes = map[string]struct{ server, protocol string }{
	"images":       {"https://images.linuxcontainers.org", "simplestreams"},
	"ubuntu":       {"https://cloud-images.ubuntu.com/releases", "simplestreams"},
	"ubuntu-daily": {"https://cloud-images.ubuntu.com/daily", "simplestreams"},
}

type incusConfig struct {
	Remotes map[string]incusRemote `yaml:"remotes"`
}

type incusRemote struct {
	Addr     string `yaml:"addr"`
	Protocol string `yaml:"protocol"`
}

// API implements Client and ImageStore over a persistent HTTP connection
// (Unix domain socket for "local", or mutual-TLS HTTPS for remote servers),
// avoiding per-call `incus` subprocess forks. Only guest command execution
// (`Exec`, and the final `Ping` confirmation once `/state` reports the VM
// agent is connected) delegates to the `incus` CLI.
type API struct {
	Remote  string
	Project string
	BaseURL string // "http://unix" for Unix socket, or "https://host:8443"
	HTTP    *http.Client
	CLI     *CLI // used for Exec and final Ping verification
	Remotes map[string]incusRemote
}

var (
	_ Client     = (*API)(nil)
	_ ImageStore = (*API)(nil)
)

// NewClient returns a persistent native API client when the local Incus
// socket or remote Incus client config is reachable, falling back to the
// CLI wrapper otherwise (for stubbed environments without a live daemon).
func NewClient(remote, project string, runner run.Runner, log io.Writer) Client {
	cli := &CLI{Runner: runner, Remote: remote, Project: project, Log: log}
	if api, err := DialAPI(remote, project, cli); err == nil {
		return api
	}
	return cli
}

// incusConfigDir returns the Incus CLI config directory (~/.config/incus
// or $INCUS_CONF).
func incusConfigDir() string {
	if d := os.Getenv("INCUS_CONF"); d != "" {
		return d
	}
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "incus")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".config", "incus")
	}
	return ""
}

func loadIncusConfig(dir string) incusConfig {
	var cfg incusConfig
	if dir == "" {
		return cfg
	}
	if b, err := os.ReadFile(filepath.Join(dir, "config.yml")); err == nil {
		_ = yaml.Unmarshal(b, &cfg)
	}
	return cfg
}

// DialAPI constructs a persistent API client for remote by reading the
// local Unix socket (for "local") or ~/.config/incus/config.yml + TLS certs.
func DialAPI(remote, project string, cli *CLI) (*API, error) {
	confDir := incusConfigDir()
	cfg := loadIncusConfig(confDir)

	if remote == "" || remote == "local" {
		sock := os.Getenv("INCUS_SOCKET")
		if sock == "" {
			sock = "/var/lib/incus/unix.socket"
		}
		if _, err := os.Stat(sock); err != nil {
			return nil, err
		}
		tr := &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
			MaxIdleConns:    16,
			IdleConnTimeout: 90 * time.Second,
		}
		return &API{
			Remote:  remote,
			Project: project,
			BaseURL: "http://unix",
			HTTP:    &http.Client{Transport: tr},
			CLI:     cli,
			Remotes: cfg.Remotes,
		}, nil
	}

	rem, ok := cfg.Remotes[remote]
	if !ok || rem.Addr == "" || !strings.HasPrefix(rem.Addr, "https://") {
		return nil, fmt.Errorf("incus remote %q not found in %s", remote, confDir)
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	certPath := filepath.Join(confDir, "client.crt")
	keyPath := filepath.Join(confDir, "client.key")
	if cert, err := tls.LoadX509KeyPair(certPath, keyPath); err == nil {
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	// Pin server certificate when incus saved one under servercerts/<remote>.crt.
	srvCertPath := filepath.Join(confDir, "servercerts", remote+".crt")
	if pemBytes, err := os.ReadFile(srvCertPath); err == nil {
		if block, _ := pem.Decode(pemBytes); block != nil {
			pinned := block.Bytes
			tlsCfg.InsecureSkipVerify = true
			tlsCfg.VerifyPeerCertificate = func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
				if len(rawCerts) == 0 || !bytes.Equal(rawCerts[0], pinned) {
					return fmt.Errorf("incus remote %s: server certificate does not match %s", remote, srvCertPath)
				}
				return nil
			}
		}
	}
	tr := &http.Transport{
		TLSClientConfig: tlsCfg,
		MaxIdleConns:    16,
		IdleConnTimeout: 90 * time.Second,
	}
	return &API{
		Remote:  remote,
		Project: project,
		BaseURL: strings.TrimRight(rem.Addr, "/"),
		HTTP:    &http.Client{Transport: tr},
		CLI:     cli,
		Remotes: cfg.Remotes,
	}, nil
}

type apiResponse struct {
	Type       string          `json:"type"`
	Status     string          `json:"status"`
	StatusCode int             `json:"status_code"`
	Operation  string          `json:"operation"`
	ErrorCode  int             `json:"error_code"`
	Error      string          `json:"error"`
	Metadata   json.RawMessage `json:"metadata"`
}

func (a *API) buildURL(path string, query url.Values) string {
	u := a.BaseURL + path
	if query == nil {
		query = url.Values{}
	}
	if a.Project != "" && query.Get("project") == "" {
		query.Set("project", a.Project)
	}
	if enc := query.Encode(); enc != "" {
		u += "?" + enc
	}
	return u
}

func (a *API) do(ctx context.Context, method, path string, query url.Values, body any, out any) (*apiResponse, error) {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.buildURL(path, query), r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("incus %s %s on remote %s: %w", method, path, a.Remote, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("incus %s %s on remote %s: read body: %w", method, path, a.Remote, err)
	}
	var env apiResponse
	if err := json.Unmarshal(raw, &env); err != nil {
		if resp.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("%w: incus %s %s: HTTP 404", ErrNotFound, method, path)
		}
		return nil, fmt.Errorf("incus %s %s on remote %s: HTTP %d: %s", method, path, a.Remote, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if env.Type == "error" || resp.StatusCode >= 400 {
		msg := env.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		if resp.StatusCode == http.StatusNotFound || env.ErrorCode == http.StatusNotFound {
			return &env, fmt.Errorf("%w: incus %s %s on remote %s: %s", ErrNotFound, method, path, a.Remote, msg)
		}
		return &env, fmt.Errorf("incus %s %s on remote %s: %s", method, path, a.Remote, msg)
	}
	if out != nil && len(env.Metadata) > 0 {
		if err := json.Unmarshal(env.Metadata, out); err != nil {
			return &env, fmt.Errorf("incus %s %s on remote %s: decode metadata: %w", method, path, a.Remote, err)
		}
	}
	return &env, nil
}

type operation struct {
	ID         string         `json:"id"`
	Status     string         `json:"status"`
	StatusCode int            `json:"status_code"`
	Err        string         `json:"err"`
	Metadata   map[string]any `json:"metadata"`
}

func (a *API) doAsync(ctx context.Context, method, path string, query url.Values, body any) (*operation, error) {
	env, err := a.do(ctx, method, path, query, body, nil)
	if err != nil {
		return nil, err
	}
	if env.Type != "async" || env.Operation == "" {
		return &operation{}, nil
	}
	opPath := env.Operation
	// Strip any query string from opPath before appending /wait.
	if i := strings.IndexByte(opPath, '?'); i >= 0 {
		opPath = opPath[:i]
	}
	var op operation
	if _, err := a.do(ctx, http.MethodGet, opPath+"/wait", nil, nil, &op); err != nil {
		return nil, err
	}
	if op.Err != "" || (op.StatusCode != 0 && op.StatusCode != 200) {
		msg := op.Err
		if msg == "" {
			msg = fmt.Sprintf("operation failed (status %d)", op.StatusCode)
		}
		return &op, fmt.Errorf("incus %s %s on remote %s: %s", method, path, a.Remote, msg)
	}
	return &op, nil
}

func (a *API) resolveImageSource(image string) InstanceSource {
	if !strings.Contains(image, ":") {
		return InstanceSource{Type: "image", Alias: image}
	}
	rem, alias, _ := strings.Cut(image, ":")
	if rem == a.Remote || (rem == "local" && (a.Remote == "" || a.Remote == "local")) {
		return InstanceSource{Type: "image", Alias: alias}
	}
	if r, ok := a.Remotes[rem]; ok && r.Addr != "" {
		proto := r.Protocol
		if proto == "" {
			proto = "incus"
		}
		return InstanceSource{Type: "image", Mode: "pull", Server: r.Addr, Protocol: proto, Alias: alias}
	}
	if d, ok := defaultImageRemotes[rem]; ok {
		return InstanceSource{Type: "image", Mode: "pull", Server: d.server, Protocol: d.protocol, Alias: alias}
	}
	return InstanceSource{Type: "image", Alias: image}
}

// Exec delegates guest command execution to the incus CLI.
func (a *API) Exec(ctx context.Context, name string, stdin io.Reader, stdout io.Writer, argv ...string) error {
	return a.CLI.Exec(ctx, name, stdin, stdout, argv...)
}

// Ping checks whether the instance's guest agent is responsive. It first
// polls GET /1.0/instances/<name>/state over the persistent API connection
// (sub-millisecond, zero subprocess forks) and only invokes `incus exec -- true`
// once the server reports processes > 0 (agent connected).
func (a *API) Ping(ctx context.Context, name string) error {
	st, err := a.instanceState(ctx, name)
	if err != nil {
		return err
	}
	if !strings.EqualFold(st.Status, "running") {
		return fmt.Errorf("instance %s on remote %s is %s", name, a.Remote, st.Status)
	}
	if st.Processes <= 0 {
		return fmt.Errorf("instance %s on remote %s: agent not ready (processes: %d)", name, a.Remote, st.Processes)
	}
	if a.CLI != nil {
		return a.CLI.Ping(ctx, name)
	}
	return nil
}

type instanceStateDoc struct {
	Status    string `json:"status"`
	Processes int64  `json:"processes"`
}

func (a *API) instanceState(ctx context.Context, name string) (instanceStateDoc, error) {
	var st instanceStateDoc
	_, err := a.do(ctx, http.MethodGet, "/1.0/instances/"+url.PathEscape(name)+"/state", nil, nil, &st)
	return st, err
}

// Instances implements Client.
func (a *API) Instances(ctx context.Context) ([]Instance, error) {
	var raw []struct {
		Name   string            `json:"name"`
		Type   string            `json:"type"`
		Status string            `json:"status"`
		Config map[string]string `json:"config"`
	}
	if _, err := a.do(ctx, http.MethodGet, "/1.0/instances", url.Values{"recursion": {"1"}}, nil, &raw); err != nil {
		return nil, err
	}
	out := make([]Instance, 0, len(raw))
	for _, r := range raw {
		out = append(out, Instance{Name: r.Name, Type: r.Type, Status: strings.ToLower(r.Status), Env: r.Config[EnvKey]})
	}
	return out, nil
}

// CreateInstance implements Client: creates the instance and starts it.
func (a *API) CreateInstance(ctx context.Context, spec InstanceSpec) error {
	post, err := BuildInstancePost(spec, a.resolveImageSource(spec.Image))
	if err != nil {
		return err
	}
	if _, err := a.doAsync(ctx, http.MethodPost, "/1.0/instances", nil, post); err != nil {
		return err
	}
	return a.setState(ctx, spec.Name, "start", false)
}

func (a *API) setState(ctx context.Context, name, action string, force bool) error {
	body := map[string]any{"action": action, "timeout": 30, "force": force}
	_, err := a.doAsync(ctx, http.MethodPut, "/1.0/instances/"+url.PathEscape(name)+"/state", nil, body)
	return err
}

// ForceStop implements Client.
func (a *API) ForceStop(ctx context.Context, name string) error {
	return a.setState(ctx, name, "stop", true)
}

// Stop implements ImageStore.
func (a *API) Stop(ctx context.Context, name string) error {
	return a.setState(ctx, name, "stop", false)
}

// DeleteInstance implements Client and ImageStore. Force-stops a running
// instance before deleting; returns nil if already gone.
func (a *API) DeleteInstance(ctx context.Context, name string) error {
	st, err := a.instanceState(ctx, name)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	if strings.EqualFold(st.Status, "running") {
		if err := a.ForceStop(ctx, name); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if _, err := a.doAsync(ctx, http.MethodDelete, "/1.0/instances/"+url.PathEscape(name), nil, nil); err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	return nil
}

// CreateACL implements Client (idempotent: updates if the ACL already exists).
func (a *API) CreateACL(ctx context.Context, spec ACLSpec) error {
	_, err := a.do(ctx, http.MethodPost, "/1.0/network-acls", nil, spec, nil)
	if err == nil {
		return nil
	}
	if strings.Contains(strings.ToLower(err.Error()), "already exists") {
		putBody := map[string]any{
			"description": spec.Description,
			"egress":      spec.Egress,
			"ingress":     spec.Ingress,
		}
		_, err = a.do(ctx, http.MethodPut, "/1.0/network-acls/"+url.PathEscape(spec.Name), nil, putBody, nil)
	}
	return err
}

// DeleteACL implements Client (idempotent: ignores not found).
func (a *API) DeleteACL(ctx context.Context, name string) error {
	_, err := a.do(ctx, http.MethodDelete, "/1.0/network-acls/"+url.PathEscape(name), nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	return err
}

func (a *API) hasNamed(ctx context.Context, path, name string) (bool, error) {
	var raw []struct {
		Name string `json:"name"`
	}
	if _, err := a.do(ctx, http.MethodGet, path, url.Values{"recursion": {"1"}}, nil, &raw); err != nil {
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
func (a *API) HasStoragePool(ctx context.Context, pool string) (bool, error) {
	return a.hasNamed(ctx, "/1.0/storage-pools", pool)
}

// HasNetwork implements Client.
func (a *API) HasNetwork(ctx context.Context, network string) (bool, error) {
	return a.hasNamed(ctx, "/1.0/networks", network)
}

// Server implements Client.
func (a *API) Server(ctx context.Context) (Server, error) {
	var s Server
	if _, err := a.do(ctx, http.MethodGet, "/1.0", nil, nil, &s); err != nil {
		return Server{}, err
	}
	return s, nil
}

// Network implements Client.
func (a *API) Network(ctx context.Context, name string) (Network, error) {
	var raw struct {
		Name    string            `json:"name"`
		Type    string            `json:"type"`
		Managed bool              `json:"managed"`
		Config  map[string]string `json:"config"`
	}
	if _, err := a.do(ctx, http.MethodGet, "/1.0/networks/"+url.PathEscape(name), nil, nil, &raw); err != nil {
		return Network{}, err
	}
	return Network{Name: raw.Name, Type: raw.Type, Managed: raw.Managed, Config: raw.Config}, nil
}

// HostAddresses returns the server's global non-private IPs from /1.0/resources.
func (a *API) HostAddresses(ctx context.Context) ([]string, error) {
	var raw resourcesDoc
	if _, err := a.do(ctx, http.MethodGet, "/1.0/resources", nil, nil, &raw); err != nil {
		return nil, err
	}
	return extractGlobalAddrs(raw), nil
}

// Images implements ImageStore.
func (a *API) Images(ctx context.Context) ([]Image, error) {
	var raw []rawImage
	if _, err := a.do(ctx, http.MethodGet, "/1.0/images", url.Values{"recursion": {"1"}}, nil, &raw); err != nil {
		return nil, err
	}
	return decodeImages(raw), nil
}

// LaunchBuilder implements ImageStore.
func (a *API) LaunchBuilder(ctx context.Context, o BuilderOpts) error {
	cpu := o.CPU
	if cpu <= 0 {
		cpu = 2
	}
	ram := o.RAMMiB
	if ram <= 0 {
		ram = 2048
	}
	cfg := map[string]string{
		"limits.cpu":    strconv.Itoa(cpu),
		"limits.memory": strconv.Itoa(ram) + "MiB",
	}
	devices := map[string]map[string]string{}
	if o.Pool != "" || o.DiskGiB > 0 {
		root := map[string]string{"type": "disk", "path": "/"}
		if o.Pool != "" {
			root["pool"] = o.Pool
		}
		if o.DiskGiB > 0 {
			root["size"] = strconv.Itoa(o.DiskGiB) + "GiB"
		}
		devices["root"] = root
	}
	if o.Network != "" {
		devices["eth0"] = map[string]string{"type": "nic", "name": "eth0", "network": o.Network}
	}
	typ := TypeContainer
	if o.VM {
		typ = TypeVM
	}
	post := InstancePost{
		Name:    o.Name,
		Type:    typ,
		Config:  cfg,
		Devices: devices,
		Source:  a.resolveImageSource(o.Image),
	}
	if _, err := a.doAsync(ctx, http.MethodPost, "/1.0/instances", nil, post); err != nil {
		return err
	}
	return a.setState(ctx, o.Name, "start", false)
}

// Publish implements ImageStore over the native API.
func (a *API) Publish(ctx context.Context, name, alias string, reuse bool) error {
	body := map[string]any{
		"compression_algorithm": "none",
		"source": map[string]string{
			"type": "instance",
			"name": name,
		},
	}
	op, err := a.doAsync(ctx, http.MethodPost, "/1.0/images", nil, body)
	if err != nil {
		return err
	}
	fp, _ := op.Metadata["fingerprint"].(string)
	if fp == "" {
		return fmt.Errorf("incus publish %s on remote %s: operation returned no image fingerprint", name, a.Remote)
	}
	if reuse {
		_, err := a.do(ctx, http.MethodPut, "/1.0/images/aliases/"+url.PathEscape(alias), nil, map[string]string{"target": fp}, nil)
		if err == nil {
			return nil
		}
		if !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	_, err = a.do(ctx, http.MethodPost, "/1.0/images/aliases", nil, map[string]string{"name": alias, "target": fp}, nil)
	return err
}

// DeleteImage implements ImageStore.
func (a *API) DeleteImage(ctx context.Context, fingerprint string) error {
	_, err := a.doAsync(ctx, http.MethodDelete, "/1.0/images/"+url.PathEscape(fingerprint), nil, nil)
	return err
}

// DeleteAlias implements ImageStore.
func (a *API) DeleteAlias(ctx context.Context, alias string) error {
	_, err := a.do(ctx, http.MethodDelete, "/1.0/images/aliases/"+url.PathEscape(alias), nil, nil, nil)
	return err
}

type resourcesDoc struct {
	Network struct {
		Cards []struct {
			Ports []struct {
				Addresses []struct {
					Address string `json:"address"`
					Scope   string `json:"scope"`
				} `json:"addresses"`
			} `json:"ports"`
		} `json:"cards"`
	} `json:"network"`
}

func extractGlobalAddrs(raw resourcesDoc) []string {
	var out []string
	for _, card := range raw.Network.Cards {
		for _, port := range card.Ports {
			for _, a := range port.Addresses {
				if a.Scope != "" && a.Scope != "global" {
					continue
				}
				ip, err := parseGlobalIP(a.Address)
				if err != nil {
					continue
				}
				if !slices.Contains(out, ip) {
					out = append(out, ip)
				}
			}
		}
	}
	slices.Sort(out)
	return out
}

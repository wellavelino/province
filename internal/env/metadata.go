// Package env implements the environment lifecycle: create, list, show and
// destroy. Each environment is one directory under state_dir holding province.json.
package env

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/secrets"
	"github.com/wellavelino/province/internal/virtax"
)

// Status of an environment, as recorded in province.json.
type Status string

const (
	StatusPlanned         Status = "planned"
	StatusApplied         Status = "applied"
	StatusBootstrapped    Status = "bootstrapped"
	StatusBootstrapFailed Status = "bootstrap_failed"
)

// MetadataFile is the per-environment record in each env directory.
const MetadataFile = "province.json"

// Guest kinds, as recorded in Metadata.Kind.
const (
	KindLXC = "lxc" // a system container (also when empty, as in old records)
	KindVM  = "vm"  // a virtual machine (Incus only)
)

// Metadata is what province knows about an environment.
type Metadata struct {
	Name string `json:"name"`
	Kind string `json:"kind"` // lxc or vm; see KindLXC, KindVM
	// Backend of the env's host (incus or virtax).
	Backend     string `json:"backend,omitempty"`
	Host        string `json:"host"`
	Instance    string `json:"instance,omitempty"` // Incus guest name or virtax machine id, once created
	Status      Status `json:"status"`
	CPU         int    `json:"cpu"`
	RAM         int    `json:"ram"`
	Disk        int    `json:"disk"`
	Docker      bool   `json:"docker"`
	Tun         string `json:"tun"`
	TailscaleIP string `json:"tailscale_ip,omitempty"`
	// TailscaleDNS is the MagicDNS name Tailscale assigned to the guest
	// (e.g. "demo-1.tailnet.ts.net"), validated against the env's name.
	TailscaleDNS string `json:"tailscale_dns,omitempty"`
	// TailscaleDeviceID is the env's node in the Tailscale API, looked up
	// from the operator side after bootstrap; destroy deletes it by ID.
	TailscaleDeviceID string `json:"tailscale_device_id,omitempty"`
	// ExposePort is published to the internet through Tailscale Funnel
	// (https://<PublicURL> → localhost:<ExposePort> in the guest).
	ExposePort int    `json:"expose_port,omitempty"`
	PublicURL  string `json:"public_url,omitempty"`
	// Recipe is the recipe last chosen for the env ("none" for none).
	Recipe string `json:"recipe,omitempty"`
	// Isolated: the env cannot reach the LAN (its host had isolated: true
	// when the env was created).
	Isolated bool `json:"isolated,omitempty"`
	// Untrusted: the env's host had untrusted: true when it was created;
	// it is never published.
	Untrusted bool `json:"untrusted,omitempty"`
	// Tag is the tailnet tag the env joins with (its host's tag, else
	// tailscale.tag), set while planned and kept once applied. Empty in
	// records from before per-host tags: the site's tag.
	Tag string `json:"tailscale_tag,omitempty"`
	// Image is the auto-baked image (bake: auto) the env's guest is
	// created from, instead of its host's image:; set while planned and
	// kept once applied, so a later re-apply never replaces the guest.
	Image string `json:"image,omitempty"`
	// FreePageReporting: the env's host had free_page_reporting: true
	// while the env was planned; kept once applied, so turning the host
	// setting on or off never changes a running VM's QEMU config.
	FreePageReporting bool `json:"free_page_reporting,omitempty"`
	// Snapshot is the state env rollback returns to (virtax only).
	Snapshot *Snapshot `json:"snapshot,omitempty"`
	// Extra lists machines that a rollback started or replaced and has not
	// deleted yet. Each is off or has no internet access, and holds the same
	// Tailscale login as Instance. The next env rollback or env destroy
	// deletes them.
	Extra []string `json:"extra,omitempty"`
	// TTL (a Go duration) is how long the env lives once it is ready
	// (bootstrapped); ExpiresAt is when `env gc --yes` may destroy it.
	TTL       string    `json:"ttl,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// Protected: env destroy and env gc refuse until `env protect --off`.
	Protected bool      `json:"protected,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// clockSet: this create run set ExpiresAt (lifetime), so it restarts
	// the clock when the env is ready. Not recorded.
	clockSet bool
}

// Tailnet finds and removes devices in the tailnet (Tailscale API). Only
// devices carrying the given tag are matched.
type Tailnet interface {
	// FindDevice returns the ID of the one device named hostname, tagged
	// tag, that holds address ip, or "" when there is none.
	FindDevice(ctx context.Context, hostname, ip, tag string) (id string, err error)
	// DeleteDevice deletes the device with id.
	DeleteDevice(ctx context.Context, id string) error
	// DeleteDeviceByHostname deletes the one device named hostname, tagged
	// tag, only if it holds address ip.
	DeleteDeviceByHostname(ctx context.Context, hostname, ip, tag string) (deleted bool, err error)
}

// tagOf is env md's tailnet tag: the one recorded, else (records from
// before per-host tags) the site's.
func (m *Manager) tagOf(md *Metadata) string {
	if md.Tag != "" {
		return md.Tag
	}
	return m.Cfg.Tailscale.Tag
}

// untrusted reports whether env md is untrusted: recorded so, or on a
// host that is untrusted now.
func (m *Manager) untrusted(md *Metadata) bool {
	if md.Untrusted {
		return true
	}
	h, err := m.Cfg.HostByName(md.Host)
	return err == nil && h.Untrusted
}

// sshHint is how to reach env name once it is on the tailnet.
func (m *Manager) sshHint(name string) string { return "ssh " + m.Cfg.User + "@" + name }

// sshHintFor returns the ssh hint for md, preferring the short label of the
// MagicDNS name Tailscale assigned (which may carry a -1 suffix on collision).
func (m *Manager) sshHintFor(md *Metadata) string {
	host := md.Name
	if md.TailscaleDNS != "" && ownTSNetName(md.TailscaleDNS, md.Name) == nil {
		if label, _, _ := strings.Cut(md.TailscaleDNS, "."); label != "" {
			host = label
		}
	}
	return m.sshHint(host)
}

// sleep is m.Sleep, or a real sleep that returns early with ctx's error.
func (m *Manager) sleep(ctx context.Context, d time.Duration) error {
	if m.Sleep == nil {
		return sleepCtx(ctx, d)
	}
	return m.Sleep(ctx, d)
}

// Manager runs environment operations against one site.
type Manager struct {
	Cfg     *config.Config
	Secrets secrets.Secrets
	// Incus returns the client of an Incus host.
	Incus func(config.Host) incus.Client
	// Virtax returns the client of a virtax host.
	Virtax  func(config.Host) *virtax.Client
	Tailnet Tailnet // nil when TS_API_KEY is not set
	// AgentTimeout bounds how long create waits for a new VM's guest agent
	// to answer before bootstrapping it (default DefaultAgentTimeout).
	AgentTimeout time.Duration
	// Sleep pauses between tries while waiting; nil sleeps for real,
	// returning early with ctx's error.
	Sleep func(ctx context.Context, d time.Duration) error
	// GCConcurrency bounds concurrent destroys in GC (default 4).
	GCConcurrency int
	Now           func() time.Time
	Log           io.Writer // progress and warnings (stderr)
	logMu         sync.Mutex
}

// backend returns the env's backend (incus when empty). readMetadata
// refuses Proxmox records, so an empty backend is never one.
func (md *Metadata) backend() string {
	if md.Backend == "" {
		return config.BackendIncus
	}
	return md.Backend
}

// kind returns the env's guest kind, lxc for records without one.
func (md *Metadata) kind() string {
	if md.Kind == "" {
		return KindLXC
	}
	return md.Kind
}

// vm reports whether the env's guest is a virtual machine.
func (md *Metadata) vm() bool { return md.kind() == KindVM }

// guestNoun is "container" or "VM", for messages.
func (md *Metadata) guestNoun() string {
	if md.vm() {
		return "VM"
	}
	return "container"
}

// created reports whether the env's guest was created.
func (md *Metadata) created() bool { return md.Instance != "" }

// GuestRef names a guest without its host, for messages: "instance api".
func GuestRef(instance string) string {
	return "instance " + instance
}

// guestLabel is GuestRef for env md, also before an Incus guest exists.
func (md *Metadata) guestLabel() string {
	return GuestRef(md.Name)
}

// guestRef names the env's guest for messages: "instance api on remote box".
func (md *Metadata) guestRef(h config.Host) string {
	if h.IsVirtax() {
		return fmt.Sprintf("machine %s on %s", md.Instance, h.Name)
	}
	return fmt.Sprintf("instance %s on remote %s", md.Name, h.Remote)
}

func (m *Manager) dir(name string) string { return filepath.Join(m.Cfg.StateDir, name) }

func (m *Manager) logf(format string, a ...any) {
	if m.Log != nil {
		m.logMu.Lock()
		fmt.Fprintf(m.Log, "province: "+format+"\n", a...)
		m.logMu.Unlock()
	}
}

func readMetadata(dir string) (*Metadata, error) {
	b, err := os.ReadFile(filepath.Join(dir, MetadataFile))
	if err != nil {
		return nil, err
	}
	var md Metadata
	if err := json.Unmarshal(b, &md); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(dir, MetadataFile), err)
	}
	if err := refuseLegacyProxmox(b, &md, dir); err != nil {
		return nil, err
	}
	return &md, nil
}

// refuseLegacyProxmox refuses a record written for a Proxmox guest by a
// province from before the Proxmox backend moved to proxmox-transport:
// backend proxmox, a vmid, or a Proxmox node (records from before backends
// existed have no backend but always a node). Reading one as an Incus env
// would show a running guest as never created, and destroy or gc would
// then delete its state without touching the guest.
func refuseLegacyProxmox(raw []byte, md *Metadata, dir string) error {
	var legacy struct {
		VMID int    `json:"vmid"`
		Node string `json:"node"`
	}
	_ = json.Unmarshal(raw, &legacy)
	if md.Backend != "proxmox" && legacy.VMID == 0 && legacy.Node == "" {
		return nil
	}
	return errs.Refusedf("%s records a Proxmox guest (vmid %d on node %q) from before Proxmox support moved to proxmox-transport; province only manages Incus envs. Destroy it with province v0.1.x or by hand on the Proxmox host, then remove %s",
		filepath.Join(dir, MetadataFile), legacy.VMID, legacy.Node, dir)
}

// writeMetadata replaces province.json atomically.
func (m *Manager) writeMetadata(dir string, md *Metadata) error {
	md.UpdatedAt = m.Now().UTC()
	b, err := json.MarshalIndent(md, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, MetadataFile), append(b, '\n'))
}

func writeFileAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func mkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }

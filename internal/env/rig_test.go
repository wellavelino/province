package env

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
	"github.com/wellavelino/province/internal/secrets"
	"github.com/wellavelino/province/internal/tofu"
	"github.com/wellavelino/province/internal/tofu/tofutest"
)

const (
	authKey = "tskey-auth-test"
	pubKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEIDxYdJCsyOUBHTlVcY2pxeH+GjZSboqmwt77FzNPa dev@laptop"
)

var fixedNow = time.Date(2026, 11, 8, 10, 15, 0, 0, time.UTC)

type rig struct {
	m         *Manager
	tofu      *tofutest.Fake
	mu        sync.Mutex
	tofuHosts []string // host each Tofu() call was made for
	incus     map[string]*incustest.Fake
	j         *incustest.Journal
	log       *bytes.Buffer
}

func newRig(t *testing.T) *rig {
	t.Helper()
	tmp := t.TempDir()
	keyFile := filepath.Join(tmp, "id.pub")
	if err := os.WriteFile(keyFile, []byte(pubKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		StateDir:      filepath.Join(tmp, "state"),
		User:          "dev",
		SSHPublicKeys: []string{keyFile},
		GuestLocales:  []string{"en_US.UTF-8"},
		Tailscale:     config.Tailscale{Tag: "tag:dev", Tun: config.TunUserspace},
		Defaults:      config.Defaults{Host: "box1", CPU: 2, RAM: 2048, Disk: 16},
		Hosts: []config.Host{
			{Name: "box1", Backend: config.BackendIncus, Remote: "box1", Image: config.DefaultIncusImage, StoragePool: "default"},
			{Name: "box2", Backend: config.BackendIncus, Remote: "box2", Image: config.DefaultIncusImage, StoragePool: "default"},
		},
	}
	j := &incustest.Journal{}
	r := &rig{
		tofu:  &tofutest.Fake{PlanText: "Plan: 1 to add", Changes: true, Outputs: map[string]json.RawMessage{"name": json.RawMessage(`"demo"`)}},
		incus: map[string]*incustest.Fake{},
		j:     j,
		log:   &bytes.Buffer{},
	}
	r.tofu.OnCall = func(c string) { j.Add("tofu " + c) }
	for _, h := range cfg.Hosts {
		r.incus[h.Name] = &incustest.Fake{
			Name:       h.Name,
			Journal:    j,
			Pools:      []string{"default"},
			Networks:   []string{"incusbr0"},
			ExecOut:    "apt noise\nPROVINCE_TS_IP=100.64.0.7\n",
			ExecOuts:   map[string]string{"nproc": "2\n"},
			ServerInfo: incus.Server{Driver: "lxc | qemu"},
		}
	}
	r.m = &Manager{
		Cfg:     cfg,
		Secrets: secrets.Secrets{AuthKey: authKey, Tailnet: "-"},
		Tofu: func(h config.Host) (tofu.Tofu, error) {
			r.mu.Lock()
			r.tofuHosts = append(r.tofuHosts, h.Name)
			r.mu.Unlock()
			return r.tofu, nil
		},
		Incus: func(h config.Host) incus.Client { return r.incus[h.Name] },
		Now:   func() time.Time { return fixedNow },
		Log:   r.log,
	}
	return r
}

func (r *rig) dir(name string) string { return filepath.Join(r.m.Cfg.StateDir, name) }

func (r *rig) metadata(t *testing.T, name string) *Metadata {
	t.Helper()
	md, err := readMetadata(r.dir(name))
	if err != nil {
		t.Fatal(err)
	}
	return md
}

// mutations counts mutating journal entries (tofu, exec, force-stop,
// tailnet deletes, image bake mutations), excluding read-only queries.
func (r *rig) mutations() int {
	n := 0
	for _, e := range r.j.Entries() {
		fields := strings.Fields(e)
		if len(fields) >= 2 {
			switch fields[1] {
			case "Instances", "HasStoragePool", "HasNetwork", "Server", "Network", "Images":
				continue
			}
			if fields[0] == "tailnet" && fields[1] == "find" {
				continue
			}
		}
		n++
	}
	return n
}

func (r *rig) apiCalls() int {
	n := 0
	for _, c := range r.incus {
		n += len(c.Calls())
	}
	return n
}

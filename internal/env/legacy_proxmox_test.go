package env

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
)

// writeRaw writes a province.json exactly as an older province left it.
func writeRaw(t *testing.T, r *rig, name, body string) {
	t.Helper()
	if err := mkdirAll(r.dir(name)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir(name), MetadataFile), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Records of Proxmox guests written before the Proxmox backend moved to
// proxmox-transport: from before backends existed (no backend, a node),
// with backend proxmox, and planned (no vmid yet).
var legacyProxmoxRecords = map[string]string{
	"pre-backends": `{"name":"old","kind":"lxc","host":"pve1","node":"pve1","vmid":105,"status":"bootstrapped","expires_at":"2000-01-01T00:00:00Z","ttl":"1h"}`,
	"proxmox":      `{"name":"old","kind":"lxc","backend":"proxmox","host":"pve1","node":"pve1","vmid":105,"status":"bootstrapped"}`,
	"planned":      `{"name":"old","kind":"lxc","host":"pve1","node":"pve1","status":"planned"}`,
}

func TestLegacyProxmoxRecordIsRefusedNotDeleted(t *testing.T) {
	for label, body := range legacyProxmoxRecords {
		t.Run(label, func(t *testing.T) {
			r := newRig(t)
			withIncus(t, r)
			writeRaw(t, r, "old", body)

			if _, err := r.m.Destroy(ctx, "old"); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "proxmox-transport") {
				t.Fatalf("destroy: %v", err)
			}
			if _, err := r.m.Show(ctx, "old"); errs.KindOf(err) != errs.Refused {
				t.Fatalf("show: %v", err)
			}
			if _, err := r.m.Create(ctx, CreateOpts{Name: "old"}); err == nil {
				t.Fatal("create over a legacy Proxmox record accepted")
			}
			views, err := r.m.List(ctx)
			if err != nil || len(views) != 1 || views[0].LiveStatus != LiveUnknown || !strings.Contains(views[0].Error, "proxmox-transport") {
				t.Fatalf("list: %+v, %v", views, err)
			}
			if _, err := r.m.GC(ctx, true); err == nil {
				t.Fatal("gc ignored a legacy Proxmox record")
			}
			if !exists(r, "old") {
				t.Fatal("legacy record's state dir was removed")
			}
			if r.mutations() != 0 {
				t.Fatalf("calls: %v", r.j.Entries())
			}
		})
	}
}

// Incus records from any province version, with or without the backend
// field, still load.
func TestIncusRecordsStillLoad(t *testing.T) {
	for _, body := range []string{
		`{"name":"api","kind":"lxc","backend":"incus","host":"box","node":"","instance":"api","status":"bootstrapped"}`,
		`{"name":"api","kind":"lxc","backend":"incus","host":"box","status":"planned"}`,
	} {
		r := newRig(t)
		withIncus(t, r)
		writeRaw(t, r, "api", body)
		if _, err := r.m.load("api"); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
}

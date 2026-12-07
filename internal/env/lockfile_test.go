package env

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/wellavelino/province/internal/tfgen"
)

// A new env's directory gets the provider lock file before tofu init, so
// init takes the provider from the plugin cache without the registry and
// checks it against the pinned hashes.
func TestCreateWritesTheProviderLockFile(t *testing.T) {
	r := newRig(t)
	withIncus(t, r)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box"}); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]byte{"demo": tfgen.ProxmoxLock(), "api": tfgen.IncusLock()} {
		got, err := os.ReadFile(filepath.Join(r.dir(name), tfgen.LockFile))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: lock file is not its provider's", name)
		}
	}
}

// tofu init may add hashes to an env's lock file (another platform's):
// a re-plan keeps it.
func TestCreateKeepsAnExistingLockFile(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(r.dir("demo"), tfgen.LockFile)
	if err := os.WriteFile(path, []byte("# tofu's own\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "# tofu's own\n" {
		t.Fatalf("lock file replaced: %q", got)
	}
}

package cli

import (
	"os"
	"testing"
)

// TestDefaultDepsRemovesPerHostAuthKeys: every TS_AUTHKEY_<SUFFIX> leaves
// the process environment at start, whether the config names it or not,
// and still reads back through Getenv.
func TestDefaultDepsRemovesPerHostAuthKeys(t *testing.T) {
	t.Setenv("TS_AUTHKEY_EXAMPLE_7", "tskey-auth-example")
	t.Setenv("TS_AUTHKEYS_NOT_ONE", "kept")
	d := DefaultDeps()
	if _, ok := os.LookupEnv("TS_AUTHKEY_EXAMPLE_7"); ok {
		t.Fatal("TS_AUTHKEY_EXAMPLE_7 still in the environment")
	}
	if d.Getenv("TS_AUTHKEY_EXAMPLE_7") != "tskey-auth-example" {
		t.Fatal("removed key does not read back")
	}
	if os.Getenv("TS_AUTHKEYS_NOT_ONE") != "kept" {
		t.Fatal("an unrelated variable was removed")
	}
}

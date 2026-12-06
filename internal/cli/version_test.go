package cli

import (
	"runtime/debug"
	"strings"
	"testing"
)

func TestVersionFromBuildInfo(t *testing.T) {
	vcs := func(rev, modified string) []debug.BuildSetting {
		return []debug.BuildSetting{{Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: modified}}
	}
	for name, c := range map[string]struct {
		bi   *debug.BuildInfo
		want string
	}{
		"no build info":   {nil, "devel"},
		"tagged module":   {&debug.BuildInfo{Main: debug.Module{Version: "v0.3.0"}}, "v0.3.0"},
		"pseudo-version":  {&debug.BuildInfo{Main: debug.Module{Version: "v0.0.0-20261206101500-0123456789ab"}}, "v0.0.0-20261206101500-0123456789ab"},
		"devel, no vcs":   {&debug.BuildInfo{Main: debug.Module{Version: "(devel)"}}, "devel"},
		"devel with vcs":  {&debug.BuildInfo{Main: debug.Module{Version: "(devel)"}, Settings: vcs("0123456789abcdef0123", "false")}, "devel 0123456789ab"},
		"devel, modified": {&debug.BuildInfo{Main: debug.Module{Version: ""}, Settings: vcs("0123456789abcdef0123", "true")}, "devel 0123456789ab (modified)"},
	} {
		if got := versionFrom(c.bi); got != c.want {
			t.Errorf("%s: version = %q, want %q", name, got, c.want)
		}
	}
}

func TestVersionFlag(t *testing.T) {
	o := runCLI(t, Deps{Getenv: noEnv}, "--version")
	if o.code != 0 || !strings.HasPrefix(o.stdout, "province version ") {
		t.Fatalf("--version: %d %q %q", o.code, o.stdout, o.stderr)
	}
}

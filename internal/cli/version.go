package cli

import "runtime/debug"

// version is province's version, from the build info Go embeds.
func version() string {
	bi, _ := debug.ReadBuildInfo() // nil when the binary has none
	return versionFrom(bi)
}

// versionFrom is the main module's version (a tag or pseudo-version, as
// `go install …@version` sets it), else "devel" with the VCS revision
// when the build recorded one.
func versionFrom(bi *debug.BuildInfo) string {
	if bi == nil {
		return "devel"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	var rev, modified string
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			modified = s.Value
		}
	}
	if rev == "" {
		return "devel"
	}
	v := "devel " + rev[:min(len(rev), 12)]
	if modified == "true" {
		v += " (modified)"
	}
	return v
}

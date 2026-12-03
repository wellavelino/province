//go:build !(linux || darwin || freebsd || netbsd || openbsd || dragonfly)

package env

import "os"

// tryLock is a no-op where flock is not available: commands on one env
// are not serialized there.
func tryLock(*os.File) (bool, error) { return true, nil }

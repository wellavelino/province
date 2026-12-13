package tfgen

import _ "embed"

// The dependency lock file of the generated config, written by
// `tofu providers lock -platform=linux_amd64 -platform=linux_arm64
// -platform=darwin_amd64 -platform=darwin_arm64` for the pinned version.
// Written next to a new env's main.tf.json, it lets `tofu init` take the
// provider from TF_PLUGIN_CACHE_DIR without asking the registry, and makes
// it refuse a package whose hashes differ from these. Regenerate it
// whenever IncusProviderVersion changes.
//
//go:embed locks/incus.terraform.lock.hcl
var incusLock []byte

// LockFile is the dependency lock file's name.
const LockFile = ".terraform.lock.hcl"

// IncusLock is the lock file of an Incus env's config.
func IncusLock() []byte { return append([]byte(nil), incusLock...) }

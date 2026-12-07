package tfgen

import _ "embed"

// The dependency lock files of the generated configs, written by
// `tofu providers lock -platform=linux_amd64 -platform=linux_arm64
// -platform=darwin_amd64 -platform=darwin_arm64` for the pinned version.
// Written next to a new env's main.tf.json, they let `tofu init` take the
// provider from TF_PLUGIN_CACHE_DIR without asking the registry, and make
// it refuse a package whose hashes differ from these. Regenerate them
// whenever IncusProviderVersion or ProxmoxProviderVersion changes.
var (
	//go:embed locks/incus.terraform.lock.hcl
	incusLock []byte
	//go:embed locks/proxmox.terraform.lock.hcl
	proxmoxLock []byte
)

// LockFile is the dependency lock file's name.
const LockFile = ".terraform.lock.hcl"

// IncusLock is the lock file of an Incus env's config.
func IncusLock() []byte { return append([]byte(nil), incusLock...) }

// ProxmoxLock is the lock file of a Proxmox env's config.
func ProxmoxLock() []byte { return append([]byte(nil), proxmoxLock...) }

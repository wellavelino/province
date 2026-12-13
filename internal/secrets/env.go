// Package secrets reads secrets from the environment and scrubs them from
// any text province prints.
package secrets

import (
	"slices"
	"strings"
)

// Environment variable names.
const (
	EnvAuthKey = "TS_AUTHKEY" // Tailscale auth key for new guests
	EnvAPIKey  = "TS_API_KEY" // optional: Tailscale API key, deletes nodes on destroy
	EnvTailnet = "TS_TAILNET" // optional, default "-" (the key's tailnet)
)

// Names lists every variable holding a secret value. Hosts may also name
// their own TS_AUTHKEY_<SUFFIX> (see IsName).
var Names = []string{EnvAuthKey, EnvAPIKey}

// IsName reports whether variable k holds a secret: one of Names or a
// per-host auth key, TS_AUTHKEY_<SUFFIX>.
func IsName(k string) bool {
	return slices.Contains(Names, k) || strings.HasPrefix(k, EnvAuthKey+"_")
}

// Secrets are the Tailscale values province needs.
type Secrets struct {
	AuthKey string // TS_AUTHKEY
	// AuthKeys holds the other auth keys hosts name (auth_key_env), by
	// variable name.
	AuthKeys map[string]string
	APIKey   string
	Tailnet  string
}

// AuthKeyFor is the auth key held by variable name, empty when unset.
func (s Secrets) AuthKeyFor(name string) string {
	if name == EnvAuthKey {
		return s.AuthKey
	}
	return s.AuthKeys[name]
}

// FromEnv reads the Tailscale secrets; all are optional here.
func FromEnv(getenv func(string) string) Secrets {
	s := Secrets{
		AuthKey: strings.TrimSpace(getenv(EnvAuthKey)),
		APIKey:  strings.TrimSpace(getenv(EnvAPIKey)),
		Tailnet: strings.TrimSpace(getenv(EnvTailnet)),
	}
	if s.Tailnet == "" {
		s.Tailnet = "-"
	}
	return s
}

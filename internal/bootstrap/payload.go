// Package bootstrap builds the stdin payload that bootstraps a new guest and
// parses its result.
package bootstrap

import (
	_ "embed"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/wellavelino/province/internal/sshx"
)

//go:embed bootstrap.sh
var script []byte

// virtaxPrelude stands in for systemd in a virtax machine.
//
//go:embed virtax.sh
var virtaxPrelude []byte

// virtaxTools runs after the script in a virtax machine. A copy that group
// fork makes needs these tools to keep its open connections, and can't install
// them itself. The env works without them.
const virtaxTools = `
if ! { command -v ip && command -v nft; } >/dev/null; then
  apt_install iproute2 nftables </dev/null || log "could not install iproute2 and nftables: open connections will not survive a group fork"
fi
`

//go:embed identity.sh
var identityScript []byte

// IdentityScript is the script, for `bash -s`, that removes the original's
// identity from a copy of a running env. The bootstrap then gives it its own.
func IdentityScript() []byte { return append([]byte(nil), identityScript...) }

// IdentityReset reports whether the script's stdout confirms the reset.
func IdentityReset(stdout string) bool {
	return strings.TrimSpace(stdout) == "PROVINCE_IDENTITY_RESET=1"
}

//go:embed reconnect.sh
var reconnectScript []byte

// ReconnectScript is the script, for `bash -s`, that brings a rolled back env
// back onto the tailnet under the login it had; see ParseResult.
func ReconnectScript() []byte { return append([]byte(nil), reconnectScript...) }

// VirtaxCommand is the main command of a virtax machine: it waits for the
// bootstrap to install province-init, then becomes it.
func VirtaxCommand() []string {
	return []string{"/bin/bash", "-c", "until [ -x /usr/local/sbin/province-init ]; do sleep 0.5; done; exec /usr/local/sbin/province-init"}
}

// Script returns the embedded bootstrap script.
func Script() []byte { return append([]byte(nil), script...) }

// Params configure one bootstrap run.
type Params struct {
	User     string
	Keys     []string // authorized_keys lines
	Hostname string
	Tag      string // tag:<name>
	Tun      string // userspace | device
	Docker   bool
	VM       bool     // guest is a VM (own kernel; skips container Docker AppArmor probe)
	Virtax   bool     // guest is a virtax machine: no systemd (see virtax.sh)
	TSSSH    bool     // tailscale up --ssh (Tailscale SSH)
	Locales  []string // generated in the guest, e.g. en_US.UTF-8
	AuthKey  string   // Tailscale auth key; travels only on stdin
	// Joined says the guest is already on the tailnet (see Joined): the
	// auth key is then not sent at all, and may be empty.
	Joined bool
}

func (p Params) validate() error {
	switch {
	case p.User == "", p.Hostname == "", len(p.Keys) == 0:
		return errors.New("bootstrap: user, hostname and keys are required")
	case !strings.HasPrefix(p.Tag, "tag:"):
		return fmt.Errorf("bootstrap: tag %q must start with \"tag:\"", p.Tag)
	case p.Tun != "userspace" && p.Tun != "device":
		return fmt.Errorf("bootstrap: tun %q must be userspace or device", p.Tun)
	case p.AuthKey == "" && !p.Joined:
		return errors.New("bootstrap: no Tailscale auth key")
	}
	return nil
}

// Assignments renders the shell variable lines that precede the script.
// They are plain assignments, not exports, so no child process (curl | sh
// installers included) inherits the auth key. For a joined guest
// TS_AUTHKEY is set empty, whatever p.AuthKey holds.
func Assignments(p Params) ([]byte, error) {
	if err := p.validate(); err != nil {
		return nil, err
	}
	key := p.AuthKey
	if p.Joined {
		key = ""
	}
	flag := func(b bool) string {
		if b {
			return "1"
		}
		return "0"
	}
	var b strings.Builder
	for _, kv := range [][2]string{
		{"P_USER", p.User},
		{"P_KEYS", strings.Join(p.Keys, "\n")},
		{"P_HOSTNAME", p.Hostname},
		{"P_TAG", p.Tag},
		{"P_TUN", p.Tun},
		{"P_DOCKER", flag(p.Docker)},
		{"P_TS_SSH", flag(p.TSSSH)},
		{"P_LOCALES", strings.Join(p.Locales, "\n")},
		{"TS_AUTHKEY", key},
	} {
		fmt.Fprintf(&b, "%s=%s\n", kv[0], sshx.Quote(kv[1]))
	}
	if p.VM {
		b.WriteString("P_VM=1\n")
	}
	return []byte(b.String()), nil
}

// Payload is Assignments and the script, on virtax with the prelude before it
// and virtaxTools after it, for `bash -s` on stdin.
func Payload(p Params) ([]byte, error) {
	a, err := Assignments(p)
	if err != nil {
		return nil, err
	}
	if !p.Virtax {
		return append(a, script...), nil
	}
	return slices.Concat(a, virtaxPrelude, script, []byte(virtaxTools)), nil
}

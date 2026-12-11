package env

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/wellavelino/province/internal/errs"
)

// Commands run in the guest (pct exec <vmid> -- ...), checked against the
// tailscale 1.104 CLI source.
var (
	tsStatusArgv = []string{"tailscale", "status", "--json", "--peers=false"}
	// `serve --https=443 off` removes the 443 handler and its funnel flag.
	// Unlike `funnel ... off` it skips the funnel capability check, so it
	// still works after the policy stopped allowing Funnel. Flags go before
	// `off`: the CLI's flag parsing stops at the first positional argument.
	unexposeArgv = []string{"tailscale", "serve", "--https=443", "--yes", "off"}
)

// exposeArgv publishes https://<node>/ (port 443) to localhost:<port>. The
// timeout caps tailscale's interactive enablement wait, which the
// capability check before it should already rule out.
func exposeArgv(port int) []string {
	return []string{"timeout", "120", "tailscale", "funnel", "--bg", strconv.Itoa(port)}
}

// ExposeResult is the outcome of env expose and env unexpose.
type ExposeResult struct {
	Name      string `json:"name"`
	Host      string `json:"host"`
	VMID      int    `json:"vmid,omitempty"`
	Instance  string `json:"instance,omitempty"`
	Port      int    `json:"expose_port,omitempty"`
	PublicURL string `json:"public_url,omitempty"`
	Exposed   bool   `json:"exposed"`
}

func validPort(p int) error {
	if p < 1 || p > 65535 {
		return errs.Refusedf("port %d is not between 1 and 65535", p)
	}
	return nil
}

// Expose publishes port of env name to the internet through Tailscale
// Funnel and records it. The caller has the operator's confirmation (the
// CLI's --yes).
func (m *Manager) Expose(ctx context.Context, name string, port int) (*ExposeResult, error) {
	if err := validPort(port); err != nil {
		return nil, err
	}
	unlock, err := m.lock(name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, err := m.load(name)
	if err != nil {
		return nil, err
	}
	if m.untrusted(md) {
		return nil, errs.Refusedf("env %s is on an untrusted host (%s): untrusted envs are never published to the internet", name, md.Host)
	}
	g, err := m.runningGuest(ctx, md, "expose")
	if err != nil {
		return nil, err
	}
	url, err := m.funnelOn(ctx, g, md, port)
	if err != nil {
		return nil, err
	}
	md.ExposePort, md.PublicURL = port, url
	if err := m.writeMetadata(m.dir(name), md); err != nil {
		return nil, err
	}
	return &ExposeResult{Name: name, Host: md.Host, VMID: md.VMID, Instance: md.Instance, Port: port, PublicURL: url, Exposed: true}, nil
}

// Unexpose turns Funnel off in env name and clears the record. The caller
// has the operator's confirmation (the CLI's --yes).
func (m *Manager) Unexpose(ctx context.Context, name string) (*ExposeResult, error) {
	unlock, err := m.lock(name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, g, err := m.runningEnv(ctx, name, "unexpose")
	if err != nil {
		return nil, err
	}
	// "handler does not exist": nothing is served on 443, already off.
	if err := g.Exec(ctx, nil, nil, unexposeArgv...); err != nil && !strings.Contains(errText(err), "handler does not exist") {
		return nil, fmt.Errorf("turning off Funnel in %s: %w", name, err)
	}
	md.ExposePort, md.PublicURL = 0, ""
	if err := m.writeMetadata(m.dir(name), md); err != nil {
		return nil, err
	}
	return &ExposeResult{Name: name, Host: md.Host, VMID: md.VMID, Instance: md.Instance}, nil
}

// runningEnv loads a bootstrapped env whose container is running: Funnel
// and recipes run through exec in the guest, which needs it running.
func (m *Manager) runningEnv(ctx context.Context, name, verb string) (*Metadata, guest, error) {
	md, err := m.load(name)
	if err != nil {
		return nil, nil, err
	}
	g, err := m.runningGuest(ctx, md, verb)
	if err != nil {
		return nil, nil, err
	}
	return md, g, nil
}

// runningGuest is runningEnv for a record already loaded.
func (m *Manager) runningGuest(ctx context.Context, md *Metadata, verb string) (guest, error) {
	name := md.Name
	if md.Status != StatusBootstrapped || !md.created() {
		return nil, errs.Refusedf("env %s is %s, not bootstrapped: finish `province env create %s --apply` before env %s", name, md.Status, name, verb)
	}
	h, err := m.hostOf(md)
	if err != nil {
		return nil, err
	}
	b := m.backendFor(h)
	st, err := verify(ctx, b, md)
	switch {
	case err != nil:
		return nil, err
	case st == LiveMissing:
		return nil, errs.Preflightf("env %s's %s (%s) is not on %s", name, md.guestNoun(), md.guestRef(h), md.Host)
	}
	g, err := b.guest(md)
	if err != nil {
		return nil, err
	}
	if st == "running" && !h.IsIncus() {
		// The API listed it running; exec on Proxmox also needs the host's
		// SSH. Check it before any change, as `pct status` did: Incus's
		// listing already came through the same client.
		if err := g.Exec(ctx, nil, nil, "true"); err != nil {
			return nil, &errs.Error{Kind: errs.Preflight, Err: fmt.Errorf("env %s (%s on %s) is running, but province cannot run commands in it: %w", name, md.guestLabel(), md.Host, err)}
		}
	}
	if st != "running" {
		return nil, errs.Refusedf("env %s (%s on %s) is %s; start it first (%s), then re-run env %s",
			name, md.guestLabel(), md.Host, st, g.StartHint(), verb)
	}
	return g, nil
}

// funnelOn checks that the guest's node may use Funnel, publishes port and
// returns the public URL.
func (m *Manager) funnelOn(ctx context.Context, g guest, md *Metadata, port int) (string, error) {
	var out strings.Builder
	if err := g.Exec(ctx, nil, &out, tsStatusArgv...); err != nil {
		return "", fmt.Errorf("tailscale status in %s: %w", md.Name, err)
	}
	self, err := parseSelf([]byte(out.String()))
	if err != nil {
		return "", fmt.Errorf("tailscale status in %s: %w", md.Name, err)
	}
	// The name comes from the guest: it becomes the recorded public URL,
	// so only the env's own node name in a ts.net tailnet is accepted.
	if err := ownTSNetName(self.DNSName, md.Name); err != nil {
		return "", err
	}
	// Without both capabilities tailscale either exits 0 after printing an
	// enablement link (nothing published) or waits for an admin; refuse
	// before running it.
	if missing := self.missingCaps(); missing != "" {
		return "", errs.Preflightf("Tailscale Funnel is not allowed for %s (%s). %s", md.Name, missing, funnelHint(m.tagOf(md), md.Name, port))
	}
	if err := g.Exec(ctx, nil, nil, exposeArgv(port)...); err != nil {
		if funnelDenied(err) {
			return "", fmt.Errorf("tailscale funnel in %s: %w\n%s", md.Name, err, funnelHint(m.tagOf(md), md.Name, port))
		}
		return "", fmt.Errorf("tailscale funnel in %s: %w", md.Name, err)
	}
	return self.publicURL(), nil
}

// tsSelf is the part of `tailscale status --json` province reads.
type tsSelf struct {
	DNSName      string                     `json:"DNSName"`
	CapMap       map[string]json.RawMessage `json:"CapMap"`
	Capabilities []string                   `json:"Capabilities"`
}

func parseSelf(b []byte) (*tsSelf, error) {
	var st struct {
		Self *tsSelf `json:"Self"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("bad JSON: %w", err)
	}
	if st.Self == nil {
		return nil, errors.New("no Self node: is the guest on the tailnet?")
	}
	if strings.TrimSuffix(st.Self.DNSName, ".") == "" {
		return nil, errors.New("the node has no DNS name: enable MagicDNS in the admin console (DNS page)")
	}
	return st.Self, nil
}

// tsNetName is a lowercase MagicDNS name under ts.net, optional final dot.
var tsNetName = regexp.MustCompile(`^([a-z0-9-]+)(\.[a-z0-9-]+)*\.ts\.net\.?$`)

// ownTSNetName checks that dns, as the guest reported it, is env name's
// node in a ts.net tailnet: its first label is name, or name-<digits>
// (Tailscale's suffix when the name was taken).
func ownTSNetName(dns, name string) error {
	m := tsNetName.FindStringSubmatch(dns)
	if m != nil {
		if label := m[1]; label == name || isSuffixed(label, name) {
			return nil
		}
	}
	return errs.WithGuestOutput(errs.Preflightf("the guest of %s reports a tailnet name (in the guest output) that is not %s's node under ts.net (want %s.<tailnet>.ts.net or %s-<n>.<tailnet>.ts.net); nothing was published or recorded",
		name, name, name, name), dns)
}

func isSuffixed(label, name string) bool {
	n, ok := strings.CutPrefix(label, name+"-")
	return ok && n != "" && strings.Trim(n, "0123456789") == ""
}

func (s *tsSelf) has(c string) bool {
	if _, ok := s.CapMap[c]; ok {
		return true
	}
	for _, v := range s.Capabilities {
		if v == c {
			return true
		}
	}
	return false
}

// missingCaps names the absent node capabilities Funnel needs.
func (s *tsSelf) missingCaps() string {
	var miss []string
	if !s.has("https") {
		miss = append(miss, "HTTPS certificates are not enabled")
	}
	if !s.has("funnel") {
		miss = append(miss, `the "funnel" node attribute is not set`)
	}
	return strings.Join(miss, "; ")
}

func (s *tsSelf) publicURL() string {
	return "https://" + strings.TrimSuffix(s.DNSName, ".") + "/"
}

// funnelDenied reports whether tailscale refused Funnel for lack of the
// node attribute, HTTPS or an allowed port.
func funnelDenied(err error) bool {
	msg := errText(err)
	for _, s := range []string{"Funnel not available", "node attribute", "HTTPS must be enabled", "not allowed for funnel"} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// errText is err's message and the guest output it carries, for matching
// what tailscale printed in the guest.
func errText(err error) string {
	return err.Error() + "\n" + errs.GuestOutput(err)
}

func funnelHint(tag, name string, port int) string {
	return fmt.Sprintf("In the Tailscale admin console: enable HTTPS certificates (DNS page), and add to the tailnet policy file\n"+
		"  \"nodeAttrs\": [{\"target\": [%q], \"attr\": [\"funnel\"]}]\n"+
		"then run `province env expose %s --port %d --yes`.", tag, name, port)
}

package run_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/run"
)

// scriptFn runs one function of the real bootstrap script in bash, with
// the payload assignments for p, after stubs (shell functions shadowing
// commands such as tailscale or apt-get) and overrides of the script's
// globals. The temp dir is available to stubs as $T.
func scriptFn(t *testing.T, dir string, p bootstrap.Params, stubs, call string) {
	t.Helper()
	if stderr, err := scriptRun(t, dir, p, stubs, call); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
}

// scriptRun is scriptFn that returns the run's error and stderr.
func scriptRun(t *testing.T, dir string, p bootstrap.Params, stubs, call string) (string, error) {
	t.Helper()
	script := string(bootstrap.Script())
	const mainLine = "main \"$@\" </dev/null\n"
	if strings.Count(script, mainLine) != 1 || !strings.HasSuffix(script, mainLine) {
		t.Fatal("script no longer ends with the main line")
	}
	a, err := bootstrap.Assignments(p)
	if err != nil {
		t.Fatal(err)
	}
	in := string(a) + strings.TrimSuffix(script, mainLine) + "\nT=" + dir + "\n" + stubs + "\n" + call + "\n"
	var stderr bytes.Buffer
	err = (run.Local{}).Run(context.Background(), run.Cmd{Name: "bash", Stdin: strings.NewReader(in), Stderr: &stderr})
	return stderr.String(), err
}

func params(tsSSH bool) bootstrap.Params {
	return bootstrap.Params{
		User: "dev", Keys: []string{"ssh-ed25519 AAAA k"}, Hostname: "demo", Tag: "tag:dev",
		Tun: "userspace", TSSSH: tsSSH, AuthKey: "tskey-auth-x'y", Locales: []string{"en_US.UTF-8", "fr_FR.UTF-8"},
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, _ := os.ReadFile(path)
	if s := strings.TrimSpace(string(b)); s != "" {
		return strings.Split(s, "\n")
	}
	return nil
}

// tailscaleStub shadows tailscale: `tailscale ip` succeeds when joined
// (the guest is already on the tailnet); other calls are logged to
// $T/calls, `up` with the key file's content. sleep returns at once.
func tailscaleStub(joined bool) string {
	ipRC := "1"
	if joined {
		ipRC = "0"
	}
	return `KEYFILE=$T/authkey
sleep() { :; }
tailscale() {
  case "$1" in
    ip) return ` + ipRC + ` ;;
    up) printf 'up %s key=%s\n' "${*:2}" "$(cat "$KEYFILE")" >>"$T/calls" ;;
    *) printf '%s\n' "$*" >>"$T/calls" ;;
  esac
}`
}

// joinTailnet runs join_tailnet with tailscale stubbed. It also checks
// that TS_AUTHKEY is gone once join_tailnet returns.
func joinTailnet(t *testing.T, tsSSH, joined bool) (calls []string, keyfile string) {
	t.Helper()
	dir := t.TempDir()
	keyfile = filepath.Join(dir, "authkey")
	scriptFn(t, dir, params(tsSSH), tailscaleStub(joined), `join_tailnet; printf '%s' "${TS_AUTHKEY-unset}" >"$T/after"`)
	if b, _ := os.ReadFile(filepath.Join(dir, "after")); string(b) != "unset" {
		t.Errorf("joined=%v: TS_AUTHKEY after join_tailnet = %q, want it unset", joined, b)
	}
	return readLines(t, filepath.Join(dir, "calls")), keyfile
}

// A guest province found joined gets no key; it keeps its node and only
// has the Tailscale SSH setting applied.
func TestJoinTailnetJoinedGuestGetsNoKey(t *testing.T) {
	p := params(true)
	p.Joined = true
	dir := t.TempDir()
	scriptFn(t, dir, p, tailscaleStub(true), "join_tailnet")
	if calls := readLines(t, filepath.Join(dir, "calls")); len(calls) != 1 || calls[0] != "set --ssh=true --accept-risk=lose-ssh" {
		t.Fatalf("calls = %q", calls)
	}
}

// If the guest left the tailnet between province's probe and the script,
// the script fails instead of running tailscale up without a key.
func TestJoinTailnetNoKeyNotJoinedFails(t *testing.T) {
	p := params(true)
	p.Joined = true
	dir := t.TempDir()
	stderr, err := scriptRun(t, dir, p, tailscaleStub(false), "join_tailnet")
	if err == nil || !strings.Contains(stderr, "no auth key") {
		t.Fatalf("err = %v, stderr = %q", err, stderr)
	}
	if calls := readLines(t, filepath.Join(dir, "calls")); len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
}

// slowTailscaleStub is tailscaleStub(true) for a daemon that reports its
// address only from the after-th `tailscale ip` call on (never if after is
// 0). sleep is stubbed and counted in $T/sleeps.
func slowTailscaleStub(after int) string {
	return `KEYFILE=$T/authkey
sleep() { printf 's\n' >>"$T/sleeps"; }
tailscale() {
  case "$1" in
    ip)
      printf 'i\n' >>"$T/ips"
      n=$(wc -l <"$T/ips")
      [ ` + strconv.Itoa(after) + ` -gt 0 ] && [ "$n" -ge ` + strconv.Itoa(after) + ` ] ;;
    *) printf '%s\n' "$*" >>"$T/calls" ;;
  esac
}`
}

// A joined guest whose restarted tailscaled is slow to report its address
// waits for it instead of failing, and still gets no key.
func TestJoinTailnetNoKeyWaitsForAddress(t *testing.T) {
	p := params(true)
	p.Joined = true
	dir := t.TempDir()
	scriptFn(t, dir, p, slowTailscaleStub(4), "join_tailnet")
	if calls := readLines(t, filepath.Join(dir, "calls")); len(calls) != 1 || calls[0] != "set --ssh=true --accept-risk=lose-ssh" {
		t.Fatalf("calls = %q", calls)
	}
	if s := readLines(t, filepath.Join(dir, "sleeps")); len(s) != 3 {
		t.Errorf("slept %d times, want 3", len(s))
	}
}

// The wait is bounded: no address after TS_IP_WAIT seconds fails, without
// running tailscale up.
func TestJoinTailnetNoKeyWaitIsBounded(t *testing.T) {
	p := params(true)
	p.Joined = true
	dir := t.TempDir()
	stderr, err := scriptRun(t, dir, p, slowTailscaleStub(0), "join_tailnet")
	if err == nil || !strings.Contains(stderr, "no auth key") {
		t.Fatalf("err = %v, stderr = %q", err, stderr)
	}
	if s := readLines(t, filepath.Join(dir, "sleeps")); len(s) != 30 {
		t.Errorf("slept %d times, want 30", len(s))
	}
	if calls := readLines(t, filepath.Join(dir, "calls")); len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
}

// With a key, a guest that is not joined runs tailscale up at once.
func TestJoinTailnetWithKeyDoesNotWait(t *testing.T) {
	dir := t.TempDir()
	scriptFn(t, dir, params(false), slowTailscaleStub(0), "join_tailnet")
	if s := readLines(t, filepath.Join(dir, "sleeps")); len(s) != 0 {
		t.Errorf("slept %d times with a key", len(s))
	}
}

// TestBootstrapMainJoinsBeforeDocker runs main with every step but
// check_inputs and join_tailnet stubbed, recording whether each step sees
// the auth key: only the steps before the join may.
func TestBootstrapMainJoinsBeforeDocker(t *testing.T) {
	dir := t.TempDir()
	p := params(true)
	p.Docker = true
	stubs := tailscaleStub(false)
	for _, fn := range []string{"wait_network", "install_base", "setup_locales", "setup_user", "install_tailscale", "install_docker", "report"} {
		stubs += "\n" + fn + `() { printf '` + fn + ` key=%s\n' "${TS_AUTHKEY:+yes}" >>"$T/calls"; }`
	}
	scriptFn(t, dir, p, stubs, "main")
	want := []string{
		"wait_network key=yes", "install_base key=yes", "setup_locales key=yes", "setup_user key=yes", "install_tailscale key=yes",
		"up --auth-key file:" + filepath.Join(dir, "authkey") + " --hostname demo --advertise-tags tag:dev --timeout 120s --accept-risk=lose-ssh --ssh key=tskey-auth-x'y",
		"install_docker key=", "report key=",
	}
	if got := readLines(t, filepath.Join(dir, "calls")); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("steps:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestJoinTailnetSSHFlag(t *testing.T) {
	base := "up --auth-key file:%s --hostname demo --advertise-tags tag:dev --timeout 120s --accept-risk=lose-ssh"
	for _, c := range []struct {
		ssh  bool
		want string
	}{{true, base + " --ssh"}, {false, base}} {
		calls, keyfile := joinTailnet(t, c.ssh, false)
		want := strings.Replace(c.want, "%s", keyfile, 1) + " key=tskey-auth-x'y"
		if len(calls) != 1 || calls[0] != want {
			t.Errorf("ssh=%v: calls = %q\nwant %q", c.ssh, calls, want)
		}
		if _, err := os.Stat(keyfile); !os.IsNotExist(err) {
			t.Errorf("ssh=%v: auth key file left behind", c.ssh)
		}
	}
}

func TestJoinTailnetRerunAppliesSSHSetting(t *testing.T) {
	for ssh, want := range map[bool]string{true: "set --ssh=true --accept-risk=lose-ssh", false: "set --ssh=false --accept-risk=lose-ssh"} {
		calls, _ := joinTailnet(t, ssh, true)
		if len(calls) != 1 || calls[0] != want {
			t.Errorf("ssh=%v on a joined guest: calls = %q, want %q", ssh, calls, want)
		}
	}
}

// setupLocales runs setup_locales against a temp locale.gen, with apt-get,
// dpkg-query, locale-gen and locale stubbed: apt-get install records the
// package in $T/installed, which dpkg-query reads; locale-gen "generates"
// every uncommented line into $T/generated, which `locale -a` lists in
// its utf8 spelling.
func setupLocales(t *testing.T, dir string, p bootstrap.Params) []string {
	t.Helper()
	stubs := `LOCALE_GEN=$T/locale.gen
LOCALE_GEN_BIN=$T/no-locale-gen
apt-get() {
  printf 'apt-get %s\n' "$*" >>"$T/calls"
  if [ "$1" = install ]; then printf '%s\n' "${*: -1}" >>"$T/installed"; fi
}
dpkg-query() { grep -qx "${*: -1}" "$T/installed" 2>/dev/null && printf 'install ok installed'; }
locale-gen() {
  printf 'locale-gen\n' >>"$T/calls"
  grep -v '^#' "$LOCALE_GEN" | sed 's/\.UTF-8 UTF-8$/.utf8/' >"$T/generated"
}
locale() { cat "$T/generated" 2>/dev/null; }`
	scriptFn(t, dir, p, stubs, "setup_locales")
	calls := readLines(t, filepath.Join(dir, "calls"))
	os.Remove(filepath.Join(dir, "calls"))
	return calls
}

func TestSetupLocalesIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	gen := filepath.Join(dir, "locale.gen")
	os.WriteFile(gen, []byte("# en_US.UTF-8 UTF-8\n# de_DE.UTF-8 UTF-8\n"), 0o644)

	calls := setupLocales(t, dir, params(true))
	if strings.Join(calls, "|") != "apt-get update -q|apt-get install -y -q locales|locale-gen" {
		t.Fatalf("first run calls = %q", calls)
	}
	want := "en_US.UTF-8 UTF-8\n# de_DE.UTF-8 UTF-8\nfr_FR.UTF-8 UTF-8\n"
	if b, _ := os.ReadFile(gen); string(b) != want {
		t.Fatalf("locale.gen = %q\nwant %q", b, want)
	}

	calls = setupLocales(t, dir, params(true))
	if len(calls) != 0 {
		t.Fatalf("re-run installed or regenerated: %q", calls)
	}
	if b, _ := os.ReadFile(gen); string(b) != want {
		t.Fatalf("re-run changed locale.gen: %q", b)
	}
}

func TestSetupLocalesNoneConfigured(t *testing.T) {
	p := params(true)
	p.Locales = nil
	if calls := setupLocales(t, t.TempDir(), p); len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
}

// The joined probe runs quietly and succeeds on a fresh guest (no
// tailscale) and on one that is not logged in; it prints the address once
// the node has joined.
func TestJoinedProbe(t *testing.T) {
	for name, c := range map[string]struct {
		stub   string // tailscale on PATH; empty for none
		joined bool
	}{
		"fresh":      {"", false},
		"logged out": {"#!/bin/sh\necho 'no current Tailscale IPs; state: NeedsLogin' >&2\nexit 1\n", false},
		"joined":     {"#!/bin/sh\necho 100.64.0.7\n", true},
	} {
		dir := t.TempDir()
		if c.stub != "" {
			if err := os.WriteFile(filepath.Join(dir, "tailscale"), []byte(c.stub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		argv := bootstrap.ProbeArgv()
		var stdout, stderr bytes.Buffer
		err := (run.Local{}).Run(context.Background(), run.Cmd{Name: argv[0], Args: argv[1:], Env: []string{"PATH=" + dir}, Stdout: &stdout, Stderr: &stderr})
		if err != nil || stderr.Len() != 0 {
			t.Errorf("%s: err = %v, stderr = %q", name, err, stderr.String())
		}
		if got := bootstrap.Joined(stdout.String()); got != c.joined {
			t.Errorf("%s: joined = %v, want %v (stdout %q)", name, got, c.joined, stdout.String())
		}
	}
}

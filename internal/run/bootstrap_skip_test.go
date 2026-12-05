package run_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// skipStubs shadows the package and service tools. dpkg-query reports a
// package installed when its name is a line of $T/installed; apt-get,
// systemctl (other than is-active), ssh-keygen and usermod are logged to
// $T/calls; `systemctl is-active` succeeds for units listed in $T/active.
const skipStubs = `SSH_HOST_KEY=$T/ssh_host_ed25519_key
TAILSCALED_DEFAULTS=$T/tailscaled
TUN_DEV=/dev/null
dpkg-query() { grep -qx "${*: -1}" "$T/installed" 2>/dev/null && printf 'install ok installed'; }
apt-get() { printf 'apt-get %s\n' "$*" >>"$T/calls"; }
ssh-keygen() { printf 'ssh-keygen %s\n' "$*" >>"$T/calls"; }
usermod() { printf 'usermod %s\n' "$*" >>"$T/calls"; }
curl() { printf 'curl %s\n' "$*" >>"$T/calls"; }
systemctl() {
  if [ "$1" = is-active ]; then grep -qx "${*: -1}" "$T/active" 2>/dev/null; return; fi
  printf 'systemctl %s\n' "$*" >>"$T/calls"
}`

func skipRun(t *testing.T, dir, call string) []string {
	t.Helper()
	os.Remove(filepath.Join(dir, "calls"))
	scriptFn(t, dir, params(true), skipStubs, call)
	return readLines(t, filepath.Join(dir, "calls"))
}

func writeLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A baked image has every base package, ssh running and host keys: no apt.
func TestInstallBaseSkipsWhatIsInstalled(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "installed"), "curl", "ca-certificates", "sudo", "openssh-server")
	writeLines(t, filepath.Join(dir, "active"), "ssh")
	writeLines(t, filepath.Join(dir, "ssh_host_ed25519_key"), "k")
	if calls := skipRun(t, dir, "install_base"); len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
}

func TestInstallBaseInstallsOnlyWhatIsMissing(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "installed"), "curl", "ca-certificates", "openssh-server")
	writeLines(t, filepath.Join(dir, "active"), "ssh")
	writeLines(t, filepath.Join(dir, "ssh_host_ed25519_key"), "k")
	calls := skipRun(t, dir, "install_base")
	if strings.Join(calls, "|") != "apt-get update -q|apt-get install -y -q sudo" {
		t.Fatalf("calls = %q", calls)
	}
}

// One apt-get update per run, however many steps install something.
func TestAptUpdateRunsOnce(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "active"), "ssh")
	writeLines(t, filepath.Join(dir, "ssh_host_ed25519_key"), "k")
	calls := skipRun(t, dir, "LOCALE_GEN=$T/locale.gen; locale-gen() { :; }; install_base; setup_locales")
	n := 0
	for _, c := range calls {
		if c == "apt-get update -q" {
			n++
		}
	}
	if n != 1 || calls[0] != "apt-get update -q" {
		t.Fatalf("want one apt-get update, first: %q", calls)
	}
	if !strings.Contains(strings.Join(calls, "|"), "apt-get install -y -q locales") {
		t.Fatalf("locales not installed: %q", calls)
	}
}

// A baked image ships without SSH host keys, so each clone gets its own.
func TestInstallBaseGeneratesMissingHostKeys(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "installed"), "curl", "ca-certificates", "sudo", "openssh-server")
	calls := skipRun(t, dir, "install_base")
	// ssh failed at boot without keys and hit its start limit: clear it.
	if strings.Join(calls, "|") != "ssh-keygen -A|systemctl reset-failed ssh.service|systemctl enable --now ssh" {
		t.Fatalf("calls = %q", calls)
	}
}

func TestInstallTailscaleSkipsRestartWhenSetUp(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "tailscaled"), `FLAGS="--tun=userspace-networking"`)
	writeLines(t, filepath.Join(dir, "active"), "tailscaled")
	calls := skipRun(t, dir, "tailscale() { :; }; install_tailscale")
	if len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
}

func TestInstallTailscaleRestartsOnNewFlags(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "tailscaled"), `PORT="41641"`, `FLAGS=""`)
	writeLines(t, filepath.Join(dir, "active"), "tailscaled")
	calls := skipRun(t, dir, "tailscale() { :; }; install_tailscale")
	if strings.Join(calls, "|") != "systemctl enable tailscaled|systemctl restart tailscaled" {
		t.Fatalf("calls = %q", calls)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "tailscaled")); string(b) != "PORT=\"41641\"\nFLAGS=\"--tun=userspace-networking\"\n" {
		t.Fatalf("defaults = %q", b)
	}
}

func TestInstallTailscaleStartsAStoppedDaemon(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "tailscaled"), `FLAGS="--tun=userspace-networking"`)
	calls := skipRun(t, dir, "tailscale() { :; }; install_tailscale")
	if strings.Join(calls, "|") != "systemctl enable tailscaled|systemctl restart tailscaled" {
		t.Fatalf("calls = %q", calls)
	}
}

// A baked image may carry Docker disabled: --docker enables it, and an
// installed, running Docker is left alone.
func TestInstallDockerEnablesABakedDocker(t *testing.T) {
	dir := t.TempDir()
	calls := skipRun(t, dir, "docker() { :; }; P_DOCKER=1; install_docker")
	if strings.Join(calls, "|") != "systemctl enable --now docker.socket docker.service|usermod -aG docker dev" {
		t.Fatalf("calls = %q", calls)
	}
	writeLines(t, filepath.Join(dir, "active"), "docker.service")
	calls = skipRun(t, dir, "docker() { :; }; P_DOCKER=1; install_docker")
	if strings.Join(calls, "|") != "usermod -aG docker dev" {
		t.Fatalf("running Docker: calls = %q", calls)
	}
}

func TestInstallDockerOffDoesNothing(t *testing.T) {
	if calls := skipRun(t, t.TempDir(), "P_DOCKER=0; install_docker"); len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
}

// tailscale.tun: device keeps main's behaviour: the flags file is left
// as it is and tailscaled is always restarted, even when it is running.
// Only userspace skips the restart.
func TestInstallTailscaleDeviceAlwaysRestarts(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "tailscaled"), `PORT="41641"`, `FLAGS=""`)
	writeLines(t, filepath.Join(dir, "active"), "tailscaled")
	calls := skipRun(t, dir, "tailscale() { :; }; P_TUN=device; install_tailscale")
	if strings.Join(calls, "|") != "systemctl enable tailscaled|systemctl restart tailscaled" {
		t.Fatalf("calls = %q", calls)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "tailscaled")); string(b) != "PORT=\"41641\"\nFLAGS=\"\"\n" {
		t.Fatalf("defaults = %q", b)
	}
}

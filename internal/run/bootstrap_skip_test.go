package run_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// skipStubs shadows the package and service tools. dpkg-query reports a
// package installed when its name is a line of $T/installed; apt-get,
// systemctl (other than its queries), ssh-keygen and usermod are logged
// to $T/calls; `systemctl is-active` and `is-enabled` succeed for units
// listed in $T/active and $T/enabled, `list-jobs` shows a start job for
// units listed in $T/jobs, and starting the keygen unit makes the key.
// The base packages' files are under $T/base, none there unless a test
// makes them. There is no docker-init, so the Docker check is skipped
// even on a machine with Docker (internal/bootstrap tests the check).
const skipStubs = `SSH_HOST_KEY=$T/ssh_host_ed25519_key
DOCKER_INIT=$T/docker-init
TAILSCALED_DEFAULTS=$T/tailscaled
TUN_DEV=/dev/null
BASE_FILES=($T/base/sshd $T/base/curl $T/base/sudo $T/base/ca-certificates.crt)
LOCALE_GEN_BIN=$T/base/locale-gen
dpkg-query() { grep -qx "${*: -1}" "$T/installed" 2>/dev/null && printf 'install ok installed'; }
apt-get() { printf 'apt-get %s\n' "$*" >>"$T/calls"; }
ssh-keygen() { printf 'ssh-keygen %s\n' "$*" >>"$T/calls"; }
usermod() { printf 'usermod %s\n' "$*" >>"$T/calls"; }
curl() { printf 'curl %s\n' "$*" >>"$T/calls"; }
systemctl() {
  case "$1" in
  is-active) grep -qx "${*: -1}" "$T/active" 2>/dev/null; return ;;
  is-enabled) grep -qx "${*: -1}" "$T/enabled" 2>/dev/null; return ;;
  list-jobs) if grep -qx "${*: -1}" "$T/jobs" 2>/dev/null; then echo "7 ${*: -1} start waiting"; fi; return ;;
  esac
  printf 'systemctl %s\n' "$*" >>"$T/calls"
  if [ "$*" = "start province-ssh-hostkeys.service" ]; then : >"$SSH_HOST_KEY"; fi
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

// An image baked before the keygen unit (or any guest without it and
// without keys) gets its keys from bootstrap, which then starts ssh, even
// if the boot has queued ssh's start.
func TestInstallBaseGeneratesMissingHostKeys(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "installed"), "curl", "ca-certificates", "sudo", "openssh-server")
	writeLines(t, filepath.Join(dir, "jobs"), "ssh.service")
	calls := skipRun(t, dir, "install_base")
	// ssh failed at boot without keys and hit its start limit: clear it.
	want := "ssh-keygen -t ed25519 -f " + filepath.Join(dir, "ssh_host_ed25519_key") + " -N |systemctl reset-failed ssh.service|systemctl enable --now ssh"
	if strings.Join(calls, "|") != want {
		t.Fatalf("calls = %q, want %q", calls, want)
	}
}

// Each base package's file there (any baked image): bootstrap does not
// ask dpkg, which costs up to half a second a query on a booting guest.
// dpkg here says nothing is installed, so asking it would install.
func TestInstallBaseSkipsDpkgWhenTheFilesAreThere(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "active"), "ssh")
	writeLines(t, filepath.Join(dir, "ssh_host_ed25519_key"), "k")
	base := filepath.Join(dir, "base")
	if err := os.Mkdir(base, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"sshd", "curl", "sudo", "ca-certificates.crt", "locale-gen"} {
		writeLines(t, filepath.Join(base, f), "")
	}
	if calls := skipRun(t, dir, "LOCALE_GEN=$T/locale.gen; locale-gen() { :; }; install_base; setup_locales"); len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
	// One missing: dpkg decides, as before.
	os.Remove(filepath.Join(base, "sudo"))
	writeLines(t, filepath.Join(dir, "installed"), "curl", "ca-certificates", "openssh-server")
	if calls := skipRun(t, dir, "install_base"); strings.Join(calls, "|") != "apt-get update -q|apt-get install -y -q sudo" {
		t.Fatalf("calls = %q", calls)
	}
}

const keygenUnit = "province-ssh-hostkeys.service"

// bakedGuest is a guest from a baked image: base packages installed, the
// keygen unit enabled.
func bakedGuest(t *testing.T) string {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "installed"), "curl", "ca-certificates", "sudo", "openssh-server")
	writeLines(t, filepath.Join(dir, "enabled"), keygenUnit, "ssh")
	return dir
}

// A booting guest from a baked image makes its keys at boot, before ssh
// starts: bootstrap joins that unit's job instead of racing it with its
// own ssh-keygen, and leaves ssh, whose start is queued, to the boot.
func TestInstallBaseBakedBootingGuestLeavesSSHToTheBoot(t *testing.T) {
	dir := bakedGuest(t)
	writeLines(t, filepath.Join(dir, "jobs"), "ssh.service")
	if calls := skipRun(t, dir, "install_base"); strings.Join(calls, "|") != "systemctl start "+keygenUnit {
		t.Fatalf("calls = %q", calls)
	}
}

// Keys made and ssh queued (or running): nothing to do.
func TestInstallBaseBakedKeysMadeIsANoOp(t *testing.T) {
	for _, state := range []string{"jobs", "active"} {
		dir := bakedGuest(t)
		writeLines(t, filepath.Join(dir, "ssh_host_ed25519_key"), "k")
		unit := "ssh"
		if state == "jobs" {
			unit = "ssh.service"
		}
		writeLines(t, filepath.Join(dir, state), unit)
		if calls := skipRun(t, dir, "install_base"); len(calls) != 0 {
			t.Fatalf("ssh %s: calls = %q", state, calls)
		}
	}
}

// Keys made, ssh neither running nor queued: bootstrap starts it.
func TestInstallBaseBakedStartsSSHNobodyStarts(t *testing.T) {
	dir := bakedGuest(t)
	writeLines(t, filepath.Join(dir, "ssh_host_ed25519_key"), "k")
	if calls := skipRun(t, dir, "install_base"); strings.Join(calls, "|") != "systemctl enable --now ssh" {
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

// Flags already right, daemon not running: a booting guest from a baked
// image has its start queued, and a restart would kill the daemon the
// boot is starting (3.8-6.9 s measured). bootstrap starts it, which joins
// the boot's job, and never restarts an unchanged config.
func TestInstallTailscaleStartsAStoppedDaemon(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "tailscaled"), `FLAGS="--tun=userspace-networking"`)
	writeLines(t, filepath.Join(dir, "enabled"), "tailscaled")
	writeLines(t, filepath.Join(dir, "jobs"), "tailscaled.service")
	calls := skipRun(t, dir, "tailscale() { :; }; install_tailscale")
	if strings.Join(calls, "|") != "systemctl start tailscaled" {
		t.Fatalf("calls = %q", calls)
	}
	// Disabled too: enabled, then started, still no restart.
	os.Remove(filepath.Join(dir, "enabled"))
	calls = skipRun(t, dir, "tailscale() { :; }; install_tailscale")
	if strings.Join(calls, "|") != "systemctl enable tailscaled|systemctl start tailscaled" {
		t.Fatalf("disabled: calls = %q", calls)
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

// tailscale.tun: device skips restarting tailscaled when userspace-networking
// is not configured and tailscaled is already active; if an older image had
// userspace-networking set, it clears FLAGS and restarts.
func TestInstallTailscaleDeviceSkipsRestartWhenAlreadyKernelTun(t *testing.T) {
	dir := t.TempDir()
	writeLines(t, filepath.Join(dir, "tailscaled"), `PORT="41641"`, `FLAGS=""`)
	writeLines(t, filepath.Join(dir, "active"), "tailscaled")
	if calls := skipRun(t, dir, "tailscale() { :; }; P_TUN=device; install_tailscale"); len(calls) != 0 {
		t.Fatalf("already kernel tun active: calls = %q", calls)
	}
	// An image that previously had userspace-networking switches back to kernel tun.
	writeLines(t, filepath.Join(dir, "tailscaled"), `PORT="41641"`, `FLAGS="--tun=userspace-networking"`)
	calls := skipRun(t, dir, "tailscale() { :; }; P_TUN=device; install_tailscale")
	if strings.Join(calls, "|") != "systemctl enable tailscaled|systemctl restart tailscaled" {
		t.Fatalf("switching from userspace: calls = %q", calls)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "tailscaled")); string(b) != "PORT=\"41641\"\nFLAGS=\"\"\n" {
		t.Fatalf("defaults = %q", b)
	}
}

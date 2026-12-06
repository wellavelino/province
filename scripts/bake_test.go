package scripts

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func bakePayload(t *testing.T, args ...string) (head, steps string) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"incus-bake-image.sh", "--print-payload"}, args...)...)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "TS_AUTHKEY=tskey-auth-SECRET"}
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v\n%s", err, e.String())
	}
	head, steps, ok := strings.Cut(o.String(), "\n# province bake steps\n")
	if !ok {
		t.Fatalf("payload has no bake steps marker:\n%s", o.String())
	}
	return head, steps
}

// The payload is the real bootstrap script (so the package list cannot
// drift) with its own install steps only: never a key, a join or a user.
func TestBakePayloadInstallsOnly(t *testing.T) {
	head, steps := bakePayload(t, "--docker", "--locales", "en_US.UTF-8")
	src, err := os.ReadFile(filepath.Join("..", "internal", "bootstrap", "bootstrap.sh"))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSuffix(string(src), "main \"$@\" </dev/null\n")
	if !strings.Contains(head, body) {
		t.Error("payload does not carry bootstrap.sh minus its main line")
	}
	if strings.Contains(head+steps, "SECRET") {
		t.Error("payload carries TS_AUTHKEY")
	}
	if strings.Contains(head, "\nmain \"$@\"") {
		t.Error("payload runs bootstrap's main")
	}
	for _, never := range []string{"join_tailnet", "setup_user", "install_docker", "report", "TS_AUTHKEY"} {
		if strings.Contains(steps, never) {
			t.Errorf("bake steps call %s:\n%s", never, steps)
		}
	}
	for _, want := range []string{"wait_network", "install_base", "setup_locales", "install_tailscale", "docker_package",
		"systemctl disable --now docker.service docker.socket", "P_TUN=userspace", "P_LOCALES=en_US.UTF-8",
		"rm -f /etc/ssh/ssh_host_", "/etc/machine-id", "/var/lib/tailscale", "apt-get clean", "bake() {", "\nbake </dev/null\n"} {
		if !strings.Contains(steps, want) {
			t.Errorf("bake steps lack %q:\n%s", want, steps)
		}
	}
	// The node must not be on the tailnet when the image is sealed.
	if !strings.Contains(steps, "tailscale ip -4") {
		t.Errorf("bake steps do not check the builder is off the tailnet:\n%s", steps)
	}
}

func TestBakePayloadWithoutDocker(t *testing.T) {
	_, steps := bakePayload(t)
	if strings.Contains(steps, "docker") {
		t.Errorf("steps install Docker without --docker:\n%s", steps)
	}
}

// Without --locales the image has guest_locales' default, en_US.UTF-8, so
// a bootstrap with the default config does not generate it; --locales ""
// bakes none.
func TestBakeLocalesDefault(t *testing.T) {
	if _, steps := bakePayload(t); !strings.Contains(steps, "P_LOCALES=en_US.UTF-8\n") {
		t.Errorf("steps without --locales do not bake en_US.UTF-8:\n%s", steps)
	}
	if _, steps := bakePayload(t, "--locales", ""); !strings.Contains(steps, "P_LOCALES=''") {
		t.Errorf("steps with --locales \"\" set locales:\n%s", steps)
	}
}

// The image is published to the builder's remote, not the CLI's default.
func TestBakePublishesToTheBuildersRemote(t *testing.T) {
	dir := t.TempDir()
	stub := `#!/usr/bin/env bash
echo "incus $*" >>"$T/argv"
case "$1" in
exec) cat >/dev/null ;;
info) exit 1 ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(dir, "incus"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "incus-bake-image.sh", "--remote", "box", "--project", "p1", "--alias", "province/x")
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "T=" + dir}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	var publish string
	for _, l := range strings.Split(string(argv), "\n") {
		if strings.HasPrefix(l, "incus publish ") {
			publish = l
		}
	}
	f := strings.Fields(publish)
	if len(f) < 4 || !strings.HasPrefix(f[2], "box:province-bake-") || f[3] != "box:" || !strings.Contains(publish, "--project p1 --alias province/x --reuse") {
		t.Fatalf("publish = %q\nall calls:\n%s", publish, argv)
	}
	launch := strings.Contains(string(argv), "incus launch images:debian/13 box:province-bake-")
	if !launch || !strings.Contains(string(argv), "--vm --project p1") || !strings.Contains(string(argv), "root,size=4GiB") {
		t.Fatalf("launch:\n%s", argv)
	}
}

// --packages bakes a recipe's apt packages in, so a recipe that lists
// them finds them installed; a name that is not a Debian package name is
// refused before anything is launched.
func TestBakePackages(t *testing.T) {
	_, steps := bakePayload(t, "--packages", "rsync git xz-utils")
	if !strings.Contains(steps, "apt_install rsync git xz-utils\n") {
		t.Errorf("steps do not install --packages:\n%s", steps)
	}
	i := strings.Index(steps, "apt_install rsync")
	if i < strings.Index(steps, "install_tailscale\n") || i > strings.Index(steps, "apt-get clean") {
		t.Errorf("--packages not installed between install_tailscale and the seal:\n%s", steps)
	}
	// One name per line (as yq prints a list) is the same list, never a
	// second command; a glob is a name, checked as written.
	if _, steps := bakePayload(t, "--packages", "rsync\ngit"); !strings.Contains(steps, "apt_install rsync git\n") || strings.Contains(steps, "\ngit\n") {
		t.Errorf("multi-line --packages:\n%s", steps)
	}
	if _, steps := bakePayload(t); strings.Contains(steps, "apt_install") {
		t.Errorf("steps install packages without --packages:\n%s", steps)
	}
	for _, bad := range []string{"rsync; rm -rf /", "*", "postgresql-16=16.4-1"} {
		cmd := exec.Command("bash", "incus-bake-image.sh", "--print-payload", "--packages", bad)
		cmd.Env = []string{"PATH=/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "--packages: "+strings.Fields(bad)[0]+" is not a package name") {
			t.Errorf("--packages %q accepted: err=%v\n%s", bad, err, out)
		}
	}
}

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
	if !strings.Contains(steps, "P_LOCALES=''") {
		t.Errorf("steps set locales without --locales:\n%s", steps)
	}
}

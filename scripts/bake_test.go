package scripts

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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
// drift) with its own install steps only: never a key or a join, and
// without --recipe never a user (TestBakeRecipePhase covers --recipe).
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
	if len(f) < 4 || !strings.HasPrefix(f[2], "box:province-bake-") || f[3] != "box:" || !strings.Contains(publish, "--project p1 --alias province/x --reuse --compression none") {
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

// bakeVarsOut is what the stub province prints for recipe bake-vars.
const bakeVarsOut = "P_USER=dev\nP_HOSTNAME=province-bake\nP_PACKAGES='git\njq'\nP_TOOLS=go@1.24\nP_DOTFILES=''\nP_RUN_N=0\n"

// bakeStubs writes a stub province (records its argv, prints bakeVarsOut,
// or fails with PROVINCE_FAIL set) and a stub incus (records each call's
// argv and stdin, numbered; fails the exec whose stdin runs the hook with
// FAIL_HOOK set) into a new directory, and returns it.
func bakeStubs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	province := `#!/usr/bin/env bash
echo "province $*" >>"$T/province-argv"
if [ -n "${PROVINCE_FAIL:-}" ]; then
  echo 'province: unknown recipe "web"' >&2
  exit 2
fi
printf '%s' "$VARS"
`
	incus := `#!/usr/bin/env bash
n=$(( $(cat "$T/n" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$T/n"
echo "$n incus $*" >>"$T/argv"
case "$1" in
exec)
  cat >"$T/stdin.$n"
  if [ -n "${FAIL_HOOK:-}" ] && grep -q 'pipefail ./script' "$T/stdin.$n"; then
    exit 1
  fi
  ;;
esac
exit 0
`
	for name, body := range map[string]string{"province": province, "incus": incus} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runBake(t *testing.T, dir string, env []string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"incus-bake-image.sh"}, args...)...)
	cmd.Env = append([]string{"PATH=" + dir + ":/usr/bin:/bin", "T=" + dir, "VARS=" + bakeVarsOut}, env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

// bakeCalls returns the stub incus calls, one argv line each, in order,
// and the stdin of call n.
func bakeCalls(t *testing.T, dir string) (calls []string, stdin func(n int) string) {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(dir, "argv"))
	calls = strings.Split(strings.TrimSpace(string(b)), "\n")
	return calls, func(n int) string {
		b, _ := os.ReadFile(filepath.Join(dir, "stdin."+strconv.Itoa(n)))
		return string(b)
	}
}

// With --recipe the payload installs, then runs the real recipe script
// with the recipe's bake-time variables and a bare user, then seals. The
// user gets no key and no sudo: bootstrap gives those at create.
func TestBakeRecipePhase(t *testing.T) {
	dir := bakeStubs(t)
	out, stderr, err := runBake(t, dir, nil, "--print-payload", "--recipe", "web", "--config", "/x/site.yaml")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "province-argv"))
	if string(argv) != "province --config /x/site.yaml recipe bake-vars web\n" {
		t.Fatalf("province called as %q", argv)
	}
	recipe, err := os.ReadFile(filepath.Join("..", "internal", "bootstrap", "recipe.sh"))
	if err != nil {
		t.Fatal(err)
	}
	order := []string{
		"# province bake: install",
		"# province bake steps",
		"install_tailscale\n",
		"# province bake: recipe\n",
		bakeVarsOut,
		`/usr/sbin/useradd -m -s /bin/bash "$P_USER"`,
		string(recipe),
		"# province bake: boot-cpus\n",
		"# province bake: seal\n",
		"rm -f /etc/ssh/ssh_host_",
	}
	rest := out
	for _, want := range order {
		_, after, ok := strings.Cut(rest, want)
		if !ok {
			t.Fatalf("payload lacks %q after the previous step, or out of order:\n%s", want, out)
		}
		rest = after
	}
	if !strings.HasSuffix(string(recipe), "\nmain \"$@\" </dev/null\n") {
		t.Fatal("recipe.sh no longer ends with its main line")
	}
	_, steps, _ := strings.Cut(out, "\n# province bake steps\n")
	for _, never := range []string{"setup_user", "authorized_keys", "sudoers", "P_RUN_0=", "join_tailnet", "./script"} {
		if strings.Contains(steps, never) {
			t.Errorf("bake steps carry %s:\n%s", never, steps)
		}
	}
	// Without --recipe there is no recipe phase and no province call.
	dir = bakeStubs(t)
	out, stderr, err = runBake(t, dir, nil, "--print-payload")
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if strings.Contains(out, "# province bake: recipe") || strings.Contains(out, "/usr/sbin/useradd") {
		t.Errorf("payload without --recipe has a recipe phase:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(dir, "province-argv")); err == nil {
		t.Error("province called without --recipe")
	}
}

// A recipe province refuses, or a missing hook or input file, stops the
// bake with exit 2 before a builder is launched.
func TestBakeRecipeRefusedBeforeLaunch(t *testing.T) {
	hook := filepath.Join(t.TempDir(), "warm.sh")
	if err := os.WriteFile(hook, []byte("true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		env  []string
		args []string
		want string
	}{
		{"province refuses", []string{"PROVINCE_FAIL=1"}, []string{"--recipe", "web"}, "recipe web"},
		{"missing script", nil, []string{"--script", "/nonexistent/warm.sh"}, "--script"},
		{"missing input", nil, []string{"--script", hook, "--input", "/nonexistent/pnpm-lock.yaml"}, "--input"},
		{"input without script", nil, []string{"--input", hook}, "--input"},
		{"input named like the hook", nil, []string{"--script", hook, "--input", filepath.Join(filepath.Dir(hook), "script")}, "--input"},
		{"config without recipe", nil, []string{"--config", "/x/site.yaml"}, "--config"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := bakeStubs(t)
			if c.name == "input named like the hook" {
				os.WriteFile(filepath.Join(filepath.Dir(hook), "script"), []byte("x"), 0o600)
			}
			_, stderr, err := runBake(t, dir, c.env, c.args...)
			var ee *exec.ExitError
			if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(stderr, c.want) {
				t.Fatalf("err %v, stderr:\n%s", err, stderr)
			}
			if b, _ := os.ReadFile(filepath.Join(dir, "argv")); strings.Contains(string(b), "launch") {
				t.Fatalf("a builder was launched:\n%s", b)
			}
		})
	}
}

// The hook and its inputs are streamed to a tmpfs directory in the
// builder, never to the image disk, and the hook runs as root after the
// recipe and before the seal, with the recipe's user in P_USER.
func TestBakeScriptPhase(t *testing.T) {
	dir := bakeStubs(t)
	src := t.TempDir()
	hook := filepath.Join(src, "warm-pnpm.sh")
	lock := filepath.Join(src, "pnpm-lock.yaml")
	os.WriteFile(hook, []byte("echo warming\n"), 0o600)
	os.WriteFile(lock, []byte("lockfileVersion: '9.0'\n"), 0o600)
	_, stderr, err := runBake(t, dir, nil, "--recipe", "web", "--script", hook, "--input", lock)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	calls, stdin := bakeCalls(t, dir)
	find := func(pred func(argv, in string) bool) int {
		for _, c := range calls {
			num, argv, _ := strings.Cut(c, " ")
			n, _ := strconv.Atoi(num)
			if pred(argv, stdin(n)) {
				return n
			}
		}
		return -1
	}
	recipe := find(func(_, in string) bool { return strings.HasPrefix(in, "# province bake: recipe\n") })
	copyHook := find(func(argv, in string) bool {
		return strings.Contains(argv, "/run/province-bake") && strings.HasSuffix(argv, " sh script") && in == "echo warming\n"
	})
	copyLock := find(func(argv, in string) bool {
		return strings.Contains(argv, "/run/province-bake") && strings.HasSuffix(argv, " sh pnpm-lock.yaml") && in == "lockfileVersion: '9.0'\n"
	})
	run := find(func(_, in string) bool { return strings.Contains(in, "bash -euo pipefail ./script </dev/null") })
	seal := find(func(_, in string) bool { return strings.HasPrefix(in, "# province bake: seal\n") })
	publish := find(func(argv, _ string) bool { return strings.HasPrefix(argv, "incus publish ") })
	if recipe < 0 || copyHook < 0 || copyLock < 0 || run < 0 || seal < 0 || publish < 0 {
		t.Fatalf("recipe %d, copies %d %d, hook %d, seal %d, publish %d; calls:\n%s",
			recipe, copyHook, copyLock, run, seal, publish, strings.Join(calls, "\n"))
	}
	if !(recipe < copyHook && copyHook < run && copyLock < run && run < seal && seal < publish) {
		t.Fatalf("out of order: recipe %d, copies %d %d, hook %d, seal %d, publish %d", recipe, copyHook, copyLock, run, seal, publish)
	}
	in := stdin(run)
	for _, want := range []string{bakeVarsOut, "export P_USER P_HOSTNAME", "cd /run/province-bake"} {
		if !strings.Contains(in, want) {
			t.Errorf("hook payload lacks %q:\n%s", want, in)
		}
	}
	if !strings.Contains(stdin(seal), "rm -rf /run/province-bake") {
		t.Errorf("seal does not remove the hook directory:\n%s", stdin(seal))
	}
}

// A failing hook publishes nothing (the old alias stays) and deletes the
// builder.
func TestBakeFailedPhaseDoesNotPublish(t *testing.T) {
	dir := bakeStubs(t)
	hook := filepath.Join(t.TempDir(), "warm.sh")
	os.WriteFile(hook, []byte("false\n"), 0o600)
	_, _, err := runBake(t, dir, []string{"FAIL_HOOK=1"}, "--recipe", "web", "--script", hook)
	if err == nil {
		t.Fatal("a failing hook did not fail the bake")
	}
	calls, _ := bakeCalls(t, dir)
	all := strings.Join(calls, "\n")
	if strings.Contains(all, "incus publish") {
		t.Fatalf("published after a failed hook:\n%s", all)
	}
	if !strings.Contains(all, "incus delete --force local:province-bake-") {
		t.Fatalf("builder not deleted:\n%s", all)
	}
}

// A bootstrap.sh that no longer ends with its main line is refused before
// a builder is launched, not inside the first exec.
func TestBakeBootstrapMainLineCheckedBeforeLaunch(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"scripts", "internal/bootstrap"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script, err := os.ReadFile("incus-bake-image.sh")
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "scripts", "incus-bake-image.sh"), script, 0o644)
	os.WriteFile(filepath.Join(root, "internal", "bootstrap", "bootstrap.sh"), []byte("#!/usr/bin/env bash\nmain\n"), 0o644)
	dir := bakeStubs(t)
	cmd := exec.Command("bash", filepath.Join(root, "scripts", "incus-bake-image.sh"))
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "T=" + dir}
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 || !strings.Contains(string(out), "no longer ends with its main line") {
		t.Fatalf("err %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "argv")); strings.Contains(string(b), "launch") {
		t.Fatalf("a builder was launched:\n%s", b)
	}
}

// Every image boots on CPU 0 alone and brings its other vCPUs online once
// the incus agent is up (internal/bake/boot-cpus.sh, verbatim), right
// before the seal, with or without a recipe.
func TestBakeBootCPUsPhase(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "internal", "bake", "boot-cpus.sh"))
	if err != nil {
		t.Fatal(err)
	}
	head, steps := bakePayload(t)
	out := head + "\n# province bake steps\n" + steps
	before, seal, ok := strings.Cut(out, "# province bake: seal\n")
	if !ok || !strings.HasSuffix(before, string(src)) {
		t.Fatalf("payload does not run boot-cpus.sh right before the seal:\n%s", out)
	}
	if strings.Contains(seal, "maxcpus") {
		t.Error("the seal touches the boot CPUs")
	}
}

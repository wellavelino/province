package bake

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
)

func spec() Spec {
	return Spec{
		Base: "images:debian/13", Recipe: "web", User: "dev",
		Content: config.Recipe{Packages: []string{"git", "jq"}, Tools: map[string]string{"node": "22.12.0", "pnpm": "9.15.0"}},
		Locales: []string{"en_US.UTF-8"},
	}
}

func hashOf(t *testing.T, s Spec) string {
	t.Helper()
	h, err := s.Hash()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// The same recipe content gives the same hash, however it is written;
// whatever reaches the image changes it.
func TestHashStableAndChangeDetection(t *testing.T) {
	base := hashOf(t, spec())
	if len(base) != 64 || base != hashOf(t, spec()) {
		t.Fatalf("hash %q is not a stable sha256", base)
	}
	same := spec()
	same.Content.Tools = map[string]string{"pnpm": "9.15.0", "node": "22.12.0"}
	same.Content.Dotfiles = "https://example.com/dots.git" // never baked
	same.Content.Run = []string{"systemctl enable foo"}    // never baked
	if hashOf(t, same) != base {
		t.Error("tool order, dotfiles or run commands changed the hash")
	}
	changes := map[string]func(*Spec){
		"package added":    func(s *Spec) { s.Content.Packages = append(s.Content.Packages, "rsync") },
		"package pinned":   func(s *Spec) { s.Content.Packages = []string{"git=1:2.47-1", "jq"} },
		"tool version":     func(s *Spec) { s.Content.Tools = map[string]string{"node": "22.13.0", "pnpm": "9.15.0"} },
		"base":             func(s *Spec) { s.Base = "images:debian/12" },
		"base fingerprint": func(s *Spec) { s.BaseFingerprint = "abc123" },
		"kind lxc":         func(s *Spec) { s.Kind = "lxc" },
		"disk":             func(s *Spec) { s.DiskGiB = 10 },
		"user":             func(s *Spec) { s.User = "ops" },
		"locales":          func(s *Spec) { s.Locales = []string{"en_US.UTF-8", "pt_BR.UTF-8"} },
		"docker":           func(s *Spec) { s.Docker = true },
	}
	for name, change := range changes {
		s := spec()
		change(&s)
		if hashOf(t, s) == base {
			t.Errorf("%s: hash unchanged", name)
		}
	}
	// The recipe's name is in the alias, not the hash: two names for one
	// content bake one image each, but the content alone decides reuse.
	s := spec()
	s.Recipe = "api"
	if hashOf(t, s) != base {
		t.Error("recipe name changed the hash")
	}
}

func TestAliasAndParse(t *testing.T) {
	a, err := spec().Alias()
	if err != nil {
		t.Fatal(err)
	}
	h := hashOf(t, spec())
	if a != "province/auto/web-"+h[:12] {
		t.Fatalf("alias = %q", a)
	}
	r, short, ok := ParseAlias(a)
	if !ok || r != "web" || short != h[:12] {
		t.Fatalf("ParseAlias(%q) = %q %q %v", a, r, short, ok)
	}
	for _, bad := range []string{"province/debian-13", "province/auto/web", "province/auto/-0123456789ab", "province/auto/web-0123", "province/auto/web-0123456789AB", "other/auto/web-0123456789ab"} {
		if _, _, ok := ParseAlias(bad); ok {
			t.Errorf("ParseAlias(%q) ok", bad)
		}
	}
	if r, _, ok := ParseAlias("province/auto/my-app-0123456789ab"); !ok || r != "my-app" {
		t.Errorf("recipe with a dash: %q %v", r, ok)
	}
}

// What the builder runs carries no secret and no tailnet join, and the
// seal removes what would make clones share an identity.
func TestPayloadsNoSecrets(t *testing.T) {
	t.Setenv("TS_AUTHKEY", "tskey-auth-SENTINEL")
	t.Setenv("TS_API_KEY", "tskey-api-SENTINEL")
	ph, err := spec().Phases()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	all := ""
	for _, p := range ph {
		names = append(names, p.Name)
		all += string(p.Script)
	}
	if !slices.Equal(names, []string{"install", "recipe", "boot-cpus", "seal"}) {
		t.Fatalf("phases = %q", names)
	}
	if strings.Contains(all, "SENTINEL") || strings.Contains(all, "tskey") {
		t.Error("a payload carries a Tailscale key")
	}
	install, recipe, seal := string(ph[0].Script), string(ph[1].Script), string(ph[3].Script)
	steps := install[strings.Index(install, "# province bake steps"):]
	for _, never := range []string{"join_tailnet", "setup_user", "tailscale up", "TS_AUTHKEY="} {
		if strings.Contains(steps, never) {
			t.Errorf("install steps call %s", never)
		}
	}
	if strings.Contains(install, "\nmain \"$@\"") {
		t.Error("install runs bootstrap's main")
	}
	if !strings.Contains(recipe, "P_USER=dev\n") || !strings.Contains(recipe, "P_DOTFILES=''\n") || !strings.Contains(recipe, "P_RUN_N=0\n") {
		t.Errorf("recipe phase:\n%.300s", recipe)
	}
	for _, want := range []string{"tailscale ip -4", "refusing to seal", "rm -rf /var/lib/tailscale/*", "rm -f /etc/ssh/ssh_host_*", ": >/etc/machine-id", "rm -rf /var/lib/apt/lists/*"} {
		if !strings.Contains(seal, want) {
			t.Errorf("seal lacks %q", want)
		}
	}
	s := spec()
	s.Docker = true
	ph, _ = s.Phases()
	if !strings.Contains(string(ph[0].Script), "docker_package\nsystemctl disable --now docker.service docker.socket containerd.service\n") {
		t.Error("docker spec does not bake docker disabled")
	}
}

func TestLaunchRef(t *testing.T) {
	for img, want := range map[string]string{
		"images:debian/13":   "images:debian/13",
		"province/debian-13": "box:province/debian-13",
	} {
		if got := LaunchRef("box", img); got != want {
			t.Errorf("LaunchRef(box, %q) = %q, want %q", img, got, want)
		}
	}
}

func builder(f *incustest.Fake) Builder {
	now := time.Unix(0, 0)
	return Builder{
		C:     f,
		Logf:  func(string, ...any) {},
		Now:   func() time.Time { return now },
		Sleep: func(context.Context, time.Duration) error { now = now.Add(time.Second); return nil },
		Name:  "province-bake-test",
		// The host's pool and network: a project whose default profile
		// has no root disk or NIC still gets them.
		Pool:    "fast",
		Network: "lan",
	}
}

func TestBuildPublishesAndDeletesBuilder(t *testing.T) {
	f := &incustest.Fake{Name: "box"}
	pings := 0
	f.Fail = func(call string) error {
		if call == "box Exec province-bake-test true" {
			if pings++; pings < 3 {
				return errors.New("agent not ready")
			}
		}
		return nil
	}
	s := spec()
	s.Remote = "box"
	if err := builder(f).Build(context.Background(), s, "province/auto/web-0123456789ab"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"box LaunchVM images:debian/13 province-bake-test 4 fast lan",
		"box Exec province-bake-test true", "box Exec province-bake-test true", "box Exec province-bake-test true",
		"box Exec province-bake-test bash -s", "box Exec province-bake-test bash -s", "box Exec province-bake-test bash -s",
		"box Exec province-bake-test bash -s",
		"box Stop province-bake-test",
		"box Publish province-bake-test province/auto/web-0123456789ab",
		"box DeleteInstance province-bake-test",
	}
	if got := f.Calls(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if in := f.ExecStdins(); len(in) != 4 || !strings.HasPrefix(in[1], "# province bake: recipe") || !strings.HasPrefix(in[2], "# province bake: boot-cpus") {
		t.Fatalf("stdins = %d", len(in))
	}
}

// A failed phase publishes nothing, and the builder is deleted even when
// the command's context is gone.
func TestBuildFailurePublishesNothing(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{{"recipe fails", false}, {"canceled", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := &incustest.Fake{Name: "box"}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			execs := 0
			f.Fail = func(call string) error {
				if call == "box Exec province-bake-test bash -s" {
					if execs++; execs == 2 {
						if tc.cancel {
							cancel()
							return context.Canceled
						}
						return errors.New("apt failed")
					}
				}
				return nil
			}
			err := builder(f).Build(ctx, spec(), "province/auto/web-0123456789ab")
			if err == nil || !strings.Contains(err.Error(), "recipe") {
				t.Fatalf("err = %v", err)
			}
			calls := f.Calls()
			if slices.ContainsFunc(calls, func(c string) bool { return strings.Contains(c, "Publish") }) {
				t.Fatalf("published after a failure: %q", calls)
			}
			if calls[len(calls)-1] != "box DeleteInstance province-bake-test" {
				t.Fatalf("builder not deleted: %q", calls)
			}
		})
	}
}

func TestBuildAgentTimeout(t *testing.T) {
	f := &incustest.Fake{Name: "box", Fail: func(call string) error {
		if strings.HasSuffix(call, " true") {
			return errors.New("no agent")
		}
		return nil
	}}
	err := builder(f).Build(context.Background(), spec(), "province/auto/web-0123456789ab")
	if err == nil || !strings.Contains(err.Error(), "agent") {
		t.Fatalf("err = %v", err)
	}
	if c := f.Calls(); c[len(c)-1] != "box DeleteInstance province-bake-test" {
		t.Fatalf("builder not deleted: %q", c)
	}
}

func img(fp string, aliases ...string) incus.Image {
	return incus.Image{Fingerprint: fp, Aliases: aliases}
}

// Prune touches only province/auto/ aliases whose hash is not current,
// and deletes an image only when every alias it has is such a one.
func TestStale(t *testing.T) {
	cur := "province/auto/web-aaaaaaaaaaaa"
	images := []incus.Image{
		img("f1", cur),
		img("f2", "province/auto/web-bbbbbbbbbbbb"),
		img("f3", "province/debian-13"),
		img("f4", "province/auto/old-cccccccccccc", "mine"),
		img("f5"),
		img("f6", "province/auto/notahash"),
		// Recipe web renamed api, same content: same hash, but no create
		// uses the web alias any more.
		img("f7", "province/auto/web-eeeeeeeeeeee"),
	}
	got := Stale(images, map[string]bool{cur: true, "province/auto/api-eeeeeeeeeeee": true})
	want := []Removal{
		{Alias: "province/auto/web-bbbbbbbbbbbb", Fingerprint: "f2", DeleteImage: true},
		{Alias: "province/auto/old-cccccccccccc", Fingerprint: "f4", DeleteImage: false},
		{Alias: "province/auto/web-eeeeeeeeeeee", Fingerprint: "f7", DeleteImage: true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("Stale = %+v, want %+v", got, want)
	}
	if !HasAlias(images, cur) || HasAlias(images, "province/auto/web-dddddddddddd") {
		t.Error("HasAlias")
	}
}

// A launch that fails (a wrong image:) reports that, not a builder to
// delete by hand.
func TestBuildLaunchFailure(t *testing.T) {
	f := &incustest.Fake{Name: "box", Fail: func(call string) error {
		if strings.Contains(call, "LaunchVM") || strings.Contains(call, "DeleteInstance") {
			return errors.New("not found")
		}
		return nil
	}}
	err := builder(f).Build(context.Background(), spec(), "province/auto/web-0123456789ab")
	if err == nil || !strings.Contains(err.Error(), "launch builder") || strings.Contains(err.Error(), "delete builder") {
		t.Fatalf("err = %v", err)
	}
}

// The seal leaves no host keys, so every clone makes its own: a oneshot
// unit, enabled for ssh, generates them at first boot before ssh starts,
// so ssh does not fail at boot and bootstrap has nothing to generate.
func TestSealMakesHostKeysAtBoot(t *testing.T) {
	ph, err := spec().Phases()
	if err != nil {
		t.Fatal(err)
	}
	seal := string(ph[3].Script)
	head := "cat >/etc/systemd/system/province-ssh-hostkeys.service <<'UNIT'\n"
	_, rest, ok := strings.Cut(seal, head)
	if !ok {
		t.Fatalf("seal does not write the unit:\n%s", seal)
	}
	unit, _, ok := strings.Cut(rest, "\nUNIT\n")
	if !ok {
		t.Fatal("unit heredoc not closed")
	}
	key := ""
	for _, l := range strings.Split(string(bootstrap.Script()), "\n") {
		if v, ok := strings.CutPrefix(l, "SSH_HOST_KEY="); ok {
			key = v
		}
	}
	if key == "" {
		t.Fatal("bootstrap.sh has no SSH_HOST_KEY")
	}
	for _, want := range []string{
		"ConditionPathExists=!" + key,
		"Before=ssh.service sshd@.service",
		"Type=oneshot",
		"RemainAfterExit=yes",
		`ExecStart=/usr/bin/ssh-keygen -t ed25519 -f /etc/ssh/ssh_host_ed25519_key -N ""`,
		"WantedBy=ssh.service ssh.socket",
	} {
		if !slices.Contains(strings.Split(unit, "\n"), want) {
			t.Errorf("unit lacks %q:\n%s", want, unit)
		}
	}
	if !strings.Contains(seal, "\nsystemctl enable province-ssh-hostkeys.service\n") {
		t.Error("seal does not enable the unit")
	}
}

// The image boots on CPU 0 alone (maxcpus=1 on the kernel command line)
// and a unit pulled in by incus-agent.service, ordered after it, brings
// the other vCPUs online: a VM with more than one vCPU boots about twice
// as slowly on a nested-KVM host. With one vCPU there is nothing to
// bring online. An image without update-grub gets neither.
func TestBootCPUsPhase(t *testing.T) {
	ph, err := spec().Phases()
	if err != nil {
		t.Fatal(err)
	}
	p := ph[2]
	s := string(p.Script)
	if p.Name != "boot-cpus" || !strings.HasPrefix(s, "# province bake: boot-cpus\n") {
		t.Fatalf("phase 2 = %s:\n%s", p.Name, s)
	}
	for _, want := range []string{
		`GRUB_CMDLINE_LINUX_DEFAULT="$GRUB_CMDLINE_LINUX_DEFAULT maxcpus=1"`,
		"update-grub", "command -v update-grub",
		"After=incus-agent.service", "WantedBy=incus-agent.service", "DefaultDependencies=no",
		"systemctl enable province-cpus-online.service",
		"/sys/devices/system/cpu/cpu[0-9]*/online",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("boot-cpus lacks %q:\n%s", want, s)
		}
	}
	// Pulled in by multi-user.target as well, it ran before the agent and
	// the boot was as slow as with every vCPU online.
	if strings.Contains(s, "multi-user.target") {
		t.Errorf("boot-cpus is wanted by multi-user.target:\n%s", s)
	}
}

func TestContainerBakeSkipsBootCPUsAndLaunchesContainer(t *testing.T) {
	f := &incustest.Fake{Name: "box"}
	s := spec()
	s.Kind = "lxc"
	s.Remote = "box"
	s.DiskGiB = 8
	ph, err := s.Phases()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, p := range ph {
		names = append(names, p.Name)
	}
	if !slices.Equal(names, []string{"install", "recipe", "seal"}) {
		t.Fatalf("lxc phases = %q, want install recipe seal", names)
	}
	if !strings.Contains(string(ph[0].Script), "P_TUN=userspace\n") {
		t.Fatalf("lxc install does not default P_TUN=userspace")
	}
	if err := builder(f).Build(context.Background(), s, "province/auto/web-0123456789ab"); err != nil {
		t.Fatal(err)
	}
	calls := f.Calls()
	if calls[0] != "box LaunchContainer images:debian/13 province-bake-test 8 fast lan" {
		t.Fatalf("launch = %q", calls[0])
	}
}

func TestBuildWithScriptAndInputs(t *testing.T) {
	tmp := t.TempDir()
	hook := filepath.Join(tmp, "warm.sh")
	lock := filepath.Join(tmp, "go.sum")
	if err := os.WriteFile(hook, []byte("echo warming\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("mod v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	f := &incustest.Fake{Name: "box"}
	s := Spec{Base: "images:debian/13", Remote: "box", User: "dev", Locales: []string{"en_US.UTF-8"}, ScriptPath: hook, Inputs: []string{lock}}
	if err := builder(f).Build(context.Background(), s, "province/custom"); err != nil {
		t.Fatal(err)
	}
	// No recipe phase when Recipe and packages/tools are empty; install, copy hook + input, script, boot-cpus, seal.
	stdins := f.ExecStdins()
	if len(stdins) != 6 || !strings.HasPrefix(stdins[0], "# province bake: install") ||
		stdins[1] != "echo warming\n" || stdins[2] != "mod v1\n" ||
		!strings.HasPrefix(stdins[3], "# province bake: script") ||
		!strings.HasPrefix(stdins[4], "# province bake: boot-cpus") ||
		!strings.HasPrefix(stdins[5], "# province bake: seal") {
		t.Fatalf("stdins (%d) = %q", len(stdins), stdins)
	}

	// Refusals before launching anything.
	f2 := &incustest.Fake{Name: "box"}
	bad := Spec{Base: "images:debian/13", Remote: "box", Inputs: []string{lock}}
	if err := builder(f2).Build(context.Background(), bad, "province/custom"); err == nil || len(f2.Calls()) != 0 {
		t.Fatalf("input without script: err=%v calls=%v", err, f2.Calls())
	}
	dup := Spec{Base: "images:debian/13", Remote: "box", ScriptPath: hook, Inputs: []string{lock, lock}}
	if err := builder(f2).Build(context.Background(), dup, "province/custom"); err == nil || len(f2.Calls()) != 0 {
		t.Fatalf("dup input: err=%v calls=%v", err, f2.Calls())
	}
}

func TestResolveBaseFingerprint(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	imgs := []incus.Image{
		{Fingerprint: "local-vm", Type: incus.TypeVM, Aliases: []string{"province/debian-13"}},
		{Fingerprint: "local-ct", Type: incus.TypeContainer, Aliases: []string{"province/debian-13"}},
		{Fingerprint: "cached-old", Type: incus.TypeVM, Cached: true, UpdateSourceAlias: "debian/13", CreatedAt: t1},
		{Fingerprint: "cached-new", Type: incus.TypeVM, Cached: true, UpdateSourceAlias: "debian/13", CreatedAt: t2},
		{Fingerprint: "cached-ct", Type: incus.TypeContainer, Cached: true, UpdateSourceAlias: "debian/13", CreatedAt: t2},
	}
	if got := ResolveBaseFingerprint(imgs, "province/debian-13", true); got != "local-vm" {
		t.Errorf("local vm = %q", got)
	}
	if got := ResolveBaseFingerprint(imgs, "province/debian-13", false); got != "local-ct" {
		t.Errorf("local ct = %q", got)
	}
	if got := ResolveBaseFingerprint(imgs, "images:debian/13", true); got != "cached-new" {
		t.Errorf("cached vm = %q", got)
	}
	if got := ResolveBaseFingerprint(imgs, "images:debian/13", false); got != "cached-ct" {
		t.Errorf("cached ct = %q", got)
	}
	if got := ResolveBaseFingerprint(imgs, "images:ubuntu/24.04", true); got != "" {
		t.Errorf("missing = %q", got)
	}
}

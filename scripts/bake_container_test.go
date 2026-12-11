//go:build integration

package scripts

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/sshx"
)

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAEIDxYdJCsyOUBHTlVcY2pxeH+GjZSboqmwt77FzNPa dev@laptop"

// TestBakedRecipeInDebianContainer runs the bake's recipe phase, as
// --print-payload prints it with the real province binary, in a real
// Debian 13 container with no user, then what env create runs on a guest
// from that image: bootstrap's setup_user and the full recipe, dotfiles
// and run commands included. The tools baked in must be the ones the env
// uses, not installed again. It needs Docker and network access, so it
// only builds with -tags integration (CI runs it).
//
//	go test -tags integration -run TestBakedRecipeInDebianContainer -v -timeout 20m ./scripts/
func TestBakedRecipeInDebianContainer(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatal("the integration test needs docker on PATH")
	}
	tmp := t.TempDir()
	bin := filepath.Join(tmp, "province")
	if out, err := exec.Command("go", "build", "-o", bin, "../cmd/province").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	key := filepath.Join(tmp, "id.pub")
	if err := os.WriteFile(key, []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	site := filepath.Join(tmp, "site.yaml")
	if err := os.WriteFile(site, []byte(fmt.Sprintf(`state_dir: %s
user: dev
ssh_public_keys: [%s]
tailscale: { tag: "tag:dev" }
hosts:
  - { name: local, backend: incus, remote: local }
recipes:
  base:
    packages: [git]
  web:
    include: [base]
    packages: [jq]
    tools: { go: "1.24" }
    dotfiles: https://example.invalid/dotfiles
    run: ['echo "$P_USER@$P_HOSTNAME" > /root/recipe-ran']
`, filepath.Join(tmp, "state"), key)), 0o600); err != nil {
		t.Fatal(err)
	}

	// A hook and its input, as the owner's would be: the hook runs after
	// the recipe (go is on the user's shims), from the tmpfs directory.
	hook := filepath.Join(tmp, "warm.sh")
	lock := filepath.Join(tmp, "go.sum")
	if err := os.WriteFile(hook, []byte(`home=$(getent passwd "$P_USER" | cut -d: -f6)
test "$PWD" = /run/province-bake
stat -c '%a %U' script go.sum >/root/hook-files
sudo -u "$P_USER" -H env PATH="$home/.local/share/mise/shims:$PATH" go version >"$home/warm-ok"
cat go.sum >>"$home/warm-ok"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(lock, []byte("example.com/m v1.0.0 h1:x\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	name := fmt.Sprintf("province-bake-test-%d", os.Getpid())
	if out, err := exec.Command("docker", "run", "-d", "--name", name, "debian:13", "sleep", "infinity").CombinedOutput(); err != nil {
		t.Fatalf("docker run: %v: %s", err, out)
	}
	t.Cleanup(func() { exec.Command("docker", "rm", "-f", name).Run() })
	sh := func(script string) (string, error) {
		cmd := exec.Command("docker", "exec", "-i", name, "bash", "-s")
		cmd.Stdin = strings.NewReader(script)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	must := func(what, script string) string {
		t.Helper()
		out, err := sh(script)
		if err != nil {
			t.Fatalf("%s: %v\n%s", what, err, out)
		}
		return out
	}

	// What the bake's install phase leaves for the recipe: bootstrap's
	// base packages, and no user.
	must("install", `set -euo pipefail
export DEBIAN_FRONTEND=noninteractive
apt-get update -q
apt-get install -y -q curl ca-certificates sudo openssh-server
! id -u dev 2>/dev/null
`)
	// The real `province image bake` command, with a stub incus that answers
	// preflight queries and routes the recipe phase, hook file copies, and
	// script phase into the Docker container (skipping install/seal/publish,
	// which need systemd/Incus).
	stubs := t.TempDir()
	incus := `#!/usr/bin/env bash
case "$1" in
query)
  case "$2" in
  *"/1.0"|*"/1.0?"*) printf '{"environment":{"driver":"lxc | qemu"}}\n' ;;
  *"/1.0/storage-pools"*) printf '[{"name":"default"}]\n' ;;
  *"/1.0/images"*) printf '[]\n' ;;
  *) printf '{}\n' ;;
  esac ;;
exec)
  while [ "$1" != -- ]; do shift; done
  shift
  case "$1" in
  sh) exec docker exec -i "$C" "$@" ;;
  bash)
    payload=$(cat)
    case "$payload" in
    "# province bake: recipe"* | "# province bake: script"*) printf '%s\n' "$payload" | docker exec -i "$C" bash -s ;;
    esac ;;
  esac ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(stubs, "incus"), []byte(incus), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "--config", site, "image", "bake", "--recipe", "web", "--script", hook, "--input", lock)
	cmd.Env = append(os.Environ(), "C="+name, "INCUS_SOCKET="+filepath.Join(stubs, "no-socket"), "PATH="+stubs+":"+os.Getenv("PATH"))
	bake, err := cmd.CombinedOutput()
	t.Logf("bake:\n%s", bake)
	if err != nil {
		t.Fatalf("bake: %v", err)
	}

	baked := []struct{ what, script, want string }{
		{"user created bare: no key", `test ! -e /home/dev/.ssh/authorized_keys && echo none`, "none"},
		{"user created bare: no sudoers", `test ! -e /etc/sudoers.d/90-province-dev && echo none`, "none"},
		{"no dotfiles baked", `test ! -e /home/dev/.dotfiles && echo none`, "none"},
		{"no run command baked", `test ! -e /root/recipe-ran && echo none`, "none"},
		{"package baked", `dpkg-query -W -f='${Status}' jq`, "install ok installed"},
		{"hook files copied root-only", `cat /root/hook-files`, "600 root\n600 root"},
		{"hook ran after the recipe, with its input", `cat /home/dev/warm-ok`, "go1.24"},
		{"hook saw its input", `cat /home/dev/warm-ok`, "example.com/m v1.0.0 h1:x"},
	}
	for _, c := range baked {
		if out, err := sh("set -euo pipefail\n" + c.script + "\n"); err != nil || !strings.Contains(out, c.want) {
			t.Errorf("%s: want %q, got %q (err %v)", c.what, c.want, strings.TrimSpace(out), err)
		}
	}
	goStamp := `sudo -u dev -H bash -c 'stat -c "%i %Y" "$(/usr/local/bin/mise where go)"'`
	before := strings.TrimSpace(must("go before create", goStamp))

	// env create on a guest from the image: bootstrap's setup_user for the
	// existing user, then the full recipe. The dotfiles come from a local
	// repo, made now that the user exists.
	boot := strings.TrimSuffix(string(bootstrap.Script()), "main \"$@\" </dev/null\n")
	must("setup_user", fmt.Sprintf("%s\nP_USER=dev\nP_KEYS=%s\nsetup_user </dev/null\n", boot, sshx.Quote(testKey)))
	must("dotfiles repo", `set -euo pipefail
sudo -u dev -H bash -euc '
  mkdir "$HOME/dotfiles-src" && cd "$HOME/dotfiles-src"
  git init -q -b main
  printf "%s\n" "#!/bin/sh" "echo ran >> \"\$HOME/.dotfiles-installed\"" > install.sh
  git add install.sh
  git -c user.name=test -c user.email=test@example.com commit -qm init
'
`)
	c, err := config.Load(site)
	if err != nil {
		t.Fatal(err)
	}
	r, err := c.ResolveRecipe("web")
	if err != nil {
		t.Fatal(err)
	}
	r.Dotfiles = "file:///home/dev/dotfiles-src" // the site config takes https only
	payload, err := bootstrap.RecipePayload(bootstrap.RecipeParams{User: "dev", Hostname: "api", Recipe: r})
	if err != nil {
		t.Fatal(err)
	}
	create := must("recipe at create", string(payload))
	t.Logf("recipe at create:\n%s", create)
	if strings.Contains(create, "installing packages:") {
		t.Errorf("the recipe at create installed packages the image has:\n%s", create)
	}
	if strings.Contains(create, "installing mise") {
		t.Errorf("the recipe at create installed mise again:\n%s", create)
	}
	if after := strings.TrimSpace(must("go after create", goStamp)); after != before {
		t.Errorf("go was installed again at create: inode and mtime %q, then %q", before, after)
	}

	checks := []struct{ what, script, want string }{
		{"tool on PATH over ssh", `sudo -u dev env -i HOME=/home/dev USER=dev SSH_CLIENT='192.0.2.1 1 22' /bin/bash -c 'go version'`, "go1.24"},
		{"shims line added once", `grep -c 'province: mise tools' /home/dev/.bashrc`, "1"},
		{"key added at create", `cat /home/dev/.ssh/authorized_keys`, testKey},
		{"sudo added at create", `sudo -u dev sudo -n true && echo ok`, "ok"},
		{"dotfiles at create", `wc -l < /home/dev/.dotfiles-installed`, "1"},
		{"run command at create", `cat /root/recipe-ran`, "dev@api"},
	}
	for _, c := range checks {
		if out, err := sh("set -euo pipefail\n" + c.script + "\n"); err != nil || !strings.Contains(out, c.want) {
			t.Errorf("%s: want %q, got %q (err %v)", c.what, c.want, strings.TrimSpace(out), err)
		}
	}
}

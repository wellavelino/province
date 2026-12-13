package cli

import (
	"os"
	"strings"
	"testing"
)

// withRecipes appends recipes to the world's site config: web includes
// base, and has dotfiles and a run command that a bake must drop.
func withRecipes(t *testing.T, w *world) {
	t.Helper()
	f, err := os.OpenFile(w.cfgPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	_, err = f.WriteString(`recipes:
  base:
    packages: [git, rsync]
    tools: { go: "1.24" }
  web:
    include: [base]
    packages: [jq, git]
    tools: { node: "22" }
    dotfiles: https://github.com/you/dotfiles
    run: ["systemctl enable --now web"]
`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestRecipeBakeVars(t *testing.T) {
	w := newWorld(t)
	withRecipes(t, w)
	o := w.run("recipe", "bake-vars", "web")
	want := "P_USER=dev\nP_HOSTNAME=province-bake\nP_PACKAGES='git\nrsync\njq'\nP_TOOLS='go@1.24\nnode@22'\nP_DOTFILES=''\nP_RUN_N=0\n"
	if o.code != 0 || o.stdout != want {
		t.Fatalf("code %d\nstdout:\n%s\nwant:\n%s\nstderr: %s", o.code, o.stdout, want, o.stderr)
	}
	if w.calls() != 0 || len(w.tofuOpts) != 0 {
		t.Fatalf("bake-vars touched a host or tofu: %d calls, tofu %v", w.calls(), w.tofuOpts)
	}
}

func TestRecipeBakeVarsJSON(t *testing.T) {
	w := newWorld(t)
	withRecipes(t, w)
	o := w.run("--json", "recipe", "bake-vars", "web")
	var got struct {
		Recipe   string
		User     string
		Packages []string
		Tools    []string
	}
	decodeOne(t, o.stdout, &got)
	if o.code != 0 || got.Recipe != "web" || got.User != "dev" ||
		strings.Join(got.Packages, " ") != "git rsync jq" || strings.Join(got.Tools, " ") != "go@1.24 node@22" {
		t.Fatalf("code %d: %+v\n%s", o.code, got, o.stderr)
	}
	for _, never := range []string{"dotfiles", "run", "github.com/you"} {
		if strings.Contains(o.stdout, never) {
			t.Errorf("JSON carries %q:\n%s", never, o.stdout)
		}
	}
	if w.calls() != 0 {
		t.Fatalf("bake-vars touched a host: %d calls", w.calls())
	}
}

func TestRecipeBakeVarsUnknownRecipe(t *testing.T) {
	w := newWorld(t)
	withRecipes(t, w)
	o := w.run("--json", "recipe", "bake-vars", "nope")
	if o.code != 2 || !strings.Contains(o.stdout, "refused") || !strings.Contains(o.stdout, "nope") {
		t.Fatalf("code %d\nstdout: %s\nstderr: %s", o.code, o.stdout, o.stderr)
	}
	o = w.run("recipe", "bake-vars")
	if o.code != 2 {
		t.Fatalf("no recipe name: code %d %s", o.code, o.stderr)
	}
	if w.calls() != 0 {
		t.Fatalf("bake-vars touched a host: %d calls", w.calls())
	}
}

// An image is tied to the user its tools belong to, so a bake needs the
// site's user: spelled out, not taken from whoever runs province.
func TestRecipeBakeVarsNeedsSiteUser(t *testing.T) {
	w := newWorld(t)
	withRecipes(t, w)
	b, err := os.ReadFile(w.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.cfgPath, []byte(strings.Replace(string(b), "user: dev\n", "", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	o := w.run("recipe", "bake-vars", "web")
	if o.code != 2 || o.stdout != "" || !strings.Contains(o.stderr, "set user:") {
		t.Fatalf("code %d\nstdout: %s\nstderr: %s", o.code, o.stdout, o.stderr)
	}
}

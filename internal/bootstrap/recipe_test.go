package bootstrap

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/config"
)

func TestRecipePayloadIsAssignmentsThenScript(t *testing.T) {
	p, err := RecipePayload(RecipeParams{User: "dev", Hostname: "api", Recipe: config.Recipe{
		Packages: []string{"git", "tmux"},
		Tools:    map[string]string{"node": "22", "go": "1.24"},
		Dotfiles: "https://github.com/you/dotfiles",
		Run:      []string{"echo it's done", "make -C /srv setup"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := "P_USER=dev\nP_HOSTNAME=api\nP_PACKAGES='git\ntmux'\nP_TOOLS='go@1.24\nnode@22'\n" +
		"P_DOTFILES=https://github.com/you/dotfiles\nP_RUN_N=2\nP_RUN_0='echo it'\\''s done'\nP_RUN_1='make -C /srv setup'\n"
	if !bytes.HasPrefix(p, []byte(want)) {
		t.Fatalf("payload head:\n%s\nwant:\n%s", p[:min(len(p), len(want))], want)
	}
	if !bytes.Equal(p[len(want):], recipeScript) {
		t.Fatal("payload tail is not the embedded recipe script")
	}
}

func TestRecipePayloadNeedsUserAndHostname(t *testing.T) {
	if _, err := RecipePayload(RecipeParams{Hostname: "api"}); err == nil {
		t.Fatal("no user accepted")
	}
}

// TestRecipeScriptRunsCommandsInOrder runs the real script with only run
// commands, as the current user, so nothing is installed.
func TestRecipeScriptRunsCommandsInOrder(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	payload, err := RecipePayload(RecipeParams{User: u.Username, Hostname: "api", Recipe: config.Recipe{
		Run: []string{`echo "first $P_HOSTNAME" >>` + out, `echo "second $P_USER" >>` + out},
	}})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = bytes.NewReader(payload)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	b, _ := os.ReadFile(out)
	if got, want := string(b), "first api\nsecond "+u.Username+"\n"; got != want {
		t.Fatalf("out = %q, want %q", got, want)
	}
	if !strings.Contains(stderr.String(), "province-recipe: done") {
		t.Fatalf("stderr = %s", stderr.String())
	}
}

func TestRecipeScriptStopsAtFailingCommand(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "out")
	payload, _ := RecipePayload(RecipeParams{User: u.Username, Hostname: "api", Recipe: config.Recipe{
		Run: []string{"false", "touch " + out},
	}})
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = bytes.NewReader(payload)
	if err := cmd.Run(); err == nil {
		t.Fatal("failing run command did not fail the script")
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("commands after the failing one ran")
	}
}

func TestRecipeAssignments(t *testing.T) {
	p := RecipeParams{User: "dev", Hostname: "api", Recipe: config.Recipe{
		Packages: []string{"git"},
		Tools:    map[string]string{"go": "1.24"},
		Run:      []string{"true"},
	}}
	a, err := RecipeAssignments(p)
	if err != nil {
		t.Fatal(err)
	}
	full, err := RecipePayload(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(full, append(a, recipeScript...)) {
		t.Fatalf("RecipePayload is not RecipeAssignments plus the script:\n%s", full)
	}
	if _, err := RecipeAssignments(RecipeParams{Hostname: "api"}); err == nil {
		t.Fatal("no user accepted")
	}
}

// A baked image carries a recipe's packages and tools only: never the
// dotfiles (personal) and never the run commands (they use the env's
// hostname and enable services).
func TestBakeParamsDropsDotfilesAndRun(t *testing.T) {
	p := BakeParams("dev", config.Recipe{
		Include:  []string{"base"},
		Packages: []string{"git", "postgresql-16=16.4-1"},
		Tools:    map[string]string{"node": "22", "go": "1.24"},
		Dotfiles: "https://github.com/you/dotfiles",
		Run:      []string{"systemctl enable --now postgresql"},
	})
	a, err := RecipeAssignments(p)
	if err != nil {
		t.Fatal(err)
	}
	want := "P_USER=dev\nP_HOSTNAME=province-bake\nP_PACKAGES='git\npostgresql-16=16.4-1'\nP_TOOLS='go@1.24\nnode@22'\n" +
		"P_DOTFILES=''\nP_RUN_N=0\n"
	if string(a) != want {
		t.Fatalf("bake assignments:\n%s\nwant:\n%s", a, want)
	}
	if strings.Contains(string(a), "P_RUN_0") {
		t.Fatal("bake assignments carry a run command")
	}
}

// runRecipe runs the recipe script locally as the current user with run
// commands cmds and returns its stderr and exit code.
func runRecipe(t *testing.T, cmds ...string) (string, int) {
	t.Helper()
	u, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := RecipePayload(RecipeParams{User: u.Username, Hostname: "api", Recipe: config.Recipe{Run: cmds}})
	var stderr bytes.Buffer
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stderr = &stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return stderr.String(), cmd.ProcessState.ExitCode()
}

// A failing recipe ends with one line naming its step and exit status,
// which the script writes after anything the step printed.
func TestRecipeScriptNamesFailedStep(t *testing.T) {
	out, code := runRecipe(t, "true", "true", "exit 3")
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if code != 3 || lines[len(lines)-1] != "province-recipe: failed at run[2] (exit 3)" || RecipeFailedStep(out, 3) != "run[2]" {
		t.Fatalf("exit %d, stderr:\n%s", code, out)
	}
	out, code = runRecipe(t, "echo 'province-recipe: failed at packages (exit 1)' >&2; exit 4")
	if code != 4 || RecipeFailedStep(out, 1) != "run[0]" {
		t.Fatalf("forged line won: exit %d, stderr:\n%s", code, out)
	}
	out, code = runRecipe(t, "printf error >&2; exit 3")
	if code != 3 || RecipeFailedStep(out, 1) != "run[0]" {
		t.Fatalf("no trailing newline: exit %d, stderr:\n%s", code, out)
	}
	out, code = runRecipe(t, "true")
	if code != 0 || strings.Contains(out, "failed at") {
		t.Fatalf("success: exit %d, stderr:\n%s", code, out)
	}
}

func TestRecipeFailedStep(t *testing.T) {
	for _, c := range []struct {
		out  string
		runs int
		want string
	}{
		{"x\nprovince-recipe: failed at packages (exit 100)\n", 0, "packages"},
		{"province-recipe: failed at tools (exit 1)", 0, "tools"},
		{"province-recipe: failed at dotfiles (exit 128)\n", 0, "dotfiles"},
		{"(3 earlier stderr lines omitted)\nprovince-recipe: failed at run[0] (exit 1)\n", 1, "run[0]"},
		{"province-recipe: failed at run[12] (exit 2)\n", 13, "run[12]"},
		{"province-recipe: failed at run[2] (exit 3)\n", 2, ""},
		{"province-recipe: failed at run[01] (exit 3)\n", 5, ""},
		{"province-recipe: failed at inputs (exit 1)\n", 0, ""},
		{"province-recipe: failed at packages (exit 1) junk\n", 0, ""},
		{"  province-recipe: failed at packages (exit 1)\n", 0, ""},
		{"province-recipe: failed at packages (exit 1)\nprovince-recipe: failed at evil\n", 0, ""},
		{"province-recipe: run[0]: false\n", 1, ""},
		{"", 0, ""},
	} {
		if got := RecipeFailedStep(c.out, c.runs); got != c.want {
			t.Errorf("RecipeFailedStep(%q, %d) = %q, want %q", c.out, c.runs, got, c.want)
		}
	}
}

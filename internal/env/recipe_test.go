package env

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
)

func withRecipes(r *rig) {
	r.m.Cfg.Recipes = map[string]config.Recipe{
		"base": {Packages: []string{"git"}, Dotfiles: "https://github.com/you/dotfiles"},
		"go":   {Include: []string{"base"}, Tools: map[string]string{"go": "1.24"}},
	}
}

func TestCreatePlanShowsRecipeAndApplyRunsIt(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo", Recipe: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Recipe == nil || res.Recipe.Name != "go" || !slices.Equal(res.Recipe.Packages, []string{"git"}) ||
		!slices.Equal(res.Recipe.Tools, []string{"go@1.24"}) || res.Recipe.Dotfiles == "" {
		t.Fatalf("recipe = %+v", res.Recipe)
	}
	if exists(r, "demo") {
		t.Fatal("dry-run plan created state dir")
	}
	res, err = r.m.Create(ctx, CreateOpts{Name: "demo", Recipe: "go", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "demo"); md.Recipe != "go" {
		t.Fatalf("recorded recipe = %q", md.Recipe)
	}
	want := []string{"box1 Exec demo bash -s", "box1 Exec demo bash -s"} // bootstrap, then recipe (a fresh guest is not probed)
	var execs []string
	for _, e := range r.j.Entries() {
		if strings.HasPrefix(e, "box1 Exec") {
			execs = append(execs, e)
		}
	}
	if !slices.Equal(execs, want) || res.Recipe.Name != "go" {
		t.Fatalf("execs = %v, recipe = %+v", execs, res.Recipe)
	}
	stdins := r.incus["box1"].ExecStdins()
	if len(stdins) != 2 || !strings.Contains(stdins[1], "P_TOOLS=go@1.24\n") || strings.Contains(stdins[1], authKey) {
		t.Fatalf("recipe payload wrong or carries the auth key")
	}
}

func TestCreateDefaultsRecipeAndNone(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	r.m.Cfg.Defaults.Recipe = "base"
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo"})
	if err != nil || res.Recipe == nil || res.Recipe.Name != "base" {
		t.Fatalf("default: %+v %v", res, err)
	}
	res, err = r.m.Create(ctx, CreateOpts{Name: "bare", Recipe: config.RecipeNone, Apply: true})
	if err != nil || res.Recipe != nil {
		t.Fatalf("none: %+v %v", res, err)
	}
	if md := r.metadata(t, "bare"); md.Recipe != config.RecipeNone {
		t.Fatalf("none not recorded: %q", md.Recipe)
	}
}

func TestCreateUnknownRecipeTouchesNothing(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Recipe: "rust", Apply: true})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), `unknown recipe "rust"`) {
		t.Fatalf("err = %v", err)
	}
	if r.mutations() != 0 || r.apiCalls() != 0 {
		t.Fatalf("calls: %v", r.j.Entries())
	}
}

func TestCreateRecipeFailureIsFailedAndNamesProvision(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	n := 0
	r.incus["box1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "box1 Exec") {
			if n++; n == 2 { // the bootstrap, the recipe (a fresh guest is not probed)
				return errors.New("apt-get: unable to locate package")
			}
		}
		return nil
	}
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Recipe: "base", Apply: true})
	if errs.KindOf(err) != errs.Failed || !strings.HasPrefix(err.Error(), "created demo (") ||
		!strings.Contains(err.Error(), " but recipe base failed; fix it, then run `province env provision demo --recipe base`: apt-get") {
		t.Fatalf("err = %v", err)
	}
	if md := r.metadata(t, "demo"); md.Status != StatusBootstrapped || md.Recipe != "base" {
		t.Fatalf("metadata = %+v", md)
	}
}

func TestProvision(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	bootstrapped(t, r)
	if _, err := r.m.Provision(ctx, "demo", ""); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "--recipe") {
		t.Fatalf("no recipe: %v", err)
	}
	res, err := r.m.Provision(ctx, "demo", "go")
	if err != nil {
		t.Fatal(err)
	}
	if res.Recipe.Name != "go" || r.metadata(t, "demo").Recipe != "go" {
		t.Fatalf("res = %+v", res)
	}
	if got := r.j.Entries(); got[len(got)-1] != "box1 Exec demo bash -s" {
		t.Fatalf("calls = %v", got)
	}
	// Re-running uses the recorded recipe.
	res, err = r.m.Provision(ctx, "demo", "")
	if err != nil || res.Recipe.Name != "go" {
		t.Fatalf("re-run: %+v %v", res, err)
	}
}

func TestProvisionRefusesUnbootstrapped(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	seed(t, r, Metadata{Name: "demo", Backend: "incus", Host: "box1", Status: StatusPlanned})
	if _, err := r.m.Provision(ctx, "demo", "go"); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "not bootstrapped") {
		t.Fatalf("err = %v", err)
	}
}

// failRecipe makes the recipe exec (bash -s) in box1's guest fail with err.
func failRecipe(r *rig, err error) {
	r.incus["box1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "box1 Exec") && strings.HasSuffix(call, "bash -s") {
			return err
		}
		return nil
	}
}

const recipeStderr = "province-recipe: run[2]: exit 3\nprovince-recipe: failed at run[2] (exit 3)\n"

// A failing env provision names the step and exit status the recipe
// reported, and the command to re-run; the guest's lines stay apart.
func TestProvisionFailureNamesStep(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	r.m.Cfg.Recipes["rp"] = config.Recipe{Run: []string{"true", "true", "exit 3"}}
	bootstrapped(t, r)
	failRecipe(r, fmt.Errorf("incus exec box1:demo: %w", run.MarkGuest(&run.ExitError{Cmd: "incus exec box1:demo -- bash -s", Code: 3, Stderr: recipeStderr})))
	_, err := r.m.Provision(ctx, "demo", "rp")
	want := "recipe rp failed at run[2] (exit 3); fix it, then run `province env provision demo --recipe rp`: incus exec box1:demo: "
	if errs.KindOf(err) != errs.Failed || !strings.HasPrefix(err.Error(), want) || errs.GuestOutput(err) != strings.TrimRight(recipeStderr, "\n") && errs.GuestOutput(err) != recipeStderr {
		t.Fatalf("err = %v, guest output %q", err, errs.GuestOutput(err))
	}
	if md := r.metadata(t, "demo"); md.Recipe != "" {
		t.Fatalf("recipe recorded after a failure: %q", md.Recipe)
	}

	// No step it can trust: the hint without one.
	for _, e := range []error{
		errors.New("ssh: connection reset"),
		run.MarkGuest(&run.ExitError{Cmd: "bash -s", Code: 3, Stderr: "province-recipe: failed at run[7] (exit 3)\n"}),
	} {
		failRecipe(r, e)
		_, err = r.m.Provision(ctx, "demo", "rp")
		if errs.KindOf(err) != errs.Failed || !strings.HasPrefix(err.Error(), "recipe rp failed") || strings.Contains(err.Error(), "run[7]") ||
			!strings.Contains(err.Error(), "; fix it, then run `province env provision demo --recipe rp`: ") {
			t.Fatalf("err = %v", err)
		}
	}
}

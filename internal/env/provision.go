package env

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
)

// Recipe is a resolved recipe as plans and results show it.
type Recipe struct {
	Name     string   `json:"name"`
	Packages []string `json:"packages"`
	Tools    []string `json:"tools"` // name@version
	Dotfiles string   `json:"dotfiles,omitempty"`
	Run      []string `json:"run"`

	resolved config.Recipe
}

// recipe resolves the recipe an env gets from the flag, the recorded
// choice and defaults.recipe; nil means none.
func (m *Manager) recipe(flag, recorded string) (*Recipe, error) {
	name := m.Cfg.RecipeName(flag, recorded)
	if name == "" {
		return nil, nil
	}
	r, err := m.Cfg.ResolveRecipe(name)
	if err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	v := &Recipe{Name: name, Packages: r.Packages, Tools: bootstrap.Tools(r), Dotfiles: r.Dotfiles, Run: r.Run, resolved: r}
	if v.Packages == nil {
		v.Packages = []string{}
	}
	if v.Tools == nil {
		v.Tools = []string{}
	}
	if v.Run == nil {
		v.Run = []string{}
	}
	return v, nil
}

// applyRecipe runs the recipe script in the guest.
func (m *Manager) applyRecipe(ctx context.Context, g guest, md *Metadata, r *Recipe) error {
	payload, err := bootstrap.RecipePayload(bootstrap.RecipeParams{User: m.Cfg.User, Hostname: md.Name, Recipe: r.resolved})
	if err != nil {
		return err
	}
	m.logf("applying recipe %s to %s", r.Name, md.Name)
	if err := g.Exec(ctx, bytes.NewReader(payload), nil, "bash", "-s"); err != nil {
		return recipeFailed(md.Name, r, err)
	}
	return nil
}

// recipeFailed is the error for recipe r failing in env name: the step it
// stopped at, from the last line recipe.sh writes (see
// bootstrap.RecipeFailedStep), the exit status, and the command to re-run,
// with --recipe: env provision does not record a recipe that failed.
// The guest's output stays in err's chain as data.
func recipeFailed(name string, r *Recipe, err error) error {
	where := ""
	if step := bootstrap.RecipeFailedStep(errs.GuestOutput(err), len(r.Run)); step != "" {
		where = " at " + step
	}
	var ee *run.ExitError
	if errors.As(err, &ee) {
		where += fmt.Sprintf(" (exit %d)", ee.Code)
	}
	return &errs.Error{Kind: errs.Failed, Err: fmt.Errorf("recipe %s failed%s; fix it, then run `province env provision %s --recipe %s`: %w", r.Name, where, name, r.Name, err)}
}

// ProvisionResult is the outcome of env provision.
type ProvisionResult struct {
	Name   string  `json:"name"`
	Host   string  `json:"host"`
	Recipe *Recipe `json:"recipe"`
}

// Provision applies a recipe to a bootstrapped, running env: recipeFlag,
// else the env's recorded recipe, else defaults.recipe. The choice is
// recorded once the recipe has run.
func (m *Manager) Provision(ctx context.Context, name, recipeFlag string) (*ProvisionResult, error) {
	unlock, err := m.lock(name, false)
	if err != nil {
		return nil, err
	}
	defer unlock()
	md, g, err := m.runningEnv(ctx, name, "env provision")
	if err != nil {
		return nil, err
	}
	r, err := m.recipe(recipeFlag, md.Recipe)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errs.Refusedf("env %s has no recipe: pass --recipe <name> (or set defaults.recipe)", name)
	}
	if err := m.applyRecipe(ctx, g, md, r); err != nil {
		return nil, err
	}
	md.Recipe = r.Name
	if err := m.writeMetadata(m.dir(name), md); err != nil {
		return nil, err
	}
	return &ProvisionResult{Name: name, Host: md.Host, Recipe: r}, nil
}

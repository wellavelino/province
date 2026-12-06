package cli

import (
	"io"

	"github.com/spf13/cobra"

	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/errs"
)

func (a *app) recipeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "recipe",
		Short: "Inspect the site's recipes",
	}
	cmd.AddCommand(a.recipeBakeVarsCmd())
	return cmd
}

// bakeVars is the --json result of recipe bake-vars.
type bakeVars struct {
	Recipe   string   `json:"recipe"`
	User     string   `json:"user"`
	Packages []string `json:"packages"`
	Tools    []string `json:"tools"`
}

func (a *app) recipeBakeVarsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "bake-vars <recipe>",
		Short: "Print the recipe's packages and tools as the P_* lines an image bake runs recipe.sh with (no dotfiles, no run commands); touches no host",
		Args:  exactArgs(1, "recipe"),
		RunE: a.action(func(_ *cobra.Command, args []string) error {
			s, err := a.loadSite()
			if err != nil {
				return err
			}
			if s.cfg.UserFromOS() {
				return errs.Refusedf("the site config has no user: (it would be %s, the OS user): set user: for a bake, since the baked tools belong to that user", s.cfg.User)
			}
			r, err := s.cfg.ResolveRecipe(args[0])
			if err != nil {
				return &errs.Error{Kind: errs.Refused, Err: err}
			}
			p := bootstrap.BakeParams(s.cfg.User, r)
			vars, err := bootstrap.RecipeAssignments(p)
			if err != nil {
				return &errs.Error{Kind: errs.Refused, Err: err}
			}
			res := bakeVars{
				Recipe:   args[0],
				User:     p.User,
				Packages: append([]string{}, p.Recipe.Packages...),
				Tools:    append([]string{}, bootstrap.Tools(p.Recipe)...),
			}
			return a.emit(res, func(w io.Writer) { _, _ = w.Write(vars) })
		}),
	}
}

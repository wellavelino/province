package bootstrap

import (
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/sshx"
)

//go:embed recipe.sh
var recipeScript []byte

// RecipeScript returns the embedded recipe script.
func RecipeScript() []byte { return append([]byte(nil), recipeScript...) }

// RecipeParams configure one recipe run.
type RecipeParams struct {
	User     string
	Hostname string
	Recipe   config.Recipe // resolved: includes already merged
}

// Tools returns the recipe's tools as sorted name@version words.
func Tools(r config.Recipe) []string {
	var out []string
	for t, v := range r.Tools {
		out = append(out, t+"@"+v)
	}
	slices.Sort(out)
	return out
}

// BakeHostname is the P_HOSTNAME of a recipe run at image bake time.
const BakeHostname = "province-bake"

// BakeParams returns the part of recipe r that may go into a shared image:
// its packages and tools, for user. Dotfiles are personal and run commands
// use the env's hostname and enable services, so neither is ever baked.
func BakeParams(user string, r config.Recipe) RecipeParams {
	return RecipeParams{User: user, Hostname: BakeHostname, Recipe: config.Recipe{
		Packages: r.Packages,
		Tools:    r.Tools,
	}}
}

// RecipeAssignments renders the shell-quoted P_* lines that precede the
// recipe script. No secret goes into them.
func RecipeAssignments(p RecipeParams) ([]byte, error) {
	if p.User == "" || p.Hostname == "" {
		return nil, errors.New("recipe: user and hostname are required")
	}
	kvs := [][2]string{
		{"P_USER", p.User},
		{"P_HOSTNAME", p.Hostname},
		{"P_PACKAGES", strings.Join(p.Recipe.Packages, "\n")},
		{"P_TOOLS", strings.Join(Tools(p.Recipe), "\n")},
		{"P_DOTFILES", p.Recipe.Dotfiles},
		{"P_RUN_N", strconv.Itoa(len(p.Recipe.Run))},
	}
	for i, c := range p.Recipe.Run {
		kvs = append(kvs, [2]string{"P_RUN_" + strconv.Itoa(i), c})
	}
	var b strings.Builder
	for _, kv := range kvs {
		fmt.Fprintf(&b, "%s=%s\n", kv[0], sshx.Quote(kv[1]))
	}
	return []byte(b.String()), nil
}

// RecipePayload renders the recipe's assignments followed by the recipe
// script, for `bash -s` on stdin. No secret goes into it.
func RecipePayload(p RecipeParams) ([]byte, error) {
	a, err := RecipeAssignments(p)
	if err != nil {
		return nil, err
	}
	return append(a, recipeScript...), nil
}

// recipeFailedPrefix starts the line recipe.sh writes last when it fails.
const recipeFailedPrefix = "province-recipe: failed at "

// recipeFailedLine is that line in full: a step, then the exit status.
var recipeFailedLine = regexp.MustCompile(`^province-recipe: failed at (packages|tools|dotfiles|run\[(0|[1-9][0-9]{0,5})\]) \(exit [0-9]{1,3}\)$`)

// RecipeFailedStep returns the step a failed recipe run stopped at
// (packages, tools, dotfiles or run[N] with N < runs), from the last
// "province-recipe: failed at" line of its guest output, or "" when that
// line is missing or is not one the script writes. The output is the
// guest's, so only these exact forms are accepted.
func RecipeFailedStep(guestOutput string, runs int) string {
	lines := strings.Split(guestOutput, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if !strings.HasPrefix(lines[i], recipeFailedPrefix) {
			continue
		}
		m := recipeFailedLine.FindStringSubmatch(lines[i])
		if m == nil {
			return ""
		}
		if m[2] != "" {
			if n, err := strconv.Atoi(m[2]); err != nil || n >= runs {
				return ""
			}
		}
		return m[1]
	}
	return ""
}

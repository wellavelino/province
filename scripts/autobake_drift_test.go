package scripts

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/wellavelino/province/internal/bake"
	"github.com/wellavelino/province/internal/bootstrap"
	"github.com/wellavelino/province/internal/config"
)

// province's auto bake (internal/bake) runs exactly what this script
// runs for --recipe, so an image from either is the same; a change to one
// that is not made to the other fails here.
func TestAutoBakeMatchesScript(t *testing.T) {
	for _, docker := range []bool{false, true} {
		s := bake.Spec{
			Base: "images:debian/13", Recipe: "web", User: "dev",
			Content: config.Recipe{Packages: []string{"git", "postgresql-16=16.4-1"}, Tools: map[string]string{"go": "1.24.1"}},
			Locales: []string{"en_US.UTF-8"}, Docker: docker,
		}
		phases, err := s.Phases()
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		for _, p := range phases {
			want.Write(p.Script)
		}
		vars, err := bootstrap.RecipeAssignments(bootstrap.BakeParams(s.User, s.Content))
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		stub := "#!/bin/sh\nprintf '%s' \"$VARS\"\n"
		if err := os.WriteFile(filepath.Join(dir, "province"), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
		args := []string{"incus-bake-image.sh", "--print-payload", "--recipe", "web", "--locales", "en_US.UTF-8"}
		if docker {
			args = append(args, "--docker")
		}
		cmd := exec.Command("bash", args...)
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "VARS=" + string(vars)}
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v\n%s", err, e.String())
		}
		if o.String() != want.String() {
			t.Errorf("docker=%v: the script's payload and province's auto bake differ:\nscript:\n%s\n\nprovince:\n%s", docker, tail(o.String()), tail(want.String()))
		}
	}
}

func tail(s string) string {
	if len(s) > 3000 {
		return "..." + s[len(s)-3000:]
	}
	return s
}

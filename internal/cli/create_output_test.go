package cli

import (
	"fmt"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/run"
)

// The plan says what --apply will do with --docker, --ttl and --protect.
func TestCreatePlanShowsOptions(t *testing.T) {
	w := newWorld(t)
	o := w.run("env", "create", "demo", "--docker", "--ttl", "6m", "--protect")
	want := "Options for --apply: docker, ttl 6m (counted from the end of the bootstrap), protected\n"
	if o.code != 0 || !strings.Contains(o.stdout, want) {
		t.Fatalf("plan: %d\n%s", o.code, o.stdout)
	}
	// Without any of them there is no such line.
	w = newWorld(t)
	if o = w.run("env", "create", "other"); o.code != 0 || strings.Contains(o.stdout, "Options for") {
		t.Fatalf("plain plan: %d\n%s", o.code, o.stdout)
	}
}

// The create result reports the ttl, its expiry and the protection.
func TestCreateReportsLifetime(t *testing.T) {
	w := newWorld(t)
	o := w.run("env", "create", "demo", "--apply", "--ttl", "2h", "--protect")
	if o.code != 0 || !strings.Contains(o.stdout, "Options: ttl 2h (expires 2026-11-08T12:15:00Z), protected\n") {
		t.Fatalf("apply: %d\n%s", o.code, o.stdout)
	}
	w = newWorld(t)
	o = w.run("--json", "env", "create", "demo", "--apply", "--ttl", "2h", "--docker")
	var res map[string]any
	decodeOne(t, o.stdout, &res)
	if o.code != 0 || res["ttl"] != "2h0m0s" || res["expires_at"] != "2026-11-08T12:15:00Z" || res["protected"] != false || res["docker"] != true {
		t.Fatalf("json: %d %v", o.code, res)
	}
}

// Without -v, the guest's step lines reach stderr, escaped; its other
// output does not.
func TestCreateShowsStepsWithoutVerbose(t *testing.T) {
	w := newWorld(t)
	w.incus["box1"].Fail = func(c string) error {
		if strings.HasSuffix(c, " bash -s") {
			l := w.incusLogs[len(w.incusLogs)-1]
			fmt.Fprint(l, "Get:1 http://deb.debian.org noise\nprovince-bootstrap: installing ")
			fmt.Fprint(l, "Docker\x1b[2K\nmore noise\nprovince-recipe: done\n")
		}
		return nil
	}
	o := w.run("env", "create", "demo", "--apply")
	if o.code != 0 || !strings.Contains(o.stderr, "province-bootstrap: installing Docker\\x1b[2K\nprovince-recipe: done\n") || strings.Contains(o.stderr, "noise") {
		t.Fatalf("%d %q", o.code, o.stderr)
	}
}

func TestStepLines(t *testing.T) {
	var b strings.Builder
	s := &stepLines{w: &b}
	for _, p := range []string{"x\nprovince-boot", "strap: a\r\n", strings.Repeat("y", 5000), "province-recipe: lost\n", "province-recipe: b\n", "100%\rprovince-recipe: c\n"} {
		if n, err := s.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("write %q: %d %v", p, n, err)
		}
	}
	// A line longer than the buffer is dropped, whatever it starts with; a
	// line redrawn with carriage returns counts from the last one.
	if got := b.String(); got != "province-bootstrap: a\nprovince-recipe: b\nprovince-recipe: c\n" {
		t.Fatalf("got %q", got)
	}
}

// A recipe that fails leaves a usable env: the message names the guest
// once, and stdout still has the ssh line.
func TestCreateRecipeFailureOutput(t *testing.T) {
	failRecipe := func(t *testing.T) Deps {
		_, d, box := incusWorld(t)
		n := 0
		box.Fail = func(c string) error {
			if strings.HasSuffix(c, " bash -s") {
				if n++; n == 2 {
					return fmt.Errorf("incus exec in api on remote box: %w", run.MarkGuest(&run.ExitError{Cmd: "incus", Code: 1, Stderr: "boom\n"}))
				}
			}
			return nil
		}
		return d
	}
	o := runCLI(t, failRecipe(t), "env", "create", "api", "--host", "box", "--recipe", "go", "--apply")
	if o.code != 1 || o.stdout != "ssh dev@api\n" {
		t.Fatalf("%d stdout %q stderr %q", o.code, o.stdout, o.stderr)
	}
	if !strings.Contains(o.stderr, "created api (instance api on box, tailnet IP 100.64.0.9)") {
		t.Fatalf("stderr %q", o.stderr)
	}
	// --json stays one document: the error.
	o = runCLI(t, failRecipe(t), "--json", "env", "create", "api", "--host", "box", "--recipe", "go", "--apply")
	var doc errorDoc
	decodeOne(t, o.stdout, &doc)
	if o.code != 1 || doc.Code != "failed" {
		t.Fatalf("json: %d %q", o.code, o.stdout)
	}
}

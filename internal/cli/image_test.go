package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/incus"
)

// autoBakeWorld is incusWorld with bake: auto on box.
func autoBakeWorld(t *testing.T) (*world, Deps, func() []string, func(...incus.Image)) {
	t.Helper()
	w, d, box := incusWorld(t)
	b, err := os.ReadFile(w.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(b), "remote: box }", "remote: box, bake: auto }", 1)
	if err := os.WriteFile(w.cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return w, d, box.Calls, func(imgs ...incus.Image) { box.ImageList = append(box.ImageList, imgs...) }
}

func TestCreateReportsTheBakedImage(t *testing.T) {
	_, d, calls, _ := autoBakeWorld(t)
	o := runCLI(t, d, "env", "create", "api", "--host", "box", "--kind", "vm", "--recipe", "go", "--apply", "--json")
	if o.code != 0 {
		t.Fatalf("%+v", o)
	}
	var res struct {
		Image struct {
			Alias  string `json:"alias"`
			Action string `json:"action"`
		} `json:"image"`
		Timings map[string]int64 `json:"timings_ms"`
	}
	if err := json.Unmarshal([]byte(o.stdout), &res); err != nil {
		t.Fatalf("%v: %s", err, o.stdout)
	}
	if !strings.HasPrefix(res.Image.Alias, "province/auto/go-") || res.Image.Action != "baked" {
		t.Fatalf("image = %+v", res.Image)
	}
	if _, ok := res.Timings["bake"]; !ok {
		t.Fatalf("timings = %v", res.Timings)
	}
	if !strings.Contains(o.stderr, "province: baking image "+res.Image.Alias) {
		t.Fatalf("stderr:\n%s", o.stderr)
	}
	launched := 0
	for _, c := range calls() {
		if strings.Contains(c, "LaunchVM") {
			launched++
		}
	}
	if launched != 1 {
		t.Fatalf("calls = %q", calls())
	}
	o = runCLI(t, d, "env", "create", "api2", "--host", "box", "--kind", "vm", "--recipe", "go", "--apply")
	if o.code != 0 || !strings.Contains(o.stdout, "Image "+res.Image.Alias+" (reused)") {
		t.Fatalf("human: %+v", o)
	}
}

func TestImageListAndPrune(t *testing.T) {
	_, d, calls, add := autoBakeWorld(t)
	stale := "province/auto/go-0123456789ab"
	add(incus.Image{Fingerprint: "fstale", Aliases: []string{stale}}, incus.Image{Fingerprint: "fbase", Aliases: []string{"province/debian-13"}})
	o := runCLI(t, d, "image", "list")
	if o.code != 0 || !strings.Contains(o.stdout, stale) || !strings.Contains(o.stdout, "stale") || strings.Contains(o.stdout, "province/debian-13") {
		t.Fatalf("list: %+v", o)
	}
	o = runCLI(t, d, "image", "prune")
	if o.code != 0 || !strings.Contains(o.stdout, stale) || !strings.Contains(o.stdout, "--yes") {
		t.Fatalf("prune: %+v", o)
	}
	for _, c := range calls() {
		if strings.Contains(c, "Delete") {
			t.Fatalf("prune without --yes deleted: %q", calls())
		}
	}
	o = runCLI(t, d, "image", "prune", "--yes", "--json")
	var res struct {
		Stale []struct {
			Alias string `json:"alias"`
		} `json:"stale"`
		Removed bool `json:"removed"`
	}
	if err := json.Unmarshal([]byte(o.stdout), &res); o.code != 0 || err != nil || !res.Removed || len(res.Stale) != 1 || res.Stale[0].Alias != stale {
		t.Fatalf("prune --yes: %+v %v", o, err)
	}
	if c := calls(); c[len(c)-1] != "box DeleteImage fstale" {
		t.Fatalf("calls = %q", c)
	}
}

func TestImageBakeCommand(t *testing.T) {
	_, d, calls, _ := autoBakeWorld(t)
	o := runCLI(t, d, "image", "bake", "--host", "box", "--recipe", "go", "--kind", "lxc", "--disk", "8", "--ram", "4096", "--json")
	if o.code != 0 {
		t.Fatalf("bake: %+v", o)
	}
	var res struct {
		Host    string `json:"host"`
		Alias   string `json:"alias"`
		Kind    string `json:"kind"`
		Action  string `json:"action"`
		DiskGiB int    `json:"disk_gib"`
		RAMMiB  int    `json:"ram_mib"`
	}
	decodeOne(t, o.stdout, &res)
	if res.Host != "box" || res.Kind != "lxc" || res.Action != "baked" || res.DiskGiB != 8 || res.RAMMiB != 4096 || !strings.HasPrefix(res.Alias, "province/auto/go-") {
		t.Fatalf("res = %+v", res)
	}
	// Second run without --force reuses.
	o = runCLI(t, d, "image", "bake", "--host", "box", "--recipe", "go", "--kind", "lxc", "--disk", "8", "--ram", "4096")
	if o.code != 0 || !strings.Contains(o.stdout, "already exists (reused") {
		t.Fatalf("reuse: %+v", o)
	}
	// Missing both --recipe and --alias is refused (exit 2).
	o = runCLI(t, d, "--json", "image", "bake", "--host", "box")
	if o.code != 2 || !strings.Contains(o.stdout, `"code":"refused"`) {
		t.Fatalf("empty bake: %+v", o)
	}
	// --force rebakes with custom alias.
	o = runCLI(t, d, "image", "bake", "--host", "box", "--alias", "province/base", "--force")
	if o.code != 0 || !strings.Contains(o.stdout, "Baked vm image province/base on box") {
		t.Fatalf("custom alias: %+v", o)
	}
	if !strings.Contains(strings.Join(calls(), "\n"), "box Publish ") {
		t.Fatalf("calls = %q", calls())
	}
}

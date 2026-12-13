package env

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/bake"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/incus/incustest"
)

// withAutoBake makes host box an Incus host with bake: auto and adds
// recipe web.
func withAutoBake(t *testing.T, r *rig) *incustest.Fake {
	t.Helper()
	box := withIncus(t, r)
	for i := range r.m.Cfg.Hosts {
		if r.m.Cfg.Hosts[i].Name == "box" {
			r.m.Cfg.Hosts[i].Bake = config.BakeAuto
		}
	}
	r.m.Cfg.GuestLocales = []string{"en_US.UTF-8"}
	r.m.Cfg.Recipes = map[string]config.Recipe{"web": {Packages: []string{"git"}, Tools: map[string]string{"node": "22.12.0"}}}
	withSleeps(t, r)
	return box
}

func webAlias(t *testing.T, r *rig) string {
	t.Helper()
	return webAliasFor(t, r, KindVM, "")
}

func webAliasFor(t *testing.T, r *rig, kind, baseFP string) string {
	t.Helper()
	h, _ := r.m.Cfg.HostByName("box")
	rc, _ := r.m.Cfg.ResolveRecipe("web")
	tun := r.m.Cfg.Tailscale.Tun
	if kind == KindVM {
		tun = config.TunDevice
	}
	a, err := r.m.bakeSpec(h, kind, "web", rc, false, tun, baseFP).Alias()
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func callsMatching(calls []string, sub string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func mainTF(t *testing.T, r *rig, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir(name), "main.tf.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The first create of a recipe bakes its image, then creates from it; the
// next one finds the image and skips the bake.
func TestAutoBakeFirstCreateBakesThenReuses(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	alias := webAlias(t, r)
	pinged := false
	box.Fail = func(call string) error {
		// The builder's agent answers on the second try, a second later.
		if strings.HasPrefix(call, "box Exec province-bake-") && strings.HasSuffix(call, " true") && !pinged {
			pinged = true
			return errs.Preflightf("no agent yet")
		}
		return nil
	}
	res, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Image == nil || res.Image.Alias != alias || res.Image.Action != ImageBaked || res.Timings["bake"] != 1000 || res.Image.BakeMs != 1000 {
		t.Fatalf("image = %+v, timings = %v", res.Image, res.Timings)
	}
	calls := r.j.Entries()
	launch := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "box LaunchVM images:debian/13 province-bake-") })
	publish := slices.Index(calls, "box Publish "+strings.Fields(calls[max(launch, 0)])[3]+" "+alias)
	apply := slices.Index(calls, "tofu Apply "+r.dir("api"))
	if launch < 0 || publish < launch || apply < publish {
		t.Fatalf("want launch < publish < tofu apply:\n%s", strings.Join(calls, "\n"))
	}
	if !strings.Contains(mainTF(t, r, "api"), `"image": "`+alias+`"`) {
		t.Fatalf("main.tf.json does not use %s", alias)
	}
	if md := r.metadata(t, "api"); md.Image != alias {
		t.Fatalf("recorded image = %q", md.Image)
	}
	// The builder never sees the auth key: only the env's bootstrap does.
	in := box.ExecStdins()
	for _, s := range in[:4] {
		if !strings.HasPrefix(s, "# province bake: ") || strings.Contains(s, authKey) {
			t.Fatalf("a bake phase is not one or carries the auth key: %.40q", s)
		}
	}
	if !strings.Contains(in[4], "TS_AUTHKEY="+authKey) {
		t.Fatal("the env's bootstrap lost its key")
	}

	before := len(r.j.Entries())
	res, err = r.m.Create(ctx, CreateOpts{Name: "api2", Host: "box", Kind: KindVM, Recipe: "web", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Image == nil || res.Image.Action != ImageReused || res.Image.BakeMs != 0 {
		t.Fatalf("second image = %+v", res.Image)
	}
	if n := callsMatching(r.j.Entries()[before:], "LaunchVM"); n != 0 {
		t.Fatalf("second create baked again")
	}
	if !strings.Contains(r.log.String(), "baking image "+alias) || !strings.Contains(r.log.String(), "using image "+alias) {
		t.Fatalf("log:\n%s", r.log)
	}
}

// A change to the recipe's packages is a new image; the next create
// bakes it.
func TestAutoBakeRecipeChangeBakesNewImage(t *testing.T) {
	r := newRig(t)
	withAutoBake(t, r)
	old := webAlias(t, r)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web", Apply: true}); err != nil {
		t.Fatal(err)
	}
	r.m.Cfg.Recipes["web"] = config.Recipe{Packages: []string{"git", "jq"}, Tools: map[string]string{"node": "22.12.0"}}
	now := webAlias(t, r)
	if now == old {
		t.Fatal("alias unchanged after a package change")
	}
	res, err := r.m.Create(ctx, CreateOpts{Name: "api2", Host: "box", Kind: KindVM, Recipe: "web", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Image.Alias != now || res.Image.Action != ImageBaked {
		t.Fatalf("image = %+v", res.Image)
	}
	// The env created from the old image keeps it: its record is frozen.
	if md := r.metadata(t, "api"); md.Image != old {
		t.Fatalf("api's image = %q, want %q", md.Image, old)
	}
}

// A plan never bakes; it says whether the apply would.
func TestAutoBakePlanDoesNotBake(t *testing.T) {
	r := newRig(t)
	withAutoBake(t, r)
	res, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if callsMatching(r.j.Entries(), "LaunchVM") != 0 {
		t.Fatal("a plan baked")
	}
	if res.Image == nil || res.Image.Alias != webAlias(t, r) || res.Image.Action != ImageWouldBake {
		t.Fatalf("image = %+v", res.Image)
	}
}

// What auto bake does not cover gets the host's image: an env with no
// recipe, or a host without bake: auto.
func TestAutoBakeSkips(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    CreateOpts
		off  bool
	}{
		{"no recipe", CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "none", Apply: true}, false},
		{"bake off", CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web", Apply: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			withAutoBake(t, r)
			if tc.off {
				for i := range r.m.Cfg.Hosts {
					r.m.Cfg.Hosts[i].Bake = ""
				}
			}
			res, err := r.m.Create(ctx, tc.o)
			if err != nil {
				t.Fatal(err)
			}
			if res.Image != nil || callsMatching(r.j.Entries(), "LaunchVM") != 0 || callsMatching(r.j.Entries(), "LaunchContainer") != 0 || callsMatching(r.j.Entries(), "box Images") != 0 {
				t.Fatalf("image = %+v, calls = %q", res.Image, r.j.Entries())
			}
			if !strings.Contains(mainTF(t, r, "api"), `"image": "images:debian/13"`) {
				t.Fatal("main.tf.json does not use the host's image")
			}
		})
	}
}

// bake: auto also bakes and reuses container images (skipping boot-cpus
// and without the VM minimum disk check).
func TestAutoBakeContainerBakesAndReuses(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	vmAlias := webAlias(t, r)
	lxcAlias := webAliasFor(t, r, KindLXC, "")
	if lxcAlias == vmAlias {
		t.Fatal("container and VM auto aliases collided")
	}
	res, err := r.m.Create(ctx, CreateOpts{Name: "web1", Host: "box", Kind: KindLXC, Recipe: "web", Disk: 2, Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Image == nil || res.Image.Alias != lxcAlias || res.Image.Action != ImageBaked {
		t.Fatalf("first container image = %+v", res.Image)
	}
	if callsMatching(box.Calls(), "LaunchContainer") != 1 || callsMatching(box.Calls(), "LaunchVM") != 0 {
		t.Fatalf("calls = %q", box.Calls())
	}
	res2, err := r.m.Create(ctx, CreateOpts{Name: "web2", Host: "box", Kind: KindLXC, Recipe: "web", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Image == nil || res2.Image.Alias != lxcAlias || res2.Image.Action != ImageReused {
		t.Fatalf("second container image = %+v", res2.Image)
	}
	if callsMatching(box.Calls(), "LaunchContainer") != 1 {
		t.Fatal("second container baked again")
	}
	// image list treats the baked container image as current.
	imgs, err := r.m.Images(ctx)
	if err != nil || len(imgs) != 1 || !imgs[0].Current || imgs[0].Alias != lxcAlias {
		t.Fatalf("images = %+v, err = %v", imgs, err)
	}
}

// When the base image's fingerprint changes (re-baked local base or
// auto-updated cached upstream image), auto-bake derives a new alias and
// marks the previous auto image stale.
func TestAutoBakeBaseImageFreshness(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	box.ImageList = []incus.Image{{Fingerprint: "base-v1", Type: incus.TypeVM, Cached: true, UpdateSourceAlias: "debian/13"}}
	res1, err := r.m.Create(ctx, CreateOpts{Name: "v1", Host: "box", Kind: KindVM, Recipe: "web", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	// Upstream base updates to base-v2.
	box.ImageList = append(box.ImageList, incus.Image{Fingerprint: "base-v2", Type: incus.TypeVM, Cached: true, UpdateSourceAlias: "debian/13", CreatedAt: fixedNow.Add(time.Hour)})
	res2, err := r.m.Create(ctx, CreateOpts{Name: "v2", Host: "box", Kind: KindVM, Recipe: "web", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Image.Alias == res1.Image.Alias || res2.Image.Action != ImageBaked {
		t.Fatalf("base update did not trigger rebake: v1=%+v v2=%+v", res1.Image, res2.Image)
	}
	imgs, err := r.m.Images(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byAlias := map[string]bool{}
	for _, img := range imgs {
		byAlias[img.Alias] = img.Current
	}
	if byAlias[res1.Image.Alias] || !byAlias[res2.Image.Alias] {
		t.Fatalf("current map = %v", byAlias)
	}
}

// bake_disk configures the builder disk size and the VM --disk floor.
func TestAutoBakeConfigurableDisk(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	for i := range r.m.Cfg.Hosts {
		if r.m.Cfg.Hosts[i].Name == "box" {
			r.m.Cfg.Hosts[i].BakeDisk = 10
			r.m.Cfg.Hosts[i].BakeRAM = 4096
		}
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "small", Host: "box", Kind: KindVM, Recipe: "web", Disk: 8, Apply: true}); errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "10 GiB") {
		t.Fatalf("small disk: err = %v", err)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "ok", Host: "box", Kind: KindVM, Recipe: "web", Disk: 12, Apply: true}); err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(box.Calls(), func(c string) bool { return strings.HasPrefix(c, "box LaunchVM ") })
	if i < 0 || !strings.Contains(box.Calls()[i], " 10 default ") {
		t.Fatalf("launch = %q", box.Calls())
	}
}

func TestBakeImageManualAndForce(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	// Neither --recipe nor --alias is refused.
	if _, err := r.m.BakeImage(ctx, BakeOpts{Host: "box"}); errs.KindOf(err) != errs.Refused {
		t.Fatalf("empty bake: err = %v", err)
	}
	res, err := r.m.BakeImage(ctx, BakeOpts{Host: "box", Recipe: "web", Kind: KindVM, Disk: 8, RAM: 4096})
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != ImageBaked || res.DiskGiB != 8 || res.RAMMiB != 4096 || !strings.HasPrefix(res.Alias, bake.Prefix+"web-") {
		t.Fatalf("bake = %+v", res)
	}
	// Second run without --force reuses.
	res2, err := r.m.BakeImage(ctx, BakeOpts{Host: "box", Recipe: "web", Kind: KindVM, Disk: 8, RAM: 4096})
	if err != nil || res2.Action != ImageReused || res2.Alias != res.Alias {
		t.Fatalf("reuse = %+v, err = %v", res2, err)
	}
	// Custom alias with --force replaces and cleans up orphaned old image.
	box.ImageList = append(box.ImageList, incus.Image{Fingerprint: "old-custom-fp", Aliases: []string{"province/custom"}})
	res3, err := r.m.BakeImage(ctx, BakeOpts{Host: "box", Kind: KindLXC, Alias: "province/custom", Docker: true, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if res3.Action != ImageBaked || res3.Alias != "province/custom" || res3.Kind != KindLXC {
		t.Fatalf("force bake = %+v", res3)
	}
	if !slices.Contains(box.Calls(), "box DeleteImage old-custom-fp") {
		t.Fatalf("old orphaned image not deleted: %q", box.Calls())
	}
}

func TestAutoBakeRefusesDiskSmallerThanImage(t *testing.T) {
	r := newRig(t)
	withAutoBake(t, r)
	_, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web", Disk: bake.DiskGiB - 1, Apply: true})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "--disk") {
		t.Fatalf("err = %v", err)
	}
}

// An env whose guest exists keeps the image it was created from, even
// when its recipe changed since: a re-apply bakes nothing and does not
// make tofu replace the guest.
func TestAutoBakeAppliedEnvKeepsItsImage(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	old := webAlias(t, r)
	fail := true
	box.Fail = func(call string) error {
		if fail && call == "box Exec api bash -s" {
			return errs.Refusedf("bootstrap broke")
		}
		return nil
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web", Apply: true}); err == nil {
		t.Fatal("bootstrap did not fail")
	}
	fail = false
	r.m.Cfg.Recipes["web"] = config.Recipe{Packages: []string{"git", "jq"}}
	before := len(r.j.Entries())
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if callsMatching(r.j.Entries()[before:], "LaunchVM") != 0 {
		t.Fatal("re-apply baked")
	}
	if !strings.Contains(mainTF(t, r, "api"), `"image": "`+old+`"`) {
		t.Fatal("re-apply changed the env's image")
	}
}

// Concurrent creates of one recipe bake once: a create that finds the
// bake lock held waits, then finds the image the other one published.
func TestAutoBakeLockWaitsAndReuses(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	alias := webAlias(t, r)
	unlock, err := r.m.bakeLock(context.Background(), alias)
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	r.m.Sleep = func(context.Context, time.Duration) error {
		// The other create publishes and lets go.
		once.Do(func() {
			box.ImageList = append(box.ImageList, incus.Image{Fingerprint: "f", Aliases: []string{alias}})
			unlock()
		})
		return nil
	}
	res, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Image.Action != ImageReused || callsMatching(r.j.Entries(), "LaunchVM") != 0 {
		t.Fatalf("image = %+v, calls = %q", res.Image, r.j.Entries())
	}
	if !strings.Contains(r.log.String(), "waiting for another bake of "+alias) {
		t.Fatalf("log:\n%s", r.log)
	}
}

// The builder gets the host's storage pool and network, as the env's own
// guest does: a project whose default profile has no root disk or NIC
// passes preflight, so the bake must not depend on that profile either.
func TestAutoBakeBuilderUsesHostPoolAndNetwork(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	for i := range r.m.Cfg.Hosts {
		if r.m.Cfg.Hosts[i].Name == "box" {
			r.m.Cfg.Hosts[i].StoragePool, r.m.Cfg.Hosts[i].Network = "fast", "lan"
		}
	}
	box.Pools, box.Networks = []string{"fast"}, []string{"lan"}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "api", Host: "box", Kind: KindVM, Recipe: "web", Apply: true}); err != nil {
		t.Fatal(err)
	}
	calls := r.j.Entries()
	i := slices.IndexFunc(calls, func(c string) bool { return strings.HasPrefix(c, "box LaunchVM ") })
	if i < 0 || !strings.HasSuffix(calls[i], " 4 fast lan") {
		t.Fatalf("launch = %q", calls[max(i, 0):])
	}
}

// Prune lists, and with yes removes, only province/auto/ aliases that no
// create would use now.
func TestPruneImagesOnlyStaleAutoAliases(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	cur := webAlias(t, r)
	stale := "province/auto/web-0123456789ab"
	gone := "province/auto/oldrecipe-ba9876543210"
	box.ImageList = []incus.Image{
		{Fingerprint: "fcur", Aliases: []string{cur}},
		{Fingerprint: "fstale", Aliases: []string{stale}},
		{Fingerprint: "fgone", Aliases: []string{gone, "mine"}},
		{Fingerprint: "fbase", Aliases: []string{"province/debian-13"}},
	}
	list, err := r.m.Images(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, i := range list {
		got = append(got, i.Alias+" "+map[bool]string{true: "current", false: "stale"}[i.Current])
	}
	slices.Sort(got)
	want := []string{gone + " stale", cur + " current", stale + " stale"}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("list = %q, want %q", got, want)
	}

	res, err := r.m.PruneImages(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stale) != 2 || res.Removed || callsMatching(box.Calls(), "Delete") != 0 {
		t.Fatalf("dry run = %+v, calls = %q", res, box.Calls())
	}
	if _, err := r.m.PruneImages(ctx, true); err != nil {
		t.Fatal(err)
	}
	var dels []string
	for _, c := range box.Calls() {
		if strings.Contains(c, "Delete") {
			dels = append(dels, c)
		}
	}
	slices.Sort(dels)
	if want := []string{"box DeleteAlias " + gone, "box DeleteImage fstale"}; !slices.Equal(dels, want) {
		t.Fatalf("deletes = %q, want %q", dels, want)
	}
}

// A recipe renamed with the same content has the same hash: the old
// name's image is stale, since no create uses its alias.
func TestPruneImagesRenamedRecipe(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	old := webAlias(t, r)
	r.m.Cfg.Recipes = map[string]config.Recipe{"api": r.m.Cfg.Recipes["web"]}
	box.ImageList = []incus.Image{{Fingerprint: "fweb", Aliases: []string{old}}}
	list, err := r.m.Images(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].Current {
		t.Fatalf("list = %+v, want %s stale", list, old)
	}
}

// Prune deletes a stale image from every store that has it, keyed by
// store and fingerprint; a store whose delete finds it gone already (two
// names for one store) counts it deleted, and prune goes on.
func TestPruneImagesSameImageTwoStores(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	h, _ := r.m.Cfg.HostByName("box")
	h.Name, h.Project = "boxp2", "p2"
	r.m.Cfg.Hosts = append(r.m.Cfg.Hosts, h)
	boxp2 := &incustest.Fake{Name: "boxp2", Journal: r.j}
	r.incus["boxp2"] = boxp2
	stale, other := "province/auto/web-0123456789ab", "province/auto/web-111111111111"
	box.ImageList = []incus.Image{{Fingerprint: "fstale", Aliases: []string{stale}}}
	boxp2.ImageList = []incus.Image{{Fingerprint: "fstale", Aliases: []string{stale}}, {Fingerprint: "fother", Aliases: []string{other}}}
	boxp2.Fail = func(call string) error {
		if call == "boxp2 DeleteImage fstale" {
			return fmt.Errorf("incus image delete on remote box: %w", incus.ErrNotFound)
		}
		return nil
	}
	res, err := r.m.PruneImages(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	var dels []string
	for _, c := range r.j.Entries() {
		if strings.Contains(c, "Delete") {
			dels = append(dels, c)
		}
	}
	if want := []string{"box DeleteImage fstale", "boxp2 DeleteImage fstale", "boxp2 DeleteImage fother"}; !slices.Equal(dels, want) || len(res.Stale) != 3 {
		t.Fatalf("deletes = %q, want %q; stale = %d", dels, want, len(res.Stale))
	}
}

// Images live per remote and project, not per host: a second host on the
// same remote (here without bake: auto, and one with another image:)
// must not make box's current image stale, nor list it twice.
func TestPruneImagesSharedRemote(t *testing.T) {
	r := newRig(t)
	box := withAutoBake(t, r)
	cur := webAlias(t, r)
	r.m.Cfg.Hosts = append(r.m.Cfg.Hosts,
		config.Host{Name: "trusted", Backend: config.BackendIncus, Remote: "box", Image: config.DefaultIncusImage, StoragePool: "default"},
		config.Host{Name: "other", Backend: config.BackendIncus, Remote: "box", Image: "images:debian/12", StoragePool: "default", Bake: config.BakeAuto})
	r.m.Incus = func(h config.Host) incus.Client {
		if h.Remote == "box" {
			return box
		}
		return r.incus[h.Name]
	}
	box.ImageList = []incus.Image{{Fingerprint: "fcur", Aliases: []string{cur}}}
	list, err := r.m.Images(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].Current {
		t.Fatalf("list = %+v", list)
	}
	res, err := r.m.PruneImages(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stale) != 0 || callsMatching(box.Calls(), "Delete") != 0 {
		t.Fatalf("prune = %+v, calls = %q", res, box.Calls())
	}
}

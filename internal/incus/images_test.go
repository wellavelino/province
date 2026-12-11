package incus

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/wellavelino/province/internal/run/runtest"
)

func TestImagesParsesAliases(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus", "query", "box:/1.0/images?project=dev&recursion=1"}, runtest.Response{Stdout: `[
{"fingerprint":"aaa","type":"virtual-machine","cached":false,"size":10,"created_at":"2026-12-01T10:00:00Z","aliases":[{"name":"province/auto/web-0123456789ab"}]},
{"fingerprint":"bbb","type":"container","cached":true,"update_source":{"alias":"debian/13"},"size":20,"created_at":"2026-12-02T10:00:00.5Z","aliases":[]}]`})
	got, err := (&CLI{Runner: f, Remote: "box", Project: "dev"}).Images(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Fingerprint != "aaa" || got[0].Type != TypeVM || !slices.Equal(got[0].Aliases, []string{"province/auto/web-0123456789ab"}) ||
		got[0].Size != 10 || got[0].CreatedAt.Day() != 1 || got[1].Aliases != nil || !got[1].Cached || got[1].UpdateSourceAlias != "debian/13" || got[1].Type != TypeContainer || got[1].CreatedAt.Day() != 2 {
		t.Fatalf("got %+v", got)
	}
}

func TestImageStoreArgv(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus"}, runtest.Response{})
	c := &CLI{Runner: f, Remote: "box", Project: "dev"}
	ctx := context.Background()
	for _, err := range []error{
		c.LaunchBuilder(ctx, BuilderOpts{Image: "images:debian/13", Name: "province-bake-x", VM: true, DiskGiB: 4, Pool: "fast", Network: "lan"}),
		c.LaunchBuilder(ctx, BuilderOpts{Image: "images:debian/13", Name: "province-bake-y", VM: false, CPU: 4, RAMMiB: 4096, DiskGiB: 8, Pool: "default"}),
		c.Stop(ctx, "province-bake-x"),
		c.Publish(ctx, "province-bake-x", "province/auto/web-0123456789ab", false),
		c.Publish(ctx, "province-bake-y", "province/custom", true),
		c.DeleteInstance(ctx, "province-bake-x"),
		c.DeleteImage(ctx, "aaa"),
		c.DeleteAlias(ctx, "province/auto/web-0123456789ab"),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"incus --project dev launch images:debian/13 box:province-bake-x --vm -c limits.cpu=2 -c limits.memory=2048MiB --storage fast -d root,size=4GiB --network lan -q",
		"incus --project dev launch images:debian/13 box:province-bake-y -c limits.cpu=4 -c limits.memory=4096MiB --storage default -d root,size=8GiB -q",
		"incus --project dev stop box:province-bake-x",
		"incus --project dev publish box:province-bake-x box: --alias province/auto/web-0123456789ab --compression none -q",
		"incus --project dev publish box:province-bake-y box: --alias province/custom --reuse --compression none -q",
		"incus --project dev delete --force box:province-bake-x",
		"incus --project dev image delete box:aaa",
		"incus --project dev image alias delete box:province/auto/web-0123456789ab",
	}
	var got []string
	for _, c := range f.Calls() {
		got = append(got, c.String())
	}
	if !slices.Equal(got, want) {
		t.Fatalf("argv:\n%s\nwant:\n%s", got, want)
	}
}

// A delete of an image or alias Incus does not have is ErrNotFound: two
// store names can be one store, and prune treats it as already deleted.
func TestDeleteNotFound(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"incus", "--project", "dev", "image", "delete", "box:gone"}, runtest.Response{Code: 1, Stderr: "Error: Image not found\n"})
	f.On([]string{"incus", "--project", "dev", "image", "alias", "delete"}, runtest.Response{Code: 1, Stderr: "Error: Image alias not found\n"})
	f.On([]string{"incus", "--project", "dev", "image", "delete", "box:busy"}, runtest.Response{Code: 1, Stderr: "Error: permission denied\n"})
	c := &CLI{Runner: f, Remote: "box", Project: "dev"}
	ctx := context.Background()
	if err := c.DeleteImage(ctx, "gone"); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteImage(gone) = %v, want ErrNotFound", err)
	}
	if err := c.DeleteAlias(ctx, "province/auto/web-0123456789ab"); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteAlias = %v, want ErrNotFound", err)
	}
	if err := c.DeleteImage(ctx, "busy"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteImage(busy) = %v, want another error", err)
	}
}

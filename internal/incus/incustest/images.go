package incustest

import (
	"context"
	"slices"
	"strconv"

	"github.com/wellavelino/province/internal/incus"
)

var _ incus.ImageStore = (*Fake)(nil)

// Images implements incus.ImageStore: it returns ImageList.
func (f *Fake) Images(context.Context) ([]incus.Image, error) {
	if err := f.record("Images"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ImageList), nil
}

// LaunchBuilder implements incus.ImageStore.
func (f *Fake) LaunchBuilder(_ context.Context, o incus.BuilderOpts) error {
	op := "LaunchContainer"
	if o.VM {
		op = "LaunchVM"
	}
	return f.record(op, o.Image, o.Name, strconv.Itoa(o.DiskGiB), o.Pool, o.Network)
}

// Stop implements incus.ImageStore.
func (f *Fake) Stop(_ context.Context, name string) error { return f.record("Stop", name) }

// Publish implements incus.ImageStore; a success adds the image to
// ImageList (replacing an existing alias when reuse is true).
func (f *Fake) Publish(_ context.Context, name, alias string, reuse bool) error {
	if err := f.record("Publish", name, alias); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if reuse {
		for i := range f.ImageList {
			f.ImageList[i].Aliases = slices.DeleteFunc(f.ImageList[i].Aliases, func(a string) bool { return a == alias })
		}
	}
	f.ImageList = append(f.ImageList, incus.Image{Fingerprint: "fp-" + alias, Aliases: []string{alias}})
	return nil
}

// DeleteInstance implements incus.ImageStore and incus.Client.
func (f *Fake) DeleteInstance(_ context.Context, name string) error {
	if err := f.record("DeleteInstance", name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.List = slices.DeleteFunc(f.List, func(x incus.Instance) bool { return x.Name == name })
	return nil
}

// DeleteImage implements incus.ImageStore.
func (f *Fake) DeleteImage(_ context.Context, fingerprint string) error {
	return f.record("DeleteImage", fingerprint)
}

// DeleteAlias implements incus.ImageStore.
func (f *Fake) DeleteAlias(_ context.Context, alias string) error {
	return f.record("DeleteAlias", alias)
}

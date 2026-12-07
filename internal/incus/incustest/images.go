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

// LaunchVM implements incus.ImageStore.
func (f *Fake) LaunchVM(_ context.Context, image, name string, diskGiB int, pool, network string) error {
	return f.record("LaunchVM", image, name, strconv.Itoa(diskGiB), pool, network)
}

// Stop implements incus.ImageStore.
func (f *Fake) Stop(_ context.Context, name string) error { return f.record("Stop", name) }

// Publish implements incus.ImageStore; a success adds the image to
// ImageList.
func (f *Fake) Publish(_ context.Context, name, alias string) error {
	if err := f.record("Publish", name, alias); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ImageList = append(f.ImageList, incus.Image{Fingerprint: "fp-" + alias, Aliases: []string{alias}})
	return nil
}

// DeleteInstance implements incus.ImageStore.
func (f *Fake) DeleteInstance(_ context.Context, name string) error {
	return f.record("DeleteInstance", name)
}

// DeleteImage implements incus.ImageStore.
func (f *Fake) DeleteImage(_ context.Context, fingerprint string) error {
	return f.record("DeleteImage", fingerprint)
}

// DeleteAlias implements incus.ImageStore.
func (f *Fake) DeleteAlias(_ context.Context, alias string) error {
	return f.record("DeleteAlias", alias)
}

package env

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/wellavelino/province/internal/bake"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
)

// Image actions in CreateResult.Image: what an apply did, or what a plan's
// apply would do.
const (
	ImageBaked     = "baked"
	ImageReused    = "reused"
	ImageWouldBake = "bake"
	ImageWouldUse  = "reuse"
)

// ImageResult is the auto-baked image an env is created from (bake: auto).
type ImageResult struct {
	Alias  string `json:"alias"`
	Action string `json:"action"` // baked | reused; on a plan: bake | reuse
	// BakeMs is how long the bake took, when this create baked.
	BakeMs int64 `json:"bake_ms,omitempty"`
}

// bakeSpec is what goes into host h's auto image for recipe r.
func (m *Manager) bakeSpec(h config.Host, name string, r config.Recipe, docker bool) bake.Spec {
	return bake.Spec{Base: h.Image, Remote: h.Remote, Recipe: name, User: m.Cfg.User,
		Content: r, Locales: m.Cfg.GuestLocales, Docker: docker}
}

// autoImage picks the image env md is created from on host h: its
// recipe's auto image with bake: auto, else "" (the host's image). A
// container gets the host's image: the bake makes VM images.
func (m *Manager) autoImage(h config.Host, md *Metadata, recipe *Recipe) (string, error) {
	if !h.IsIncus() || !h.AutoBake() || recipe == nil {
		return "", nil
	}
	if !md.vm() {
		m.logf("host %s bakes VM images only (bake: auto); container %s is created from %s", h.Name, md.Name, h.Image)
		return "", nil
	}
	if md.Disk < bake.DiskGiB {
		return "", errs.Refusedf("host %s creates env %s from a baked image with a %d GiB disk; --disk %d is smaller: pass --disk %d or more", h.Name, md.Name, bake.DiskGiB, md.Disk, bake.DiskGiB)
	}
	alias, err := m.bakeSpec(h, recipe.Name, recipe.resolved, md.Docker).Alias()
	if err != nil {
		return "", err
	}
	return alias, nil
}

// bakeClient is host h's Incus client as a bake uses it.
func (m *Manager) bakeClient(h config.Host) (bake.Client, error) {
	if m.Incus == nil {
		return nil, errors.New("incus backend is not wired")
	}
	c, ok := m.Incus(h).(bake.Client)
	if !ok {
		return nil, fmt.Errorf("the incus client of host %s cannot manage images", h.Name)
	}
	return c, nil
}

// imageStatus reports whether env md's auto image exists (plan), or makes
// sure it does, baking it under its lock (apply). Only an env whose guest
// does not exist yet needs its image.
func (m *Manager) imageStatus(ctx context.Context, h config.Host, md *Metadata, recipe *Recipe, apply bool, timings map[string]int64) (*ImageResult, error) {
	if md.Image == "" || md.Status != StatusPlanned {
		return nil, nil
	}
	c, err := m.bakeClient(h)
	if err != nil {
		return nil, err
	}
	res := &ImageResult{Alias: md.Image}
	if !apply {
		imgs, err := c.Images(ctx)
		if err != nil {
			return nil, &errs.Error{Kind: errs.Preflight, Err: err}
		}
		res.Action = ImageWouldBake
		if bake.HasAlias(imgs, md.Image) {
			res.Action = ImageWouldUse
		}
		return res, nil
	}
	err = m.timed(timings, "bake", func() error {
		unlock, err := m.bakeLock(ctx, md.Image)
		if err != nil {
			return err
		}
		defer unlock()
		imgs, err := c.Images(ctx)
		if err != nil {
			return &errs.Error{Kind: errs.Preflight, Err: err}
		}
		if bake.HasAlias(imgs, md.Image) {
			res.Action = ImageReused
			m.logf("using image %s (recipe %s)", md.Image, recipe.Name)
			return nil
		}
		m.logf("baking image %s for recipe %s on %s from %s; this takes a few minutes, once per recipe change", md.Image, recipe.Name, h.Name, h.Image)
		res.Action = ImageBaked
		b := bake.Builder{C: c, Logf: m.logf, Now: m.Now, Sleep: m.sleep, Pool: h.StoragePool, Network: h.Network}
		return b.Build(ctx, m.bakeSpec(h, recipe.Name, recipe.resolved, md.Docker), md.Image)
	})
	if err != nil {
		return nil, fmt.Errorf("image %s for env %s: %w; nothing was created: fix the cause and re-run `province env create %s --apply`", md.Image, md.Name, err, md.Name)
	}
	if res.Action == ImageBaked {
		res.BakeMs = timings["bake"]
	}
	return res, nil
}

// bakeLock takes the lock of auto image alias, waiting while another
// province command bakes or prunes it. Its file is in .locks, named
// <hash>.bake.lock: no env name has a dot, so it never is an env's lock.
func (m *Manager) bakeLock(ctx context.Context, alias string) (func(), error) {
	f, err := m.openBakeLock(alias)
	if err != nil {
		return nil, err
	}
	waiting := false
	for {
		held, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, errs.Preflightf("lock image %s: flock %s: %v", alias, f.Name(), err)
		}
		if held {
			return func() { f.Close() }, nil
		}
		if !waiting {
			m.logf("waiting for another bake of %s (it holds %s)", alias, f.Name())
			waiting = true
		}
		if err := m.sleep(ctx, time.Second); err != nil {
			f.Close()
			return nil, err
		}
	}
}

func (m *Manager) openBakeLock(alias string) (*os.File, error) {
	_, hash, ok := bake.ParseAlias(alias)
	if !ok {
		return nil, fmt.Errorf("%s is not an auto image alias", alias)
	}
	dir := filepath.Join(m.Cfg.StateDir, locksDir)
	if err := mkdirAll(dir); err != nil {
		return nil, errs.Preflightf("lock image %s: %v", alias, err)
	}
	f, err := os.OpenFile(filepath.Join(dir, hash+".bake.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, errs.Preflightf("lock image %s: %v", alias, err)
	}
	return f, nil
}

// AutoImage is one province/auto/ image on an Incus remote and project,
// named by the first host on it.
type AutoImage struct {
	Host        string    `json:"host"`
	Alias       string    `json:"alias"`
	Recipe      string    `json:"recipe"`
	Fingerprint string    `json:"fingerprint"`
	Size        int64     `json:"size"`
	CreatedAt   time.Time `json:"created_at"`
	// Current: a create on a host of that remote and project would use it
	// now (its recipe, as the config is now, with or without Docker). A
	// host without bake: auto has no current image.
	Current bool `json:"current"`
	// DeleteImage (prune): the image goes, not only the alias; false when
	// the image has other aliases.
	DeleteImage bool `json:"-"`
}

// currentAliases is the alias of every image a create on host h would
// use now: each recipe, with and without Docker.
func (m *Manager) currentAliases(h config.Host) (map[string]bool, error) {
	cur := map[string]bool{}
	if !h.AutoBake() {
		return cur, nil
	}
	for name := range m.Cfg.Recipes {
		r, err := m.Cfg.ResolveRecipe(name)
		if err != nil {
			return nil, err
		}
		for _, docker := range []bool{false, true} {
			a, err := m.bakeSpec(h, name, r, docker).Alias()
			if err != nil {
				return nil, err
			}
			cur[a] = true
		}
	}
	return cur, nil
}

// autoImages lists the auto images of every Incus remote and project
// once, under the first host on it, with the stale ones' removals. An
// image is current when a create on any host there would use it.
func (m *Manager) autoImages(ctx context.Context) ([]AutoImage, map[string]bake.Client, error) {
	type group struct {
		first config.Host
		cur   map[string]bool
	}
	var groups []*group
	byStore := map[string]*group{}
	for _, h := range m.Cfg.Hosts {
		if !h.IsIncus() {
			continue
		}
		cur, err := m.currentAliases(h)
		if err != nil {
			return nil, nil, err
		}
		key := h.Remote + "\x00" + h.Project
		g := byStore[key]
		if g == nil {
			g = &group{first: h, cur: map[string]bool{}}
			byStore[key] = g
			groups = append(groups, g)
		}
		maps.Copy(g.cur, cur)
	}
	var out []AutoImage
	clients := map[string]bake.Client{}
	for _, g := range groups {
		h := g.first
		c, err := m.bakeClient(h)
		if err != nil {
			return nil, nil, err
		}
		clients[h.Name] = c
		imgs, err := c.Images(ctx)
		if err != nil {
			return nil, nil, &errs.Error{Kind: errs.Preflight, Err: err}
		}
		stale := map[string]bake.Removal{}
		for _, r := range bake.Stale(imgs, g.cur) {
			stale[r.Alias] = r
		}
		for _, img := range imgs {
			for _, a := range img.Aliases {
				recipe, _, ok := bake.ParseAlias(a)
				if !ok {
					continue
				}
				r, isStale := stale[a]
				out = append(out, AutoImage{Host: h.Name, Alias: a, Recipe: recipe, Fingerprint: img.Fingerprint,
					Size: img.Size, CreatedAt: img.CreatedAt, Current: !isStale, DeleteImage: r.DeleteImage})
			}
		}
	}
	slices.SortFunc(out, func(a, b AutoImage) int {
		return cmp.Or(cmp.Compare(a.Host, b.Host), cmp.Compare(a.Alias, b.Alias))
	})
	return out, clients, nil
}

// Images lists the province/auto/ images of every Incus host.
func (m *Manager) Images(ctx context.Context) ([]AutoImage, error) {
	out, _, err := m.autoImages(ctx)
	return out, err
}

// PruneResult is the outcome of image prune.
type PruneResult struct {
	Stale   []AutoImage `json:"stale"`
	Removed bool        `json:"removed"` // false: a dry run, without --yes
	// Skipped are stale aliases a running bake held; prune left them.
	Skipped []string `json:"skipped"`
}

// PruneImages lists the stale auto images and, with yes, removes them:
// the image when all its aliases are stale auto ones, else only the
// alias. Nothing else is touched.
func (m *Manager) PruneImages(ctx context.Context, yes bool) (*PruneResult, error) {
	all, clients, err := m.autoImages(ctx)
	if err != nil {
		return nil, err
	}
	res := &PruneResult{Stale: []AutoImage{}, Removed: yes, Skipped: []string{}}
	for _, i := range all {
		if !i.Current {
			res.Stale = append(res.Stale, i)
		}
	}
	if !yes {
		return res, nil
	}
	deleted := map[string]bool{} // store (its first host) and fingerprint
	for _, i := range res.Stale {
		f, err := m.openBakeLock(i.Alias)
		if err != nil {
			return nil, err
		}
		held, err := tryLock(f)
		if err != nil || !held {
			f.Close()
			res.Skipped = append(res.Skipped, i.Alias)
			continue
		}
		c, key := clients[i.Host], i.Host+"\x00"+i.Fingerprint
		switch {
		case i.DeleteImage && deleted[key]:
		case i.DeleteImage:
			m.logf("deleting image %s (%s) on %s", i.Alias, short(i.Fingerprint), i.Host)
			err = c.DeleteImage(ctx, i.Fingerprint)
			deleted[key] = true
		default:
			m.logf("deleting alias %s on %s (its image has other aliases)", i.Alias, i.Host)
			err = c.DeleteAlias(ctx, i.Alias)
		}
		f.Close()
		// Gone already: two store names were one store (a project sharing
		// the default project's images, two remotes for one server).
		if err != nil && !errors.Is(err, incus.ErrNotFound) {
			return nil, err
		}
	}
	return res, nil
}

func short(fp string) string {
	if len(fp) > 12 {
		return fp[:12]
	}
	return fp
}

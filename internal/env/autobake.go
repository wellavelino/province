package env

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/bake"
	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
)

// Image actions in CreateResult.Image / BakeResult.Action: what an apply
// or bake did, or what a plan's apply would do.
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

// BakeOpts configures an explicit `province image bake` run.
type BakeOpts struct {
	Host       string
	Recipe     string
	Kind       string // "" (default vm) | "vm" | "lxc"
	Base       string // overrides host.Image when non-empty
	Alias      string // optional custom alias; defaults to auto alias when Recipe != ""
	Docker     bool
	Disk       int // GiB (0 -> host.BakeDiskGiB())
	RAM        int // MiB (0 -> host.BakeRAMMiB())
	CPU        int // vCPUs (0 -> 2)
	ScriptPath string
	Inputs     []string
	Force      bool
}

// BakeResult is the outcome of `province image bake`.
type BakeResult struct {
	Host    string `json:"host"`
	Alias   string `json:"alias"`
	Kind    string `json:"kind"`
	Recipe  string `json:"recipe,omitempty"`
	Base    string `json:"base"`
	Action  string `json:"action"` // baked | reused
	DiskGiB int    `json:"disk_gib"`
	RAMMiB  int    `json:"ram_mib"`
	BakeMs  int64  `json:"bake_ms,omitempty"`
}

// bakeSpec is what goes into host h's auto image for recipe r and guest kind.
func (m *Manager) bakeSpec(h config.Host, kind, name string, r config.Recipe, docker bool, tun, baseFP string) bake.Spec {
	return bake.Spec{
		Base:            h.Image,
		BaseFingerprint: baseFP,
		Remote:          h.Remote,
		Kind:            kind,
		Recipe:          name,
		User:            m.Cfg.User,
		Content:         r,
		Locales:         m.Cfg.GuestLocales,
		Docker:          docker,
		DiskGiB:         h.BakeDiskGiB(),
		Tun:             tun,
	}
}

// autoImageCheck validates the pure, local preconditions for bake: auto
// before any I/O. Containers do not have a fixed minimum disk size, while
// VM images require --disk >= host.BakeDiskGiB().
func (m *Manager) autoImageCheck(h config.Host, md *Metadata, recipe *Recipe) error {
	if !h.IsIncus() || !h.AutoBake() || recipe == nil {
		return nil
	}
	if md.vm() && md.Disk < h.BakeDiskGiB() {
		return errs.Refusedf("host %s creates env %s from a baked image with a %d GiB disk; --disk %d is smaller: pass --disk %d or more",
			h.Name, md.Name, h.BakeDiskGiB(), md.Disk, h.BakeDiskGiB())
	}
	return nil
}

// resolveAutoImage resolves the auto-baked image spec and alias for a
// planned env, using imgs to pick up the base image's fingerprint when it
// is cached or local on the host.
func (m *Manager) resolveAutoImage(ctx context.Context, h config.Host, md *Metadata, recipe *Recipe) (bake.Spec, []incus.Image, error) {
	if !h.IsIncus() || !h.AutoBake() || recipe == nil || md.Status != StatusPlanned {
		return bake.Spec{}, nil, nil
	}
	c, err := m.bakeClient(h)
	if err != nil {
		return bake.Spec{}, nil, err
	}
	imgs, err := c.Images(ctx)
	if err != nil {
		return bake.Spec{}, nil, &errs.Error{Kind: errs.Preflight, Err: err}
	}
	baseFP := bake.ResolveBaseFingerprint(imgs, h.Image, md.vm())
	spec := m.bakeSpec(h, md.Kind, recipe.Name, recipe.resolved, md.Docker, md.Tun, baseFP)
	alias, err := spec.Alias()
	if err != nil {
		return bake.Spec{}, nil, err
	}
	md.Image = alias
	return spec, imgs, nil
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
func (m *Manager) imageStatus(ctx context.Context, h config.Host, md *Metadata, recipe *Recipe, spec bake.Spec, preImgs []incus.Image, apply bool, timings map[string]int64) (*ImageResult, error) {
	if md.Image == "" || md.Status != StatusPlanned {
		return nil, nil
	}
	c, err := m.bakeClient(h)
	if err != nil {
		return nil, err
	}
	res := &ImageResult{Alias: md.Image}
	if !apply {
		imgs := preImgs
		if imgs == nil {
			imgs, err = c.Images(ctx)
			if err != nil {
				return nil, &errs.Error{Kind: errs.Preflight, Err: err}
			}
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
		b := bake.Builder{
			C:       c,
			Logf:    m.logf,
			Now:     m.Now,
			Sleep:   m.sleep,
			Pool:    h.StoragePool,
			Network: h.Network,
			RAMMiB:  h.BakeRAMMiB(),
		}
		return b.Build(ctx, spec, md.Image)
	})
	if err != nil {
		return nil, fmt.Errorf("image %s for env %s: %w; nothing was created: fix the cause and re-run `province env create %s --apply`", md.Image, md.Name, err, md.Name)
	}
	if res.Action == ImageBaked {
		res.BakeMs = timings["bake"]
	}
	return res, nil
}

// BakeImage bakes an Incus VM or container image explicitly (`province image bake`).
func (m *Manager) BakeImage(ctx context.Context, o BakeOpts) (*BakeResult, error) {
	kind := o.Kind
	if kind == "" {
		kind = KindVM
	}
	if kind != KindVM && kind != KindLXC {
		return nil, errs.Refusedf("invalid --kind %q: use %s or %s", kind, KindLXC, KindVM)
	}
	if o.Disk < 0 {
		return nil, errs.Refusedf("--disk must be positive, got %d", o.Disk)
	}
	if o.RAM < 0 || (o.RAM > 0 && o.RAM < 256) {
		return nil, errs.Refusedf("--ram must be at least 256 MiB, got %d", o.RAM)
	}
	if o.CPU < 0 {
		return nil, errs.Refusedf("--cpu must be positive, got %d", o.CPU)
	}
	if o.Alias != "" && strings.ContainsAny(o.Alias, " \t\n:") {
		return nil, errs.Refusedf("invalid --alias %q: must not contain spaces or ':'", o.Alias)
	}
	if o.Base != "" && strings.ContainsAny(o.Base, " \t\n") {
		return nil, errs.Refusedf("invalid --base %q: must not contain spaces", o.Base)
	}

	var h config.Host
	var err error
	if o.Host != "" {
		h, err = m.Cfg.HostByName(o.Host)
	} else {
		h, err = m.Cfg.DefaultHost()
	}
	if err != nil {
		return nil, errs.Refusedf("%v", err)
	}

	if !h.IsIncus() {
		return nil, errs.Refusedf("host %s is a %s host: only Incus hosts have baked images", h.Name, h.BackendName())
	}

	var resolved config.Recipe
	recipeName := o.Recipe
	if recipeName == config.RecipeNone {
		recipeName = ""
	}
	if recipeName != "" {
		resolved, err = m.Cfg.ResolveRecipe(recipeName)
		if err != nil {
			return nil, errs.Refusedf("%v", err)
		}
	}
	if recipeName == "" && o.Alias == "" {
		return nil, errs.Refusedf("pass --recipe <name> or --alias <alias> to `province image bake`")
	}

	base := o.Base
	if base == "" {
		base = h.Image
	}
	disk := o.Disk
	if disk == 0 {
		disk = h.BakeDiskGiB()
	}
	ram := o.RAM
	if ram == 0 {
		ram = h.BakeRAMMiB()
	}
	tun := m.Cfg.Tailscale.Tun
	if kind == KindVM {
		tun = config.TunDevice
	}

	c, err := m.bakeClient(h)
	if err != nil {
		return nil, err
	}
	if err := m.preflightBakeHost(ctx, h, kind); err != nil {
		return nil, err
	}
	imgs, err := c.Images(ctx)
	if err != nil {
		return nil, &errs.Error{Kind: errs.Preflight, Err: err}
	}
	baseFP := bake.ResolveBaseFingerprint(imgs, base, kind == KindVM)
	spec := bake.Spec{
		Base:            base,
		BaseFingerprint: baseFP,
		Remote:          h.Remote,
		Kind:            kind,
		Recipe:          recipeName,
		User:            m.Cfg.User,
		Content:         resolved,
		Locales:         m.Cfg.GuestLocales,
		Docker:          o.Docker,
		DiskGiB:         disk,
		Tun:             tun,
		ScriptPath:      o.ScriptPath,
		Inputs:          o.Inputs,
	}
	alias := o.Alias
	if alias == "" {
		alias, err = spec.Alias()
		if err != nil {
			return nil, err
		}
	}

	unlock, err := m.bakeLock(ctx, alias)
	if err != nil {
		return nil, err
	}
	defer unlock()

	imgs, err = c.Images(ctx)
	if err != nil {
		return nil, &errs.Error{Kind: errs.Preflight, Err: err}
	}
	res := &BakeResult{
		Host:    h.Name,
		Alias:   alias,
		Kind:    kind,
		Recipe:  recipeName,
		Base:    base,
		DiskGiB: disk,
		RAMMiB:  ram,
	}
	var oldFP string
	if bake.HasAlias(imgs, alias) {
		if !o.Force {
			res.Action = ImageReused
			m.logf("image %s already exists on %s (pass --force to rebake)", alias, h.Name)
			return res, nil
		}
		for _, img := range imgs {
			if len(img.Aliases) == 1 && img.Aliases[0] == alias {
				oldFP = img.Fingerprint
				break
			}
		}
	}

	start := m.Now()
	m.logf("baking %s image %s on %s from %s", kind, alias, h.Name, base)
	b := bake.Builder{
		C:       c,
		Logf:    m.logf,
		Now:     m.Now,
		Sleep:   m.sleep,
		Pool:    h.StoragePool,
		Network: h.Network,
		CPU:     o.CPU,
		RAMMiB:  ram,
		Reuse:   o.Force,
	}
	if err := b.Build(ctx, spec, alias); err != nil {
		return nil, err
	}
	if o.Force && oldFP != "" {
		if after, err := c.Images(ctx); err == nil {
			for _, img := range after {
				if img.Fingerprint == oldFP && len(img.Aliases) == 0 {
					_ = c.DeleteImage(ctx, oldFP)
					break
				}
			}
		}
	}
	res.Action = ImageBaked
	res.BakeMs = m.Now().Sub(start).Milliseconds()
	return res, nil
}

func (m *Manager) preflightBakeHost(ctx context.Context, h config.Host, kind string) error {
	c := m.Incus(h)
	ok, err := c.HasStoragePool(ctx, h.StoragePool)
	if err != nil {
		return &errs.Error{Kind: errs.Preflight, Err: err}
	}
	if !ok {
		return errs.Preflightf("host %s: Incus storage pool %s not found on remote %s", h.Name, h.StoragePool, h.Remote)
	}
	if h.Network != "" {
		ok, err := c.HasNetwork(ctx, h.Network)
		if err != nil {
			return &errs.Error{Kind: errs.Preflight, Err: err}
		}
		if !ok {
			return errs.Preflightf("host %s: Incus network %s not found on remote %s", h.Name, h.Network, h.Remote)
		}
	}
	if kind == KindVM {
		srv, err := c.Server(ctx)
		if err != nil {
			return &errs.Error{Kind: errs.Preflight, Err: err}
		}
		if !srv.VMs() {
			return errs.Preflightf("host %s: Incus server on remote %s cannot run VMs (drivers: %q)", h.Name, h.Remote, srv.Driver)
		}
	}
	return nil
}

// bakeLock takes the lock of image alias, waiting while another province
// command bakes or prunes it. Its file is in .locks, named
// <hash>.bake.lock (or custom-<hash>.bake.lock): no env name has a dot,
// so it never collides with an env's lock.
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
	var lockName string
	if _, hash, ok := bake.ParseAlias(alias); ok {
		lockName = hash + ".bake.lock"
	} else {
		sum := sha256.Sum256([]byte(alias))
		lockName = "custom-" + hex.EncodeToString(sum[:6]) + ".bake.lock"
	}
	dir := filepath.Join(m.Cfg.StateDir, locksDir)
	if err := mkdirAll(dir); err != nil {
		return nil, errs.Preflightf("lock image %s: %v", alias, err)
	}
	f, err := os.OpenFile(filepath.Join(dir, lockName), os.O_RDWR|os.O_CREATE, 0o600)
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
	// now (its recipe, as the config is now, VM or container, with or
	// without Docker). A host without bake: auto has no current image.
	Current bool `json:"current"`
	// DeleteImage (prune): the image goes, not only the alias; false when
	// the image has other aliases.
	DeleteImage bool `json:"-"`
}

// currentAliases is the alias of every image a create on host h would
// use now: each recipe, for VM and (on trusted hosts) container, with and
// without Docker.
func (m *Manager) currentAliases(h config.Host, imgs []incus.Image) (map[string]bool, error) {
	cur := map[string]bool{}
	if !h.AutoBake() {
		return cur, nil
	}
	kinds := []string{KindVM}
	if !h.Untrusted {
		kinds = append(kinds, KindLXC)
	}
	for _, kind := range kinds {
		vm := kind == KindVM
		baseFP := bake.ResolveBaseFingerprint(imgs, h.Image, vm)
		tun := m.Cfg.Tailscale.Tun
		if vm {
			tun = config.TunDevice
		}
		for name := range m.Cfg.Recipes {
			r, err := m.Cfg.ResolveRecipe(name)
			if err != nil {
				return nil, err
			}
			for _, docker := range []bool{false, true} {
				a, err := m.bakeSpec(h, kind, name, r, docker, tun, baseFP).Alias()
				if err != nil {
					return nil, err
				}
				cur[a] = true
			}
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
		hosts []config.Host
	}
	var groups []*group
	byStore := map[string]*group{}
	for _, h := range m.Cfg.Hosts {
		if !h.IsIncus() {
			continue
		}
		key := h.Remote + "\x00" + h.Project
		g := byStore[key]
		if g == nil {
			g = &group{first: h}
			byStore[key] = g
			groups = append(groups, g)
		}
		g.hosts = append(g.hosts, h)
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
		cur := map[string]bool{}
		for _, gh := range g.hosts {
			hc, err := m.currentAliases(gh, imgs)
			if err != nil {
				return nil, nil, err
			}
			maps.Copy(cur, hc)
		}
		stale := map[string]bake.Removal{}
		for _, r := range bake.Stale(imgs, cur) {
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

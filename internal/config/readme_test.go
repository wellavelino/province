package config

import (
	"os"
	"strings"
	"testing"
)

// docYAML returns the first yaml block after heading in the doc at path.
func docYAML(t *testing.T, path, heading string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "\n"+heading+"\n")
	if !ok {
		t.Fatalf("%s has no %q heading", path, heading)
	}
	_, rest, ok = strings.Cut(rest, "```yaml\n")
	if !ok {
		t.Fatalf("%s: no yaml block after %q", path, heading)
	}
	block, _, _ := strings.Cut(rest, "```")
	return block
}

// readmeYAML returns the first yaml block after heading in the README.
func readmeYAML(t *testing.T, heading string) string {
	t.Helper()
	return docYAML(t, "../../README.md", heading)
}

// TestReadmeSiteConfigsLoad keeps the README's example site configs valid.
func TestReadmeSiteConfigsLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	c, err := Load(writeYAML(t, readmeYAML(t, "## Site config reference")))
	if err != nil {
		t.Fatalf("reference: %v", err)
	}
	if h, err := c.HostByName("agents"); err != nil || !h.Untrusted || c.TagFor(h) != "tag:agent" {
		t.Errorf("reference untrusted host = %+v, %v", h, err)
	}
	if len(c.ProxmoxHosts()) != 2 || len(c.Hosts) != 4 {
		t.Errorf("reference hosts = %+v", c.Hosts)
	}
	if _, err := c.ResolveRecipe(c.Defaults.Recipe); err != nil {
		t.Errorf("reference defaults.recipe: %v", err)
	}

	start := readmeYAML(t, "### 4. Write a site config")
	c, err = Load(writeYAML(t, start))
	if err != nil {
		t.Fatalf("getting started: %v", err)
	}
	if h, err := c.DefaultHost(); err != nil || h.Name != "pve1" {
		t.Errorf("getting started default host = %+v, %v", h, err)
	}
	// The commented Incus alternative works too, without the Proxmox defaults.
	incus := strings.Replace(start, "  - { name: pve1", "  # - { name: pve1", 1)
	incus = strings.Replace(incus, "  # - { name: box", "  - { name: box", 1)
	for _, k := range []string{"  storage: local-lvm\n", "  bridge: vmbr0\n", "  template: local:vztmpl/debian-13-standard_13.0-1_amd64.tar.zst\n"} {
		incus = strings.Replace(incus, k, "", 1)
	}
	c, err = Load(writeYAML(t, incus))
	if err != nil {
		t.Fatalf("getting started, incus variant: %v", err)
	}
	if h, _ := c.DefaultHost(); !h.IsIncus() {
		t.Errorf("incus variant default host = %+v", h)
	}

	quick := readmeYAML(t, "## Quick start: Incus on this machine")
	c, err = Load(writeYAML(t, quick))
	if err != nil {
		t.Fatalf("quick start: %v", err)
	}
	if h, err := c.DefaultHost(); err != nil || !h.IsIncus() || h.Remote != "local" {
		t.Errorf("quick start default host = %+v, %v", h, err)
	}
}

// TestIncusDocSiteConfigsLoad keeps the site configs in docs/incus.md valid.
// Two of its blocks are only a hosts list, so they get the top-level keys
// every site config needs.
func TestIncusDocSiteConfigsLoad(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const doc = "../../docs/incus.md"
	const base = "state_dir: ~/province\nuser: dev\nssh_public_keys: [~/.ssh/id_ed25519.pub]\ntailscale: { tag: \"tag:dev\" }\n"

	c, err := Load(writeYAML(t, base+docYAML(t, doc, "## Site config")))
	if err != nil {
		t.Fatalf("site config: %v", err)
	}
	if h, err := c.HostByName("box"); err != nil || !h.IsIncus() || !h.Untrusted || c.TagFor(h) != "tag:agent" {
		t.Errorf("site config host = %+v, %v", h, err)
	}

	c, err = Load(writeYAML(t, docYAML(t, doc, "## Agent host")))
	if err != nil {
		t.Fatalf("agent host: %v", err)
	}
	if h, err := c.DefaultHost(); err != nil || !h.Untrusted || h.Remote != "local" || h.MaxTTL != "72h" {
		t.Errorf("agent host = %+v, %v", h, err)
	}
	if _, err := c.ResolveRecipe(c.Defaults.Recipe); err != nil {
		t.Errorf("agent host defaults.recipe: %v", err)
	}

	c, err = Load(writeYAML(t, base+docYAML(t, doc, "## Pre-baked images")))
	if err != nil {
		t.Fatalf("pre-baked images: %v", err)
	}
	if h, err := c.HostByName("agent"); err != nil || h.Image != "province/debian-13" {
		t.Errorf("pre-baked images host = %+v, %v", h, err)
	}

	c, err = Load(writeYAML(t, base+docYAML(t, doc, "### Bake an image per project")))
	if err != nil {
		t.Fatalf("bake an image per project: %v", err)
	}
	if h, err := c.DefaultHost(); err != nil || !h.Untrusted || h.Image != "province/web" {
		t.Errorf("bake an image per project host = %+v, %v", h, err)
	}
	if r, err := c.ResolveRecipe(c.Defaults.Recipe); err != nil || len(r.Tools) == 0 {
		t.Errorf("bake an image per project defaults.recipe = %+v, %v", r, err)
	}
}

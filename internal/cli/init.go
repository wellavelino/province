package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/secrets"
)

// initCheck is one thing province init looks at on this machine.
type initCheck struct {
	Name     string `json:"name"`
	OK       bool   `json:"ok"`
	Required bool   `json:"required"`
	Detail   string `json:"detail,omitempty"`
	Fix      string `json:"fix,omitempty"`
}

type initConfig struct {
	Path    string `json:"path"`
	Written bool   `json:"written"`
	Reason  string `json:"reason,omitempty"` // why it was not written
}

type initResult struct {
	Checks []initCheck `json:"checks"`
	Config initConfig  `json:"config"`
	Next   []string    `json:"next,omitempty"`
}

// initFound is what the checks detected for the starter config.
type initFound struct {
	pool, bridge, key string
}

const (
	incusAdminGroup = "incus-admin"
	fixIncusInit    = "incus admin init --minimal"
)

func (a *app) initCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Check this machine for Incus, OpenTofu, an SSH key and Tailscale keys, then write a starter site config",
		Long: "Checks what an env on the local Incus needs: tofu on PATH, the incus daemon (initialised, usable by you), " +
			"an SSH public key and TS_AUTHKEY (TS_API_KEY recommended). It installs nothing; each failed check names its fix. " +
			"When every required check passes it writes a starter site config to --config, else $PROVINCE_CONFIG, " +
			"else $XDG_CONFIG_HOME/province/province.yaml, and prints the commands to create a first env. " +
			"An existing file is kept unless --force.",
		Args: exactArgs(0),
		RunE: a.action(func(cmd *cobra.Command, _ []string) error {
			return a.runInit(cmd.Context(), force)
		}),
	}
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing config file")
	return cmd
}

func (a *app) runInit(ctx context.Context, force bool) error {
	path, err := a.initPath()
	if err != nil {
		return err
	}
	checks, found := a.initChecks(ctx)
	res := initResult{Checks: checks, Config: initConfig{Path: path}}

	var failed []string
	for _, c := range checks {
		if c.Required && !c.OK {
			failed = append(failed, c.Name)
		}
	}
	var resErr error
	// Lstat, not Stat: a dangling symlink at path counts as existing, so
	// it is refused without --force instead of replaced by a regular file.
	switch _, statErr := os.Lstat(path); {
	case len(failed) > 0:
		res.Config.Reason = "not written: fix the failed checks and run province init again"
		resErr = errs.Preflightf("%d required check(s) failed: %s", len(failed), strings.Join(failed, ", "))
	case statErr == nil && !force:
		res.Config.Reason = "exists: kept as it is; pass --force to overwrite it"
		resErr = errs.Refusedf("%s exists; pass --force to overwrite it", path)
	case statErr != nil && !errors.Is(statErr, os.ErrNotExist):
		return &errs.Error{Kind: errs.Failed, Err: statErr}
	default:
		if err := writeStarter(path, a.deps.Getenv("HOME"), found); err != nil {
			return &errs.Error{Kind: errs.Failed, Err: err}
		}
		res.Config.Written = true
		res.Next = a.initNext(path)
	}

	if err := a.emit(res, func(w io.Writer) { renderInit(w, res) }); err != nil {
		return err
	}
	if resErr != nil {
		return reported{resErr}
	}
	return nil
}

// initPath is --config, else $PROVINCE_CONFIG (the root command reads it
// into configPath), else $XDG_CONFIG_HOME/province/province.yaml.
func (a *app) initPath() (string, error) {
	if a.configPath != "" {
		return filepath.Abs(a.configPath)
	}
	dir := a.deps.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home := a.deps.Getenv("HOME")
		if home == "" {
			return "", errs.Refusedf("HOME is not set: pass --config")
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "province", "province.yaml"), nil
}

func (a *app) initChecks(ctx context.Context) ([]initCheck, initFound) {
	var found initFound
	checks := []initCheck{a.checkTofu(ctx)}
	checks = append(checks, a.checkIncus(ctx, &found)...)
	checks = append(checks, a.checkSSHKey(&found))
	for _, k := range []struct {
		name     string
		required bool
		fix      string
	}{
		{secrets.EnvAuthKey, true, "export TS_AUTHKEY='tskey-auth-…' (an auth key for tag:dev; README: Tailscale setup)"},
		{secrets.EnvAPIKey, false, "export TS_API_KEY='tskey-api-…' (recommended: env destroy then deletes the env's tailnet node)"},
	} {
		c := initCheck{Name: k.name, Required: k.required, OK: a.deps.Getenv(k.name) != ""}
		if c.OK {
			c.Detail = "set"
		} else {
			c.Detail, c.Fix = "not set", k.fix
		}
		checks = append(checks, c)
	}
	return checks, found
}

func (a *app) lookPath(name string) (string, error) {
	if a.deps.LookPath != nil {
		return a.deps.LookPath(name)
	}
	return exec.LookPath(name)
}

// output runs a command and returns its stdout.
func (a *app) output(ctx context.Context, name string, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := a.deps.Runner.Run(ctx, run.Cmd{Name: name, Args: args, Stdout: &out})
	return out.Bytes(), err
}

func (a *app) checkTofu(ctx context.Context) initCheck {
	const fix = "install OpenTofu: https://opentofu.org/docs/intro/install/"
	c := initCheck{Name: "tofu", Required: true}
	bin, err := a.lookPath("tofu")
	if err != nil {
		c.Detail, c.Fix = "not on PATH", fix
		return c
	}
	out, err := a.output(ctx, bin, "version", "-json")
	var v struct {
		Version string `json:"terraform_version"`
	}
	if err == nil {
		err = json.Unmarshal(out, &v)
	}
	if err == nil && v.Version == "" {
		err = errors.New("no version in its output")
	}
	if err != nil {
		c.Detail, c.Fix = fmt.Sprintf("%s does not run: %v", bin, err), "reinstall "+fix
		return c
	}
	c.OK, c.Detail = true, fmt.Sprintf("OpenTofu %s (%s)", v.Version, bin)
	return c
}

// checkIncus checks the incus client, the local daemon and that it has a
// storage pool and a managed bridge; the later ones are not run when an
// earlier one fails.
func (a *app) checkIncus(ctx context.Context, found *initFound) []initCheck {
	bin := initCheck{Name: "incus", Required: true}
	daemon := initCheck{Name: "incus_daemon", Required: true}
	pool := initCheck{Name: "incus_storage_pool", Required: true}
	bridge := initCheck{Name: "incus_bridge", Required: true}
	all := func() []initCheck { return []initCheck{bin, daemon, pool, bridge} }
	skip := func(why string, cs ...*initCheck) {
		for _, c := range cs {
			c.Detail = "not checked: " + why
		}
	}

	p, err := a.lookPath("incus")
	if err != nil {
		bin.Detail, bin.Fix = "not on PATH", "install Incus: https://linuxcontainers.org/incus/docs/main/installing/"
		skip("needs incus", &daemon, &pool, &bridge)
		return all()
	}
	bin.OK, bin.Detail = true, p

	if _, err := a.output(ctx, "incus", "query", "local:/1.0"); err != nil {
		daemon.Detail, daemon.Fix = "the local Incus daemon does not answer: "+err.Error(), a.incusAccessFix(ctx)
		skip("needs the daemon", &pool, &bridge)
		return all()
	}
	daemon.OK, daemon.Detail = true, "answers on remote local"

	var pools []struct {
		Name string `json:"name"`
	}
	if err := a.queryJSON(ctx, "/1.0/storage-pools", &pools); err != nil {
		pool.Detail = err.Error()
	} else {
		var names []string
		for _, p := range pools {
			names = append(names, p.Name)
		}
		found.pool = pick(names, config.DefaultIncusPool)
		if found.pool == "" {
			pool.Detail = "no storage pool"
		} else {
			pool.OK, pool.Detail = true, found.pool
		}
	}
	if !pool.OK {
		pool.Fix = fixIncusInit
	}

	var nets []struct {
		Name    string `json:"name"`
		Type    string `json:"type"`
		Managed bool   `json:"managed"`
	}
	if err := a.queryJSON(ctx, "/1.0/networks", &nets); err != nil {
		bridge.Detail = err.Error()
	} else {
		var names []string
		for _, n := range nets {
			if n.Managed && n.Type == "bridge" {
				names = append(names, n.Name)
			}
		}
		found.bridge = pick(names, "incusbr0")
		if found.bridge == "" {
			bridge.Detail = "no bridge network managed by Incus"
		} else {
			bridge.OK, bridge.Detail = true, found.bridge
		}
	}
	if !bridge.OK {
		bridge.Fix = fixIncusInit
	}
	return all()
}

func (a *app) queryJSON(ctx context.Context, path string, v any) error {
	out, err := a.output(ctx, "incus", "query", "local:"+path+"?recursion=1")
	if err == nil {
		err = json.Unmarshal(out, v)
	}
	if err != nil {
		return fmt.Errorf("incus query %s: %w", path, err)
	}
	return nil
}

// pick returns want if names has it, else the first name, else "".
func pick(names []string, want string) string {
	if slices.Contains(names, want) {
		return want
	}
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

// incusAccessFix tells apart a user outside incus-admin, a session that
// predates joining it (the group database has it, this process does not),
// and a daemon that is down.
func (a *app) incusAccessFix(ctx context.Context) string {
	const down = "start the Incus daemon: sudo systemctl start incus (on a new install, then: " + fixIncusInit + ")"
	user, err := a.output(ctx, "id", "-un")
	name := strings.TrimSpace(string(user))
	if err != nil || name == "" {
		return down
	}
	if name == "root" {
		return down
	}
	session, err1 := a.output(ctx, "id", "-nG")
	db, err2 := a.output(ctx, "id", "-nG", name)
	if err1 != nil || err2 != nil {
		return down
	}
	inSession := slices.Contains(strings.Fields(string(session)), incusAdminGroup)
	inDB := slices.Contains(strings.Fields(string(db)), incusAdminGroup)
	switch {
	case inSession:
		return down
	case inDB:
		return "you joined " + incusAdminGroup + " after this session started: log out and back in, or run: sg " + incusAdminGroup + " -c 'province init'"
	default:
		return "sudo usermod -aG " + incusAdminGroup + " " + name + ", then log out and back in (or run: sg " + incusAdminGroup + " -c 'province init')"
	}
}

// sshKeyNames are the public keys init looks for, in order.
var sshKeyNames = []string{"id_ed25519.pub", "id_ecdsa.pub", "id_rsa.pub"}

func (a *app) checkSSHKey(found *initFound) initCheck {
	c := initCheck{Name: "ssh_key", Required: true}
	home := a.deps.Getenv("HOME")
	if home != "" {
		for _, n := range sshKeyNames {
			p := filepath.Join(home, ".ssh", n)
			if b, err := os.ReadFile(p); err == nil && validPubKeyFile(b) {
				found.key = p
				c.OK, c.Detail = true, p
				return c
			}
		}
	}
	c.Detail = "no public key in ~/.ssh (" + strings.Join(sshKeyNames, ", ") + ")"
	c.Fix = "ssh-keygen -t ed25519"
	return c
}

// validPubKeyFile: at least one key line, every non-comment line a key.
func validPubKeyFile(b []byte) bool {
	n := 0
	for _, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if config.CheckPublicKey(l) != nil {
			return false
		}
		n++
	}
	return n > 0
}

// writeStarter writes the starter site config: the quick start's, with
// the detected pool, bridge and key.
func writeStarter(path, home string, f initFound) error {
	key := f.key
	if home != "" {
		if rel, err := filepath.Rel(home, key); err == nil && !strings.HasPrefix(rel, "..") {
			key = "~/" + filepath.ToSlash(rel)
		}
	}
	host := "name: local, backend: incus, remote: local, network: " + yamlString(f.bridge)
	if f.pool != config.DefaultIncusPool {
		host += ", storage_pool: " + yamlString(f.pool)
	}
	body := "# Written by province init. Keep it in a private repo; see \"Site config reference\" in the README.\n" +
		"state_dir: ~/province\n" +
		"user: dev\n" +
		"ssh_public_keys: [" + yamlString(key) + "]\n" +
		"tailscale: { tag: \"tag:dev\" }\n" +
		"hosts:\n" +
		"  - { " + host + " }\n"
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Written next to path and loaded first, so a starter the loader would
	// reject never replaces anything.
	tmp, err := os.CreateTemp(dir, ".province-init-*.yaml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if _, err := config.Load(tmp.Name()); err != nil {
		return fmt.Errorf("the starter config does not load (a province bug): %w", err)
	}
	return os.Rename(tmp.Name(), path)
}

// yamlString quotes s as a YAML double-quoted scalar (JSON's syntax is a
// subset of it).
func yamlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// initNext is the commands to run next, as they can be pasted: with
// --config unless $PROVINCE_CONFIG already names the file.
func (a *app) initNext(path string) []string {
	p := "province"
	if env := a.deps.Getenv("PROVINCE_CONFIG"); env == "" || !samePath(env, path) {
		p += " --config " + shellQuote(path)
	}
	return []string{
		p + " env create demo",
		p + " env create demo --apply",
		"ssh dev@demo",
		p + " env destroy demo --yes",
	}
}

// nextNotes are the text rendering's comments on the next steps, by index.
var nextNotes = []string{"shows the plan; changes nothing", "creates the env (a minute or more)", "", ""}

func samePath(a, b string) bool {
	x, err1 := filepath.Abs(a)
	y, err2 := filepath.Abs(b)
	return err1 == nil && err2 == nil && x == y
}

// shellQuote leaves plain paths alone and single-quotes the rest.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+=:,@") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func renderInit(w io.Writer, res initResult) {
	for _, c := range res.Checks {
		status := "ok"
		switch {
		case !c.OK && c.Required:
			status = "missing"
		case !c.OK:
			status = "advised"
		}
		fmt.Fprintf(w, "%-8s %-19s %s\n", status, c.Name, c.Detail)
		if c.Fix != "" {
			fmt.Fprintf(w, "%-8s %-19s fix: %s\n", "", "", c.Fix)
		}
	}
	fmt.Fprintln(w)
	if !res.Config.Written {
		fmt.Fprintf(w, "Config %s %s\n", res.Config.Path, res.Config.Reason)
		return
	}
	fmt.Fprintf(w, "Wrote %s\n\nNext:\n", res.Config.Path)
	width := 0
	for _, n := range res.Next {
		width = max(width, len(n))
	}
	for i, n := range res.Next {
		if i < len(nextNotes) && nextNotes[i] != "" {
			fmt.Fprintf(w, "  %-*s  # %s\n", width, n, nextNotes[i])
		} else {
			fmt.Fprintf(w, "  %s\n", n)
		}
	}
}

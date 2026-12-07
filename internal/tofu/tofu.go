// Package tofu drives the OpenTofu binary for one environment directory.
package tofu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/secrets"
)

// Tofu is the subset of OpenTofu province uses. Exec implements it; how it
// reports progress (one line per command, or tofu's own stream) is set by
// Options, not by callers.
type Tofu interface {
	Init(ctx context.Context, dir string) error
	Plan(ctx context.Context, dir string) (text string, changes bool, err error)
	Apply(ctx context.Context, dir string) error
	Destroy(ctx context.Context, dir string) error
	Output(ctx context.Context, dir string) (map[string]json.RawMessage, error)
	StateRm(ctx context.Context, dir, addr string) error
	Import(ctx context.Context, dir, addr, id string) error
}

// Exec runs the tofu binary through a Runner.
type Exec struct {
	runner  run.Runner
	bin     string
	env     []string
	log     io.Writer
	verbose bool
	now     func() time.Time
	cache   string // the plugin cache dir province set, to create
}

// Options configures how Exec reports progress.
type Options struct {
	// Log receives province's progress lines; nil discards them.
	Log io.Writer
	// Verbose streams tofu's stdout and stderr to Log as they come.
	// Otherwise each command prints one line, "province: tofu apply…
	// done (7.2s)", and its output (the last 1 MiB) reaches Log only if it fails.
	Verbose bool
	// Now is the clock for the durations; nil means time.Now.
	Now func() time.Time
	// PluginCacheDir, if set, is TF_PLUGIN_CACHE_DIR for tofu unless the
	// environment already sets one; Init creates it. With an env's lock
	// file, init then takes the provider from it without the registry.
	PluginCacheDir string
}

// captureMax bounds what a quiet command keeps for its failure dump.
const captureMax = 1 << 20

// New finds tofu on PATH and prepares its environment: baseEnv without any
// Tailscale secret, plus the Proxmox API token, which reaches tofu only this
// way (never argv, never a file); an empty token (Incus hosts, which
// authenticate through the operator's incus remote) sets none. o.Log
// receives the progress output: one line per command and a failed
// command's output (the last 1 MiB), or with o.Verbose everything tofu prints. Log
// should redact secrets (the CLI's stderr writer does): a failure dump is
// tofu's raw output.
func New(r run.Runner, lookPath func(string) (string, error), baseEnv []string, token string, o Options) (*Exec, error) {
	bin, err := lookPath("tofu")
	if err != nil {
		return nil, errors.New("tofu not found on PATH: install OpenTofu (https://opentofu.org/docs/intro/install/) and retry")
	}
	log := o.Log
	if log == nil {
		log = io.Discard
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	var env []string
	cache := o.PluginCacheDir
	if cache != "" {
		// tofu runs in the env's directory: a relative path would move.
		abs, err := filepath.Abs(cache)
		if err != nil {
			return nil, fmt.Errorf("tofu plugin cache: %w", err)
		}
		cache = abs
	}
	for _, kv := range baseEnv {
		k, _, _ := strings.Cut(kv, "=")
		if k == "TF_PLUGIN_CACHE_DIR" {
			cache = ""
		}
		if k != "TF_IN_AUTOMATION" && !secrets.IsName(k) {
			env = append(env, kv)
		}
	}
	if cache != "" {
		env = append(env, "TF_PLUGIN_CACHE_DIR="+cache)
	}
	if token != "" {
		env = append(env, secrets.EnvAPIToken+"="+token)
	}
	env = append(env, "TF_IN_AUTOMATION=1")
	return &Exec{runner: r, bin: bin, env: env, log: log, verbose: o.Verbose, now: now, cache: cache}, nil
}

// exec runs one tofu command in dir. stdout, if not nil, also gets the
// command's stdout. ok decides whether err is a success (plan's exit 2);
// nil means only a nil err is. Verbose: tofu's streams go to the log as
// they come. Quiet: they are captured; the log gets "province: tofu
// <name>… " before the command starts, flushed so it shows while tofu
// runs, then "done (…)" or "failed (…)" and on failure the capture. A
// silent command prints nothing unless it fails.
func (e *Exec) exec(ctx context.Context, dir string, stdout io.Writer, ok func(error) bool, silent bool, args ...string) error {
	c := run.Cmd{Name: e.bin, Args: args, Dir: dir, Env: e.env, Stdout: e.log, Stderr: e.log}
	if stdout != nil {
		c.Stdout = stdout
	}
	if e.verbose {
		return e.runner.Run(ctx, c)
	}
	if ok == nil {
		ok = func(err error) bool { return err == nil }
	}
	capture := run.NewTail(captureMax)
	c.Stderr = capture
	if stdout != nil {
		c.Stdout = io.MultiWriter(stdout, capture)
	} else {
		c.Stdout = capture
	}
	line := "province: tofu " + phase(args) + "\u2026 "
	if !silent {
		io.WriteString(e.log, line)
		e.flush()
	}
	start := e.now()
	err := e.runner.Run(ctx, c)
	took := e.now().Sub(start).Round(100 * time.Millisecond)
	if ok(err) {
		if !silent {
			fmt.Fprintf(e.log, "done (%s)\n", took)
		}
		return err
	}
	if silent {
		io.WriteString(e.log, line)
	}
	fmt.Fprintf(e.log, "failed (%s)\n", took)
	if out := capture.String(); out != "" {
		// A cut capture already starts at a whole line (run.Tail).
		if !strings.HasSuffix(out, "\n") {
			out += "\n"
		}
		io.WriteString(e.log, out)
	}
	e.flush()
	return err
}

// phase names a command for its progress line: "state rm" for state
// subcommands, else the first argument.
func phase(args []string) string {
	if args[0] == "state" && len(args) > 1 {
		return "state " + args[1]
	}
	return args[0]
}

func (e *Exec) flush() {
	if f, ok := e.log.(interface{ Flush() error }); ok {
		_ = f.Flush()
	}
}

func (e *Exec) run(ctx context.Context, dir string, args ...string) error {
	if err := e.exec(ctx, dir, nil, nil, false, args...); err != nil {
		return fmt.Errorf("tofu %s in %s: %w", args[0], dir, err)
	}
	return nil
}

// Init implements Tofu. The plugin cache dir must exist before tofu
// uses it, so Init creates province's, with a .gitignore of everything:
// a state dir may be a git repo, and the cache holds provider binaries.
func (e *Exec) Init(ctx context.Context, dir string) error {
	if e.cache != "" {
		if err := os.MkdirAll(e.cache, 0o755); err != nil {
			return fmt.Errorf("tofu plugin cache: %w", err)
		}
		ignore := filepath.Join(e.cache, ".gitignore")
		if _, err := os.Lstat(ignore); errors.Is(err, fs.ErrNotExist) {
			if err := os.WriteFile(ignore, []byte("*\n"), 0o644); err != nil {
				return fmt.Errorf("tofu plugin cache: %w", err)
			}
		}
	}
	return e.run(ctx, dir, "init", "-input=false", "-no-color")
}

// Plan implements Tofu. Exit code 2 of -detailed-exitcode means changes.
func (e *Exec) Plan(ctx context.Context, dir string) (string, bool, error) {
	var out bytes.Buffer
	err := e.exec(ctx, dir, &out, planOK, false, "plan", "-input=false", "-no-color", "-detailed-exitcode")
	var ee *run.ExitError
	switch {
	case err == nil:
		return out.String(), false, nil
	case errors.As(err, &ee) && ee.Code == 2:
		return out.String(), true, nil
	}
	return out.String(), false, fmt.Errorf("tofu plan in %s: %w", dir, err)
}

// planOK is plan's success: exit 0, or 2 (changes).
func planOK(err error) bool {
	var ee *run.ExitError
	return err == nil || errors.As(err, &ee) && ee.Code == 2
}

// Apply implements Tofu.
func (e *Exec) Apply(ctx context.Context, dir string) error {
	return e.run(ctx, dir, "apply", "-input=false", "-no-color", "-auto-approve")
}

// Destroy implements Tofu.
func (e *Exec) Destroy(ctx context.Context, dir string) error {
	return e.run(ctx, dir, "destroy", "-input=false", "-no-color", "-auto-approve")
}

// Output implements Tofu: it returns each output's value.
func (e *Exec) Output(ctx context.Context, dir string) (map[string]json.RawMessage, error) {
	var out bytes.Buffer
	if err := e.exec(ctx, dir, &out, nil, true, "output", "-json", "-no-color"); err != nil {
		return nil, fmt.Errorf("tofu output in %s: %w", dir, err)
	}
	var raw map[string]struct {
		Value json.RawMessage `json:"value"`
	}
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		return nil, fmt.Errorf("tofu output in %s: %w", dir, err)
	}
	vals := make(map[string]json.RawMessage, len(raw))
	for k, v := range raw {
		vals[k] = v.Value
	}
	return vals, nil
}

// StateRm implements Tofu: forget addr without touching the real resource.
func (e *Exec) StateRm(ctx context.Context, dir, addr string) error {
	return e.run(ctx, dir, "state", "rm", addr)
}

// Import implements Tofu: adopt an existing resource as addr.
func (e *Exec) Import(ctx context.Context, dir, addr, id string) error {
	return e.run(ctx, dir, "import", "-input=false", "-no-color", addr, id)
}

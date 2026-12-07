package tofu

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/run/runtest"
)

const token = "province@pve!cli=FAKE-EXAMPLE-0000-1111-222233334444"

func found(string) (string, error) { return "/usr/bin/tofu", nil }

func newExec(t *testing.T, f *runtest.Fake) *Exec {
	t.Helper()
	base := []string{"PATH=/usr/bin", "HOME=/home/dev", "TS_AUTHKEY=tskey-auth-x", "TS_AUTHKEY_CI_RUNNER_7=tskey-auth-z", "TS_API_KEY=tskey-api-y",
		"PROXMOX_VE_API_TOKEN=stale", "TF_IN_AUTOMATION=0"}
	e, err := New(f, found, base, token, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func TestArgvAndEnv(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu"}, runtest.Response{Stdout: `{}`})
	e := newExec(t, f)
	ctx := context.Background()
	_ = e.Init(ctx, "/state/demo")
	_, _, _ = e.Plan(ctx, "/state/demo")
	_ = e.Apply(ctx, "/state/demo")
	_ = e.Destroy(ctx, "/state/demo")
	_, _ = e.Output(ctx, "/state/demo")
	_ = e.StateRm(ctx, "/state/demo", "proxmox_virtual_environment_container.env")
	_ = e.Import(ctx, "/state/demo", "proxmox_virtual_environment_container.env", "pve2/900")

	want := []string{
		"/usr/bin/tofu init -input=false -no-color",
		"/usr/bin/tofu plan -input=false -no-color -detailed-exitcode",
		"/usr/bin/tofu apply -input=false -no-color -auto-approve",
		"/usr/bin/tofu destroy -input=false -no-color -auto-approve",
		"/usr/bin/tofu output -json -no-color",
		"/usr/bin/tofu state rm proxmox_virtual_environment_container.env",
		"/usr/bin/tofu import -input=false -no-color proxmox_virtual_environment_container.env pve2/900",
	}
	if got := f.Commands(); !slices.Equal(got, want) {
		t.Fatalf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, c := range f.Calls() {
		if c.Dir != "/state/demo" {
			t.Errorf("%s: dir = %q", c, c.Dir)
		}
		if strings.Contains(c.String(), token) || strings.Contains(c.String(), "cli=") {
			t.Errorf("token in argv: %s", c)
		}
		if !slices.Contains(c.Env, "PROXMOX_VE_API_TOKEN="+token) || !slices.Contains(c.Env, "TF_IN_AUTOMATION=1") {
			t.Errorf("%s: env lacks token or TF_IN_AUTOMATION: %q", c, c.Env)
		}
		for _, kv := range c.Env {
			if strings.HasPrefix(kv, "TS_") || kv == "PROXMOX_VE_API_TOKEN=stale" || kv == "TF_IN_AUTOMATION=0" {
				t.Errorf("%s: env leaks %q", c, kv)
			}
		}
		if !slices.Contains(c.Env, "PATH=/usr/bin") {
			t.Errorf("%s: base env dropped", c)
		}
	}
}

func TestPlanDetailedExitCode(t *testing.T) {
	for code, want := range map[int]bool{0: false, 2: true} {
		f := &runtest.Fake{T: t}
		f.On([]string{"/usr/bin/tofu", "plan"}, runtest.Response{Stdout: "Plan: 1 to add", Code: code})
		text, changes, err := newExec(t, f).Plan(context.Background(), "/d")
		if err != nil || changes != want || text != "Plan: 1 to add" {
			t.Errorf("exit %d: text=%q changes=%v err=%v", code, text, changes, err)
		}
	}
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "plan"}, runtest.Response{Code: 1, Stderr: "Error: 401"})
	if _, _, err := newExec(t, f).Plan(context.Background(), "/d"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Errorf("exit 1: err = %v", err)
	}
}

func TestOutputParsesValues(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "output"}, runtest.Response{Stdout: `{"vmid":{"sensitive":false,"type":"number","value":105}}`})
	out, err := newExec(t, f).Output(context.Background(), "/d")
	if err != nil || string(out["vmid"]) != "105" {
		t.Fatalf("out = %v, err = %v", out, err)
	}
}

func TestApplyFailureIsAnError(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "apply"}, runtest.Response{Code: 1, Stderr: "boom"})
	if err := newExec(t, f).Apply(context.Background(), "/d"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
}

func TestMissingTofuNamesInstallStep(t *testing.T) {
	_, err := New(&runtest.Fake{T: t}, func(string) (string, error) { return "", exec.ErrNotFound }, nil, token, Options{})
	if err == nil || !strings.Contains(err.Error(), "install OpenTofu") {
		t.Fatalf("err = %v", err)
	}
}

// stepClock advances 7.2s on every reading, so each command takes 7.2s.
func stepClock() func() time.Time {
	var mu sync.Mutex
	t := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now := t
		t = t.Add(7200 * time.Millisecond)
		return now
	}
}

// flushLog records what was written and, separately, what had been written
// at the last Flush.
type flushLog struct {
	mu      sync.Mutex
	all     bytes.Buffer
	flushed string
}

func (l *flushLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all.Write(p)
}

func (l *flushLog) Flush() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flushed = l.all.String()
	return nil
}

func (l *flushLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.all.String()
}

func newQuiet(t *testing.T, f *runtest.Fake, verbose bool) (*Exec, *flushLog) {
	t.Helper()
	log := &flushLog{}
	e, err := New(f, found, []string{"PATH=/usr/bin"}, token, Options{Log: log, Verbose: verbose, Now: stepClock()})
	if err != nil {
		t.Fatal(err)
	}
	return e, log
}

func TestQuietSuccessIsOneLine(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "apply"}, runtest.Response{Stdout: "Apply complete! Resources: 1 added.\n", Stderr: "Warning: x\n"})
	e, log := newQuiet(t, f, false)
	if err := e.Apply(context.Background(), "/d"); err != nil {
		t.Fatal(err)
	}
	if got, want := log.String(), "province: tofu apply… done (7.2s)\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestQuietEachCommandNamesItself(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu"}, runtest.Response{Stdout: `{}`})
	e, log := newQuiet(t, f, false)
	ctx := context.Background()
	_ = e.Init(ctx, "/d")
	_, _, _ = e.Plan(ctx, "/d")
	_ = e.Apply(ctx, "/d")
	_ = e.Destroy(ctx, "/d")
	_, _ = e.Output(ctx, "/d")
	_ = e.StateRm(ctx, "/d", "a.b")
	_ = e.Import(ctx, "/d", "a.b", "pve2/900")
	want := ""
	for _, c := range []string{"init", "plan", "apply", "destroy", "state rm", "import"} {
		want += "province: tofu " + c + "… done (7.2s)\n"
	}
	if got := log.String(); got != want {
		t.Fatalf("log:\n%s\nwant:\n%s", got, want)
	}
}

func TestQuietFailureDumpsBothStreams(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "apply"}, runtest.Response{Code: 1, Stdout: "Plan: 1 to add\n", Stderr: "Error: boom"})
	e, log := newQuiet(t, f, false)
	err := e.Apply(context.Background(), "/d")
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v", err)
	}
	if got, want := log.String(), "province: tofu apply… failed (7.2s)\nPlan: 1 to add\nError: boom\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestQuietPlan(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "plan"}, runtest.Response{Code: 2, Stdout: "Plan: 1 to add", Stderr: "Warning: w\n"})
	e, log := newQuiet(t, f, false)
	text, changes, err := e.Plan(context.Background(), "/d")
	if err != nil || !changes || text != "Plan: 1 to add" {
		t.Fatalf("text=%q changes=%v err=%v", text, changes, err)
	}
	if got, want := log.String(), "province: tofu plan… done (7.2s)\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}

	f = &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "plan"}, runtest.Response{Code: 1, Stdout: "partial\n", Stderr: "Error: 401\n"})
	e, log = newQuiet(t, f, false)
	if _, _, err := e.Plan(context.Background(), "/d"); err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
	if got, want := log.String(), "province: tofu plan… failed (7.2s)\npartial\nError: 401\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestQuietOutput(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "output"}, runtest.Response{Stdout: `{"vmid":{"value":105}}`})
	e, log := newQuiet(t, f, false)
	out, err := e.Output(context.Background(), "/d")
	if err != nil || string(out["vmid"]) != "105" {
		t.Fatalf("out = %v, err = %v", out, err)
	}
	if log.String() != "" {
		t.Fatalf("log = %q, want empty", log.String())
	}

	f = &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "output"}, runtest.Response{Code: 1, Stderr: "Error: no state\n"})
	e, log = newQuiet(t, f, false)
	if _, err := e.Output(context.Background(), "/d"); err == nil {
		t.Fatal("no error")
	}
	if got, want := log.String(), "province: tofu output… failed (7.2s)\nError: no state\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

func TestQuietCancelClosesLineAndDumps(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "apply"}, runtest.Response{Stdout: "Creating...\n", Err: context.Canceled})
	e, log := newQuiet(t, f, false)
	if err := e.Apply(context.Background(), "/d"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if got, want := log.String(), "province: tofu apply… failed (7.2s)\nCreating...\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

// The phase line reaches the terminal before tofu starts, not only once it
// ends: final bytes cannot show this, so the check runs inside the call.
func TestQuietLineFlushedBeforeCommandRuns(t *testing.T) {
	var log *flushLog
	seen := false
	f := &runtest.Fake{T: t, OnCall: func(runtest.Call) {
		seen = true
		if !strings.HasSuffix(log.flushed, "province: tofu apply… ") {
			t.Errorf("flushed at start = %q", log.flushed)
		}
	}}
	f.On([]string{"/usr/bin/tofu", "apply"}, runtest.Response{})
	var e *Exec
	e, log = newQuiet(t, f, false)
	if err := e.Apply(context.Background(), "/d"); err != nil || !seen {
		t.Fatalf("err = %v, seen = %v", err, seen)
	}
}

func TestVerboseStreamsRawOutput(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "apply"}, runtest.Response{Stdout: "Apply complete!\n", Stderr: "Warning: x\n"})
	f.On([]string{"/usr/bin/tofu", "plan"}, runtest.Response{Code: 2, Stdout: "Plan: 1 to add\n", Stderr: "Warning: p\n"})
	e, log := newQuiet(t, f, true)
	if err := e.Apply(context.Background(), "/d"); err != nil {
		t.Fatal(err)
	}
	text, _, err := e.Plan(context.Background(), "/d")
	if err != nil || text != "Plan: 1 to add\n" {
		t.Fatalf("text=%q err=%v", text, err)
	}
	if got, want := log.String(), "Apply complete!\nWarning: x\nWarning: p\n"; got != want {
		t.Fatalf("log = %q, want %q", got, want)
	}
}

// The capture keeps the last captureMax bytes, cut at a byte offset; a cut
// inside a secret would leave a fragment the redactor cannot match. The
// dump starts at the first whole line instead (secrets hold no newline).
func TestQuietDumpOfOversizedOutputStartsAtALine(t *testing.T) {
	const cut = 10
	line := strings.Repeat("x", 99) + "\n"
	filler := strings.Repeat(line, (captureMax-len(token)-1+cut)/len(line))
	filler += strings.Repeat("y", captureMax-len(token)-1+cut-len(filler)-1) + "\n"
	stdout := token + "\n" + filler
	if len(stdout) != captureMax+cut {
		t.Fatalf("setup: len = %d", len(stdout))
	}
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu", "apply"}, runtest.Response{Code: 1, Stdout: stdout})
	e, log := newQuiet(t, f, false)
	if err := e.Apply(context.Background(), "/d"); err == nil {
		t.Fatal("no error")
	}
	got := log.String()
	if strings.Contains(got, token[cut:]) {
		t.Fatalf("dump holds a token fragment: %q", got[:200])
	}
	want := "province: tofu apply… failed (7.2s)\n(earlier output omitted)\n" + line
	if !strings.HasPrefix(got, want) || !strings.HasSuffix(got, "y\n") {
		t.Fatalf("dump starts %q", got[:min(len(got), 200)])
	}
}

// With a plugin cache dir and no TF_PLUGIN_CACHE_DIR of the operator's,
// tofu gets the cache, created before init: with the env's lock file,
// init then needs no network.
func TestPluginCacheDir(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "state", ".tofu-plugin-cache")
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu"}, runtest.Response{})
	e, err := New(f, found, []string{"PATH=/usr/bin"}, "", Options{PluginCacheDir: cache})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Init(context.Background(), "/state/demo"); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(cache); err != nil || !st.IsDir() {
		t.Fatalf("cache dir not created: %v", err)
	}
	if c := f.Calls(); len(c) != 1 || !slices.Contains(c[0].Env, "TF_PLUGIN_CACHE_DIR="+cache) {
		t.Fatalf("calls = %+v", c)
	}
}

// The operator's own TF_PLUGIN_CACHE_DIR wins.
func TestPluginCacheDirKeepsTheOperators(t *testing.T) {
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu"}, runtest.Response{})
	e, err := New(f, found, []string{"TF_PLUGIN_CACHE_DIR=/home/dev/.tofu-cache"}, "", Options{PluginCacheDir: filepath.Join(t.TempDir(), "x")})
	if err != nil {
		t.Fatal(err)
	}
	_ = e.Init(context.Background(), "/state/demo")
	env := f.Calls()[0].Env
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "TF_PLUGIN_CACHE_DIR=") {
			n++
		}
	}
	if n != 1 || !slices.Contains(env, "TF_PLUGIN_CACHE_DIR=/home/dev/.tofu-cache") {
		t.Fatalf("env = %q", env)
	}
}

// tofu runs in the env's directory: a relative state_dir must not move
// the cache. A state dir kept in git does not get provider binaries.
func TestPluginCacheDirIsAbsoluteAndIgnored(t *testing.T) {
	t.Chdir(t.TempDir())
	f := &runtest.Fake{T: t}
	f.On([]string{"/usr/bin/tofu"}, runtest.Response{})
	e, err := New(f, found, nil, "", Options{PluginCacheDir: filepath.Join("state", ".tofu-plugin-cache")})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Init(context.Background(), "/state/demo"); err != nil {
		t.Fatal(err)
	}
	abs, _ := filepath.Abs(filepath.Join("state", ".tofu-plugin-cache"))
	if !slices.Contains(f.Calls()[0].Env, "TF_PLUGIN_CACHE_DIR="+abs) {
		t.Fatalf("env = %q", f.Calls()[0].Env)
	}
	if b, err := os.ReadFile(filepath.Join(abs, ".gitignore")); err != nil || string(b) != "*\n" {
		t.Fatalf(".gitignore = %q, %v", b, err)
	}
}

package cli

import (
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/env"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/run"
	"github.com/wellavelino/province/internal/secrets"
	"github.com/wellavelino/province/internal/tailscale"
	"github.com/wellavelino/province/internal/tofu"
)

// Deps holds everything a command touches outside the process, so tests can
// replace each piece with a fake.
type Deps struct {
	Getenv     func(string) string
	Unsetenv   func(string) // removes a secret variable once read; may be nil
	Now        func() time.Time
	Runner     run.Runner
	NewTofu    func(o tofu.Options) (tofu.Tofu, error)
	NewIncus   func(h config.Host, log io.Writer) incus.Client
	NewTailnet func(apiKey, tailnet string) env.Tailnet
	LookPath   func(string) (string, error) // province init's PATH checks
}

// DefaultDeps returns the real implementations. Secret variables (the
// fixed names here, every TS_AUTHKEY_<SUFFIX>, each host's token_env once
// the config is loaded) are removed from the process environment after
// they are read, so no child process (ssh, tofu, installers) inherits
// them; tofu gets its token
// explicitly. Getenv remembers every value it read, so a removed variable
// still reads back.
func DefaultDeps() Deps {
	var mu sync.Mutex
	held := map[string]string{}
	getenv := func(k string) string {
		mu.Lock()
		defer mu.Unlock()
		if v, ok := held[k]; ok {
			return v
		}
		v, ok := os.LookupEnv(k)
		if ok {
			held[k] = v
		}
		return v
	}
	unsetenv := func(k string) {
		getenv(k)
		os.Unsetenv(k)
	}
	for _, n := range secrets.Names {
		unsetenv(n)
	}
	for _, kv := range os.Environ() { // per-host auth keys, named in the config or not
		if k, _, _ := strings.Cut(kv, "="); secrets.IsName(k) {
			unsetenv(k)
		}
	}
	local := run.Local{}
	return Deps{
		Getenv:   getenv,
		Unsetenv: unsetenv,
		Now:      time.Now,
		Runner:   local,
		NewTofu: func(o tofu.Options) (tofu.Tofu, error) {
			return tofu.New(local, exec.LookPath, os.Environ(), "", o)
		},
		NewIncus: func(h config.Host, log io.Writer) incus.Client {
			return &incus.CLI{Runner: local, Remote: h.Remote, Project: h.Project, Log: log}
		},
		NewTailnet: func(apiKey, tailnet string) env.Tailnet {
			return tailscale.New(apiKey, tailnet)
		},
		LookPath: exec.LookPath,
	}
}

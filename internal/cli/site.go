package cli

import (
	"io"
	"path/filepath"
	"strings"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/env"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/secrets"
	"github.com/wellavelino/province/internal/tofu"
)

// site is the loaded config and secrets of one invocation.
type site struct {
	cfg     *config.Config
	secrets secrets.Secrets
}

func (a *app) loadSite() (*site, error) {
	cfg, err := config.Load(a.configPath)
	if err != nil {
		return nil, &errs.Error{Kind: errs.Refused, Err: err}
	}
	// Register every host's auth key with the redactor and drop it from the
	// environment (TS_AUTHKEY itself is handled at start).
	s := secrets.FromEnv(a.deps.Getenv)
	for _, h := range cfg.Hosts {
		n := h.AuthKeyVar()
		if n == secrets.EnvAuthKey {
			continue
		}
		v := a.deps.Getenv(n)
		a.red.Add(v)
		if a.deps.Unsetenv != nil {
			a.deps.Unsetenv(n)
		}
		if s.AuthKeys == nil {
			s.AuthKeys = map[string]string{}
		}
		s.AuthKeys[n] = strings.TrimSpace(v)
	}
	return &site{cfg: cfg, secrets: s}, nil
}

// pluginCache is the tofu plugin cache under state_dir: a dot name, which
// no env can have.
const pluginCache = ".tofu-plugin-cache"

func (a *app) tofu(stateDir string) func(config.Host) (tofu.Tofu, error) {
	return func(config.Host) (tofu.Tofu, error) {
		tf, err := a.deps.NewTofu(tofu.Options{Log: a.stderr, Verbose: a.verbose, Now: a.deps.Now,
			PluginCacheDir: filepath.Join(stateDir, pluginCache)})
		if err != nil {
			return nil, &errs.Error{Kind: errs.Preflight, Err: err}
		}
		return tf, nil
	}
}

func (a *app) incus(log io.Writer) func(config.Host) incus.Client {
	return func(h config.Host) incus.Client { return a.deps.NewIncus(h, log) }
}

// guestLog is where the env manager's guest commands stream:
// stderr with --verbose, else only the guests' step lines (stepLines).
func (a *app) guestLog() io.Writer {
	if a.verbose {
		return a.stderr
	}
	return &stepLines{w: a.stderr}
}

// manager builds an env.Manager.
func (a *app) manager() (*env.Manager, error) {
	s, err := a.loadSite()
	if err != nil {
		return nil, err
	}
	return a.managerFor(s), nil
}

func (a *app) managerFor(s *site) *env.Manager {
	m := &env.Manager{
		Cfg:     s.cfg,
		Secrets: s.secrets,
		Tofu:    a.tofu(s.cfg.StateDir),
		Incus:   a.incus(a.guestLog()),
		Now:     a.deps.Now,
		Log:     a.stderr,
	}
	if s.secrets.APIKey != "" {
		m.Tailnet = a.deps.NewTailnet(s.secrets.APIKey, s.secrets.Tailnet)
	}
	return m
}

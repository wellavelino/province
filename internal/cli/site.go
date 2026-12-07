package cli

import (
	"io"
	"path/filepath"
	"strings"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/env"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/hostops"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/move"
	"github.com/wellavelino/province/internal/proxmox"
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
	// Register every configured token with the redactor and drop it from
	// the environment, whether or not this command needs it.
	for _, h := range cfg.ProxmoxHosts() {
		a.red.AddToken(a.deps.Getenv(h.TokenEnv))
		if a.deps.Unsetenv != nil {
			a.deps.Unsetenv(h.TokenEnv)
		}
	}
	// Likewise every host's auth key (TS_AUTHKEY itself is handled at start).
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

// token returns host h's API token; a missing or malformed one is refused.
func (a *app) token(h config.Host) (string, error) {
	t, err := secrets.Token(a.deps.Getenv, h.TokenEnv, h.Name)
	if err != nil {
		return "", &errs.Error{Kind: errs.Refused, Err: err}
	}
	return t, nil
}

func (a *app) client() func(config.Host) (proxmox.Client, error) {
	return func(h config.Host) (proxmox.Client, error) {
		t, err := a.token(h)
		if err != nil {
			return nil, err
		}
		return a.deps.NewClient(h, t), nil
	}
}

// pluginCache is the tofu plugin cache under state_dir: a dot name, which
// no env can have.
const pluginCache = ".tofu-plugin-cache"

func (a *app) tofu(stateDir string) func(config.Host) (tofu.Tofu, error) {
	return func(h config.Host) (tofu.Tofu, error) {
		// Incus hosts authenticate through the operator's incus remote; tofu
		// gets no token for them.
		var t string
		if !h.IsIncus() {
			var err error
			if t, err = a.token(h); err != nil {
				return nil, err
			}
		}
		tf, err := a.deps.NewTofu(t, tofu.Options{Log: a.stderr, Verbose: a.verbose, Now: a.deps.Now,
			PluginCacheDir: filepath.Join(stateDir, pluginCache)})
		if err != nil {
			return nil, &errs.Error{Kind: errs.Preflight, Err: err}
		}
		return tf, nil
	}
}

// host and incus build clients whose commands stream their stderr to log;
// a nil log streams nothing (the failure still carries its tail).
func (a *app) host(log io.Writer) func(config.Host) hostops.Host {
	return func(h config.Host) hostops.Host { return a.deps.NewHost(h, log) }
}

func (a *app) incus(log io.Writer) func(config.Host) incus.Client {
	return func(h config.Host) incus.Client { return a.deps.NewIncus(h, log) }
}

// guestLog is where the env manager's host and guest commands stream:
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
		Client:  a.client(),
		Host:    a.host(a.guestLog()),
		Incus:   a.incus(a.guestLog()),
		Now:     a.deps.Now,
		Log:     a.stderr,
	}
	if s.secrets.APIKey != "" {
		m.Tailnet = a.deps.NewTailnet(s.secrets.APIKey, s.secrets.Tailnet)
	}
	return m
}

func (a *app) moverFor(s *site) *move.Mover {
	return &move.Mover{
		Cfg:    s.cfg,
		Client: a.client(),
		// vzdump progress is the only sign of life on a long move.
		Host:   a.host(a.stderr),
		Runner: a.deps.Runner,
		Now:    a.deps.Now,
		Log:    a.stderr,
	}
}

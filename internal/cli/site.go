package cli

import (
	"io"
	"strings"
	"sync"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/env"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
	"github.com/wellavelino/province/internal/secrets"
	"github.com/wellavelino/province/internal/virtax"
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

func (a *app) incus(log io.Writer) func(config.Host) incus.Client {
	var mu sync.Mutex
	clients := map[string]incus.Client{}
	return func(h config.Host) incus.Client {
		key := h.Name + "\x00" + h.Remote + "\x00" + h.Project
		mu.Lock()
		defer mu.Unlock()
		if c, ok := clients[key]; ok {
			return c
		}
		c := a.deps.NewIncus(h, log)
		clients[key] = c
		return c
	}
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
	log := a.guestLog()
	m := &env.Manager{
		Cfg:     s.cfg,
		Secrets: s.secrets,
		Incus:   a.incus(log),
		Virtax: func(config.Host) *virtax.Client {
			return &virtax.Client{Runner: a.deps.Runner, Log: log}
		},
		Now: a.deps.Now,
		Log: a.stderr,
	}
	if s.secrets.APIKey != "" {
		m.Tailnet = a.deps.NewTailnet(s.secrets.APIKey, s.secrets.Tailnet)
	}
	return m
}

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/wellavelino/province/internal/agent"
	"github.com/wellavelino/province/internal/door"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
)

func (a *app) groupMCPCmd() *cobra.Command {
	var (
		envs, doors, keys []string
		prefix            string
		most              int
		keep, inner       bool
		internet          bool
	)
	cmd := &cobra.Command{
		Use:   "mcp --env <name>... [-- <check>...]",
		Short: "Let an AI agent copy the environments you name, as an MCP server on stdin and stdout",
		Long: `Serve an AI agent that supports MCP, such as Claude Code or Cursor. It can copy
the environments you name, run commands in its copies, have a copy checked, and
throw copies away. It reaches only copies it made itself. When it disconnects,
its copies are removed.

The check is a command of yours that judges one copy, from this computer. It
gets the copy's name in PROVINCE_COPY and the moment of the copy in
PROVINCE_TAKEN_AT, and exits with 0 if the copy is right. The agent sees what
it prints.

A copy reaches nothing outside itself but the services you open with --door,
such as --door app=wiki.corp.example:443; repeat it for more. With
--key wiki.corp.example=WIKI_KEY province puts the key of that service into the
calls, and the copy never gets it. With --internet a copy
reaches everything.`,
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			var check []string
			if n := cmd.ArgsLenAtDash(); n >= 0 {
				args, check = args[:n], args[n:]
				if len(check) == 0 {
					return errs.Refusedf("there is no check after --")
				}
			}
			switch {
			case len(args) > 0:
				return errs.Refusedf("unexpected %q: the check goes after --", args[0])
			case a.json:
				return errs.Refusedf("group mcp has no --json: it speaks MCP")
			case most < 1 || most > 20:
				return errs.Refusedf("--max must be from 1 to 20")
			}
			if len(check) > 0 {
				if _, err := exec.LookPath(check[0]); err != nil {
					return errs.Refusedf("the check after --: %v", err)
				}
			}
			open, reach, err := parseDoors(doors, envs)
			if err != nil {
				return err
			}
			var all []door.Service
			for _, services := range open {
				all = append(all, services...)
			}
			secret, err := door.ParseKeys(keys, all, a.deps.Getenv)
			if err != nil {
				return err
			}
			a.red.Add(secret.Values()...)
			for i, line := range reach {
				name, _, _ := strings.Cut(line, ":")
				if key, ok := secret[name]; ok {
					reach[i] += " (over HTTPS, with a placeholder in the header " + key.Header + " in the form the service expects, such as " + key.Example() + ": the real key is put in on the way)"
				}
			}
			if !inner {
				return a.inOwnSession(cmd.Context())
			}
			a.stderr = tolerant{a.stderr}
			m, err := a.manager()
			if err != nil {
				return err
			}
			if err := m.GroupForkCheck(cmd.Context(), envs, []string{prefix + "-1000"}); err != nil {
				return err
			}
			s := &agent.Server{
				Version:  version(),
				Envs:     envs,
				Prefix:   prefix,
				Max:      most,
				Keep:     keep,
				Reach:    reach,
				Internet: internet,
				Now:      a.deps.Now,
				Logf: func(format string, args ...any) {
					fmt.Fprintln(a.stderr, "province: "+escapeControl(fmt.Sprintf(format, args...)))
				},
				Find: m.GroupID,
				Fork: func(ctx context.Context, names []string) (time.Time, map[string]string, error) {
					res, err := m.GroupFork(ctx, envs, names)
					ids := map[string]string{}
					if res != nil {
						for _, g := range res.Copies {
							ids[g.Name] = g.ID()
						}
					}
					if err != nil {
						return time.Time{}, ids, err
					}
					if internet {
						if err := m.GroupOpen(ctx, names); err != nil {
							clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
							defer cancel()
							gone, derr := m.GroupDestroy(clean, names)
							for _, name := range gone.Destroyed {
								delete(ids, name)
							}
							return time.Time{}, ids, errors.Join(err, derr)
						}
					}
					return res.TakenAt, ids, nil
				},
				Exec: func(ctx context.Context, name, env string, out io.Writer, argv ...string) (int, error) {
					w := a.red.Writer(out)
					err := m.GroupExec(ctx, name, env, nil, w, w, argv...)
					_ = w.Flush()
					var ee *run.ExitError
					if errors.As(err, &ee) && ee.Code > 0 && ee.Code != vxExecFailed {
						return ee.Code, nil
					}
					return 0, err
				},
				Destroy: func(ctx context.Context, name string) error {
					_, err := m.GroupDestroy(ctx, []string{name})
					return err
				},
			}
			if len(check) > 0 {
				s.Check = func(ctx context.Context, name string, at time.Time, out io.Writer) (int, error) {
					w := a.red.Writer(out)
					err := runCommand(ctx, check, w, "PROVINCE_COPY="+name, takenAtVar(at))
					_ = w.Flush()
					var ee *exec.ExitError
					if ctx.Err() == nil && errors.As(err, &ee) && ee.ExitCode() > 0 {
						return ee.ExitCode(), nil
					}
					return 0, err
				}
			}
			if len(open) > 0 {
				s.Doors = func(ctx context.Context, name string, opened func()) error {
					ctx, cancel := context.WithCancel(ctx)
					defer cancel()
					ended := make(chan error, len(open))
					var shut atomic.Int64
					shut.Store(int64(len(open)))
					for env, services := range open {
						go func() {
							err := m.GroupDoor(ctx, []string{name}, env, services, secret, func() {
								if shut.Add(-1) == 0 {
									opened()
								}
							})
							cancel() // one that fails closes all
							ended <- err
						}()
					}
					var all []error
					for range open {
						all = append(all, <-ended)
					}
					return errors.Join(all...)
				}
			}
			defer ignoreClosedPipes()()
			return s.Run(cmd.Context(), &mcp.IOTransport{Reader: os.Stdin, Writer: os.Stdout})
		}),
	}
	cmd.Flags().StringArrayVar(&envs, "env", nil, "environment the agent may copy (repeatable; a copy holds them all)")
	cmd.Flags().StringArrayVar(&doors, "door", nil, "service that a copy may reach, <env>=<name>:<port> or <env>=<name>:<port>=<host>:<port> (repeatable)")
	cmd.Flags().StringArrayVar(&keys, "key", nil, keyUsage)
	cmd.Flags().StringVar(&prefix, "name", "agent", "copies are named <name>-1, <name>-2 and so on")
	cmd.Flags().IntVar(&most, "max", 3, "how many copies the agent may have at once")
	cmd.Flags().BoolVar(&keep, "keep", false, "keep the copies when the agent disconnects")
	cmd.Flags().BoolVar(&internet, "internet", false, "give the copies full internet access, as group open does")
	cmd.Flags().BoolVar(&inner, "inner", false, "")
	_ = cmd.Flags().MarkHidden("inner")
	return cmd
}

// parseDoors reads --door values. It returns the services by env, and a line
// for the agent about each.
func parseDoors(doors, envs []string) (map[string][]door.Service, []string, error) {
	open, reach, seen := map[string][]door.Service{}, []string(nil), map[string]bool{}
	for _, d := range doors {
		name, to, ok := strings.Cut(d, "=")
		if !ok || !slices.Contains(envs, name) {
			return nil, nil, errs.Refusedf("--door %q must be <env>=<name>:<port>, with one of the --env names", d)
		}
		s, err := door.Parse(to)
		if err != nil {
			return nil, nil, err
		}
		line := net.JoinHostPort(s.Name, strconv.Itoa(s.Port)) + " from " + name
		if seen[line] {
			return nil, nil, errs.Refusedf("--door %s is given twice", d)
		}
		seen[line] = true
		open[name], reach = append(open[name], s), append(reach, line)
	}
	return open, reach, nil
}

// inOwnSession runs this command once more, with --inner, in a session of its
// own and waits for it. An MCP client kills its server soon after it is done
// with it. The killed one is then only this process: the other still resumes
// envs it has paused, sees that its input has ended, and removes the copies.
func (a *app) inOwnSession(ctx context.Context) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	argv := slices.Clone(os.Args[1:])
	at := slices.Index(argv, "--")
	if at < 0 {
		at = len(argv)
	}
	c := exec.Command(self, slices.Insert(argv, at, "--inner")...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	defer context.AfterFunc(ctx, func() { _ = c.Process.Signal(syscall.SIGTERM) })()
	err = c.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		return guestExit{err, ee.ExitCode()} // it has said why
	}
	return err
}

// tolerant is a writer whose errors don't matter: the agent's program reads
// stderr, and what vx prints must not fail once that program is gone.
type tolerant struct{ io.Writer }

func (t tolerant) Write(p []byte) (int, error) {
	_, _ = t.Writer.Write(p)
	return len(p), nil
}

// ignoreClosedPipes keeps a write to a closed stdout or stderr from ending
// province: the client that read them is gone, but copies are still there.
func ignoreClosedPipes() (stop func()) {
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGPIPE)
	return func() { signal.Stop(c) }
}

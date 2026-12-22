package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/wellavelino/province/internal/door"
	"github.com/wellavelino/province/internal/env"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
)

func (a *app) groupCmd() *cobra.Command {
	c := &cobra.Command{Use: "group", Short: "Copy running environments together, each copy on a sealed network (virtax hosts)"}
	c.AddCommand(a.groupForkCmd(), a.groupListCmd(), a.groupShowCmd(), a.groupExecCmd(), a.groupTunnelCmd(), a.groupDoorCmd(), a.groupDestroyCmd())
	return c
}

func atLeastArgs(n int, usage string) cobra.PositionalArgs {
	return func(_ *cobra.Command, args []string) error {
		if len(args) < n {
			return errs.Refusedf("expected %s", usage)
		}
		return nil
	}
}

func (a *app) groupForkCmd() *cobra.Command {
	var envs []string
	cmd := &cobra.Command{
		Use:   "fork <copy>... --env <name> --env <name>",
		Short: "Copy running environments as they are at one moment, memory included, once per copy name",
		Args:  atLeastArgs(1, "the name of at least one copy"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			// A closed terminal must not leave the envs paused.
			ctx, stop := orHangup(cmd.Context())
			defer stop()
			res, err := m.GroupFork(ctx, envs, args)
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "Copied %s on %s as of %s\n", strings.Join(res.Envs, ", "), res.Host, res.TakenAt.Format("2006-01-02T15:04:05.000Z07:00"))
				for _, e := range res.Envs {
					fmt.Fprintf(w, "  %s stood still for %d ms\n", e, res.PausedMs[e])
				}
				for _, g := range res.Copies {
					printGroup(w, g)
				}
			})
		}),
	}
	cmd.Flags().StringArrayVar(&envs, "env", nil, "environment to copy (repeatable)")
	return cmd
}

// orHangup is ctx, canceled also when the terminal closes, unless nohup or the
// like asked to go on then.
func orHangup(ctx context.Context) (context.Context, context.CancelFunc) {
	if signal.Ignored(syscall.SIGHUP) {
		return ctx, func() {}
	}
	return signal.NotifyContext(ctx, syscall.SIGHUP)
}

func printGroup(w io.Writer, g *env.GroupCopy) {
	state := ""
	if !g.Ready {
		state = ", cut off while it was made: destroy it"
	}
	fmt.Fprintf(w, "%s (%s, network %s%s)\n", g.Name, g.Host, dash(g.Network), state)
	for _, gm := range g.Machines {
		fmt.Fprintf(w, "  %s  %s\n", gm.Env, dash(gm.Instance))
	}
}

func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func (a *app) groupListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the copies made by group fork",
		Args:  exactArgs(0),
		RunE: a.action(func(*cobra.Command, []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			copies, err := m.GroupList()
			if err != nil {
				return err
			}
			return a.emit(map[string]any{"copies": copies}, func(w io.Writer) {
				if len(copies) == 0 {
					fmt.Fprintln(w, "No copies")
					return
				}
				tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "NAME\tHOST\tENVS\tCREATED\tREADY")
				for _, g := range copies {
					var envs []string
					for _, gm := range g.Machines {
						envs = append(envs, gm.Env)
					}
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%t\n", g.Name, g.Host, strings.Join(envs, ","), g.CreatedAt.Format("2006-01-02 15:04"), g.Ready)
				}
				tw.Flush()
			})
		}),
	}
}

func (a *app) groupShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <copy>",
		Short: "Show the machines of a copy",
		Args:  exactArgs(1, "copy"),
		RunE: a.action(func(_ *cobra.Command, args []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			g, err := m.GroupShow(args[0])
			if err != nil {
				return err
			}
			return a.emit(g, func(w io.Writer) { printGroup(w, g) })
		}),
	}
}

// guestExit is a command run in a copy that failed: province ends with its
// exit code and adds nothing to what the command printed.
type guestExit struct {
	error
	code int
}

func (g guestExit) Unwrap() error { return g.error }

// vxExecFailed is the exit code of vx machine exec when it failed itself.
const vxExecFailed = 125

func (a *app) groupExecCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "exec <copy> <env> -- <command>...",
		Short: "Run a command as root in one machine of a copy, and end with its exit code",
		Args:  atLeastArgs(3, "<copy> <env> -- <command>"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			if a.json {
				return errs.Refusedf("group exec prints what the command prints: run it without --json, before the --")
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			out := a.red.Writer(a.stdout)
			err = m.GroupExec(cmd.Context(), args[0], args[1], a.deps.Stdin, out, a.stderr, args[2:]...)
			if ferr := out.Flush(); err == nil {
				err = ferr
			}
			var ee *run.ExitError
			if errors.As(err, &ee) && ee.Code > 0 && ee.Code != vxExecFailed {
				return guestExit{err, ee.Code}
			}
			return err
		}),
	}
}

func (a *app) groupDestroyCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "destroy <copy>... --yes",
		Short: "Remove copies with their machines, disks and networks; the environments they were made from stay",
		Args:  atLeastArgs(1, "the name of at least one copy"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errs.Refusedf("group destroy %s cannot be undone: pass --yes", strings.Join(args, " "))
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.GroupDestroy(cmd.Context(), args)
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "Destroyed %s\n", strings.Join(res.Destroyed, ", "))
			})
		}),
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm")
	return cmd
}

func (a *app) groupTunnelCmd() *cobra.Command {
	var listen int
	cmd := &cobra.Command{
		Use:   "tunnel <copy> <env> <port> [--listen <local-port>]",
		Short: "Reach a port of one machine of a copy at a local port, until Ctrl-C",
		Args:  exactArgs(3, "copy", "env", "port"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			port, err := strconv.Atoi(args[2])
			if err != nil || port < 1 || port > 65535 || listen < 0 || listen > 65535 {
				return errs.Refusedf("group tunnel needs a port from 1 to 65535; --listen too, or 0 for a free one")
			}
			if a.json {
				return errs.Refusedf("group tunnel has no --json: it runs until Ctrl-C")
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			// vx would go on listening after a closed terminal.
			ctx, stop := orHangup(cmd.Context())
			defer stop()
			err = m.GroupTunnel(ctx, args[0], args[1], port, listen, a.stderr)
			if ctx.Err() != nil {
				return nil // Ctrl-C is how a tunnel ends
			}
			return err
		}),
	}
	cmd.Flags().IntVar(&listen, "listen", 0, "local port to listen on (default: a free one, printed on stderr)")
	return cmd
}

func (a *app) groupDoorCmd() *cobra.Command {
	var (
		envName string
		to      []string
		lasts   time.Duration
	)
	cmd := &cobra.Command{
		Use:   "door <copy>... --env <name> --to <service>:<port>",
		Short: "Let one machine of a copy reach the services you name, such as one on your tailnet, until Ctrl-C",
		Long: `Let one machine of a copy reach the services you name, until Ctrl-C.

The copy stays sealed: province makes each connection itself, from this
computer, so a service on your tailnet or intranet works if you can reach it
here. Each connection is printed. To send a name to a stand-in instead, use
--to payments.example.com:443=localhost:9000.`,
		Args: atLeastArgs(1, "the name of at least one copy"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			if envName == "" || len(to) == 0 {
				return errs.Refusedf("group door needs --env, the machine to open, and --to <service>:<port>")
			}
			if a.json {
				return errs.Refusedf("group door has no --json: it runs until Ctrl-C")
			}
			if lasts < 0 {
				return errs.Refusedf("--for %s is negative", lasts)
			}
			services := make([]door.Service, 0, len(to))
			seen := map[string]bool{}
			for _, arg := range to {
				s, err := door.Parse(arg)
				if err != nil {
					return err
				}
				key := net.JoinHostPort(s.Name, strconv.Itoa(s.Port))
				if seen[key] {
					return errs.Refusedf("--to %s is given twice", key)
				}
				seen[key] = true
				services = append(services, s)
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			ctx, stop := orHangup(cmd.Context())
			defer stop()
			if lasts > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, lasts)
				defer cancel()
			}
			return m.GroupDoor(ctx, args, envName, services)
		}),
	}
	cmd.Flags().StringVar(&envName, "env", "", "the env whose machine in the copy gets the door")
	cmd.Flags().StringArrayVar(&to, "to", nil, "a service, <name>:<port> or <name>:<port>=<host>:<port>; repeat for more")
	cmd.Flags().DurationVar(&lasts, "for", 0, "close by itself after this time, such as 10m")
	return cmd
}

package cli

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"github.com/wellavelino/province/internal/config"

	"github.com/wellavelino/province/internal/env"
	"github.com/wellavelino/province/internal/errs"
)

func (a *app) envCmd() *cobra.Command {
	c := &cobra.Command{Use: "env", Short: "Manage throwaway environments (containers and VMs on Incus)"}
	c.AddCommand(a.envCreateCmd(), a.envListCmd(), a.envShowCmd(), a.envDestroyCmd(), a.envForkCmd(), a.envSnapshotCmd(), a.envRollbackCmd(), a.envExposeCmd(), a.envUnexposeCmd(), a.envProvisionCmd(), a.envProtectCmd(), a.envGCCmd())
	return c
}

// guestColumn names a guest in a table cell: its instance name, or "-" before it exists.
func guestColumn(instance string) string {
	if instance != "" {
		return instance
	}
	return "-"
}

func printRecipe(w io.Writer, r *env.Recipe) {
	if r == nil {
		return
	}
	fmt.Fprintf(w, "recipe %s\n", r.Name)
	if len(r.Packages) > 0 {
		fmt.Fprintf(w, "  packages  %s\n", strings.Join(r.Packages, " "))
	}
	if len(r.Tools) > 0 {
		fmt.Fprintf(w, "  tools     %s\n", strings.Join(r.Tools, " "))
	}
	if r.Dotfiles != "" {
		fmt.Fprintf(w, "  dotfiles  %s\n", r.Dotfiles)
	}
	for _, c := range r.Run {
		fmt.Fprintf(w, "  run       %s\n", c)
	}
}

// printImage prints the auto-baked image a create used, or on a plan,
// whether its apply bakes one.
func printImage(w io.Writer, i *env.ImageResult) {
	switch {
	case i == nil:
	case i.Action == env.ImageWouldBake:
		fmt.Fprintf(w, "image %s (not baked yet: --apply bakes it first, a few minutes)\n", i.Alias)
	case i.Action == env.ImageWouldUse:
		fmt.Fprintf(w, "image %s (baked)\n", i.Alias)
	case i.Action == env.ImageBaked:
		fmt.Fprintf(w, "Image %s (baked in %s)\n", i.Alias, time.Duration(i.BakeMs)*time.Millisecond)
	default:
		fmt.Fprintf(w, "Image %s (%s)\n", i.Alias, i.Action)
	}
}

func (a *app) envCreateCmd() *cobra.Command {
	var ttl string
	var o env.CreateOpts
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Plan (default) or, with --apply, create and bootstrap an environment",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			// Before the config loads; env.Create checks vm against the host.
			if err := env.CheckKind(o.Kind); err != nil {
				return err
			}
			if cmd.Flags().Changed("ttl") {
				d, err := parseTTL(ttl)
				if err != nil {
					return err
				}
				o.TTL = d
			}
			if o.Expose != 0 && !o.Yes {
				return errs.Refusedf("env create %s --expose %d publishes port %d to the public internet (Tailscale Funnel): pass --yes", args[0], o.Expose, o.Expose)
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			o.Name = args[0]
			res, err := m.Create(cmd.Context(), o)
			if err != nil {
				if res != nil && res.SSH != "" && !a.json {
					// The env is usable: stdout says how to reach it.
					if perr := a.print(escapeControl(res.SSH + "\n")); perr != nil {
						return errors.Join(err, perr)
					}
				}
				return err
			}
			return a.emit(res, func(w io.Writer) {
				// Warnings went to stderr as they happened.
				if res.Status == env.StatusBootstrapped {
					fmt.Fprintf(w, "Created %s on %s (%s), tailnet IP %s\n%s\n", res.Name, res.Host, env.GuestRef(res.Instance), res.TailscaleIP, res.SSH)
					if res.Recipe != nil {
						fmt.Fprintf(w, "Applied recipe %s\n", res.Recipe.Name)
					}
					printImage(w, res.Image)
					if res.PublicURL != "" {
						fmt.Fprintf(w, "Public (internet): %s -> port %d\n", res.PublicURL, res.ExposePort)
					}
					if s := createOptions(res); s != "" {
						fmt.Fprintf(w, "Options: %s\n", s)
					}
					return
				}
				fmt.Fprintf(w, "%s\n", strings.TrimRight(res.Plan, "\n"))
				printRecipe(w, res.Recipe)
				printImage(w, res.Image)
				if s := createOptions(res); s != "" {
					fmt.Fprintf(w, "Options for --apply: %s\n", s)
				}
				fmt.Fprintf(w, "Planned %s on %s as %s (dry run; nothing written). Re-run with --apply and the same flags to create it.\n", res.Name, res.Host, env.GuestRef(res.Name))
			})
		}),
	}
	fl := cmd.Flags()
	fl.StringVar(&o.Kind, "kind", "", "guest kind: lxc (container) or vm (default: the recorded one, then lxc; vm, and only vm, on an untrusted host)")
	fl.StringVar(&o.Host, "host", "", "host name from the site config (default: defaults.host)")
	fl.IntVar(&o.CPU, "cpu", 0, "CPU cores (default: defaults.cpu)")
	fl.IntVar(&o.RAM, "ram", 0, "memory in MiB (default: defaults.ram)")
	fl.IntVar(&o.Disk, "disk", 0, "root disk in GiB (default: defaults.disk)")
	fl.BoolVar(&o.Docker, "docker", false, "install Docker in the guest")
	fl.IntVar(&o.Expose, "expose", 0, "publish this guest port on the public internet through Tailscale Funnel (https://<name>.<tailnet>.ts.net/); refused on untrusted hosts")
	fl.StringVar(&o.Recipe, "recipe", "", "recipe from the site config to apply after bootstrap (default: the recorded one, then defaults.recipe; none for none)")
	fl.BoolVar(&o.Apply, "apply", false, "apply the plan and bootstrap the guest")
	fl.StringVar(&ttl, "ttl", "", "time to live, counted from the end of the --apply bootstrap, a `duration` such as 2h, 24h or 7d; env gc --yes destroys the env once it has expired (untrusted hosts: at most, and by default, their max_ttl)")
	fl.BoolVar(&o.Protect, "protect", false, "protect the env: env destroy and env gc refuse it until env protect --off (refused on untrusted hosts)")
	fl.BoolVar(&o.Yes, "yes", false, "confirm publishing a port on the public internet (--expose, or a port already recorded on the env)")
	return cmd
}

// createOptions lists a create's docker, ttl and protection choices, or
// is "" when it has none.
func createOptions(res *env.CreateResult) string {
	var parts []string
	if res.Docker {
		parts = append(parts, "docker")
	}
	switch {
	case !res.ExpiresAt.IsZero():
		parts = append(parts, fmt.Sprintf("ttl %s (expires %s)", shortTTL(res.TTL), res.ExpiresAt.Format(time.RFC3339)))
	case res.TTL != "":
		parts = append(parts, fmt.Sprintf("ttl %s (counted from the end of the bootstrap)", shortTTL(res.TTL)))
	}
	if res.Protected {
		parts = append(parts, "protected")
	}
	return strings.Join(parts, ", ")
}

// shortTTL drops a recorded ttl's zero minutes and seconds: 6m0s is 6m,
// 24h0m0s is 24h.
func shortTTL(s string) string {
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// parseTTL reads --ttl: a Go duration (90m, 24h) or a whole number of
// days (7d); it must be positive.
func parseTTL(s string) (time.Duration, error) {
	d, err := config.ParseTTL(s)
	if err != nil {
		return 0, errs.Refusedf("--ttl must be a positive duration such as 30m, 24h or 7d, got %q", s)
	}
	return d, nil
}

// expiry renders an env's expiry for humans: "-", the time, or the time
// marked expired.
func expiry(v env.View) string {
	switch {
	case v.ExpiresAt.IsZero():
		return "-"
	case v.Expired:
		return v.ExpiresAt.Format(time.RFC3339) + " (expired)"
	}
	return v.ExpiresAt.Format(time.RFC3339)
}

type listResult struct {
	Envs []env.View `json:"envs"`
}

func (a *app) envListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List environments with their live status",
		Args:  exactArgs(0),
		RunE: a.action(func(cmd *cobra.Command, _ []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			views, err := m.List(cmd.Context())
			if err != nil {
				return err
			}
			return a.emit(listResult{Envs: views}, func(w io.Writer) {
				tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
				fmt.Fprintln(tw, "NAME\tHOST\tKIND\tGUEST\tSTATUS\tLIVE\tRECIPE\tTAILNET IP\tPUBLIC URL\tEXPIRES")
				for _, v := range views {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", v.Name, v.Host, v.Kind, guestColumn(v.Instance), v.Status, v.LiveStatus, v.Recipe, v.TailscaleIP, v.PublicURL, expiry(v))
				}
				tw.Flush()
				for _, v := range views {
					if v.Error != "" {
						fmt.Fprintf(w, "%s: %s\n", v.Name, v.Error)
					}
				}
			})
		}),
	}
}

func (a *app) envShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "Show one environment, its live status and how to reach it",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			v, err := m.Show(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.emit(v, func(w io.Writer) {
				fmt.Fprintf(w, "name:         %s\nkind:         %s\nhost:         %s (%s)\ninstance:     %s\nstatus:       %s\nlive:         %s\n",
					v.Name, v.Kind, v.Host, v.Backend, guestColumn(v.Instance), v.Status, v.LiveStatus)
				if v.Recipe != "" {
					fmt.Fprintf(w, "recipe:       %s\n", v.Recipe)
				}
				if v.Isolated {
					fmt.Fprintln(w, "isolated:     yes (no LAN access)")
				}
				if v.Untrusted {
					fmt.Fprintf(w, "untrusted:    yes (VM, isolated, ttl capped, never published; tag %s)\n", v.Tag)
				}
				fmt.Fprintf(w, "size:         %d cores, %d MiB, %d GiB\ndocker:       %v\ntailnet IP:   %s\n", v.CPU, v.RAM, v.Disk, v.Docker, v.TailscaleIP)
				if v.SSH != "" {
					fmt.Fprintf(w, "ssh:          %s\n", v.SSH)
				}
				switch {
				case v.PublicURL != "":
					fmt.Fprintf(w, "public URL:   %s -> port %d (Tailscale Funnel)\n", v.PublicURL, v.ExposePort)
				case v.ExposePort != 0:
					fmt.Fprintf(w, "public URL:   none yet (port %d is published once the env is bootstrapped)\n", v.ExposePort)
				}
				if !v.ExpiresAt.IsZero() {
					fmt.Fprintf(w, "expires:      %s\n", expiry(*v))
				} else if v.TTL != "" {
					fmt.Fprintf(w, "ttl:          %s (counted from the end of the --apply bootstrap)\n", v.TTL)
				}
				if v.Snapshot != nil {
					fmt.Fprintf(w, "snapshot:     %s\n", v.Snapshot.TakenAt.Format(time.RFC3339))
				}
				if v.Protected {
					fmt.Fprintf(w, "protected:    yes (env destroy and env gc refuse it)\n")
				}
				if v.Error != "" {
					fmt.Fprintf(w, "error:        %s\n", v.Error)
				}
			})
		}),
	}
}

func (a *app) envForkCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "fork <name> <new-name>",
		Short: "Copy a running environment, memory included, under a new name (virtax hosts)",
		Args:  exactArgs(2, "name", "new-name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.Fork(cmd.Context(), args[0], args[1])
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "Forked %s to %s on %s (%s), tailnet IP %s\n%s\n", args[0], res.Name, res.Host, env.GuestRef(res.Instance), res.TailscaleIP, res.SSH)
			})
		}),
	}
}

func (a *app) envSnapshotCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "snapshot <name>",
		Short: "Save a running environment's state, memory included, for env rollback (virtax hosts)",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.TakeSnapshot(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "Saved %s; return to this state with `province env rollback %s --yes`\n", res.Name, res.Name)
			})
		}),
	}
}

func (a *app) envRollbackCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "rollback <name> --yes",
		Short: "Return an environment to its last env snapshot, under the same name and tailnet address (virtax hosts)",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errs.Refusedf("env rollback %s drops everything since its last snapshot: pass --yes", args[0])
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.Rollback(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "Rolled back %s to %s\n%s\n", res.Name, res.Snapshot.TakenAt.Format(time.RFC3339), res.SSH)
			})
		}),
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm losing everything since the last snapshot")
	return cmd
}

func (a *app) envDestroyCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "destroy <name> --yes",
		Short: "Destroy an environment: tailnet node, guest and state",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errs.Refusedf("env destroy %s deletes its guest (container or VM) and disk: pass --yes", args[0])
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.Destroy(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				// Warnings went to stderr as they happened.
				fmt.Fprintf(w, "Destroyed %s (%s on %s)\n", res.Name, env.GuestRef(res.Instance), res.Host)
				a.writeGuestOutput(w, res.GuestOutput, false)
			})
		}),
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm the destruction")
	return cmd
}

func (a *app) envExposeCmd() *cobra.Command {
	var port int
	var yes bool
	cmd := &cobra.Command{
		Use:   "expose <name> --port <p> --yes",
		Short: "Publish a guest port on the public internet through Tailscale Funnel",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			if port == 0 {
				return errs.Refusedf("env expose needs --port <guest port>")
			}
			if !yes {
				return errs.Refusedf("env expose %s publishes port %d to the public internet (Tailscale Funnel): pass --yes", args[0], port)
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.Expose(cmd.Context(), args[0], port)
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "Published %s port %d on the public internet: %s\n", res.Name, res.Port, res.PublicURL)
			})
		}),
	}
	cmd.Flags().IntVar(&port, "port", 0, "guest port to publish (served as https on 443)")
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm publishing to the internet")
	return cmd
}

func (a *app) envUnexposeCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "unexpose <name> --yes",
		Short: "Turn off an environment's Tailscale Funnel public URL",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			if !yes {
				return errs.Refusedf("env unexpose %s turns off its public URL: pass --yes", args[0])
			}
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.Unexpose(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				fmt.Fprintf(w, "%s is no longer published on the internet\n", res.Name)
			})
		}),
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm")
	return cmd
}

func (a *app) envProvisionCmd() *cobra.Command {
	var recipe string
	cmd := &cobra.Command{
		Use:   "provision <name>",
		Short: "Apply a recipe (packages, tools, dotfiles) to a running environment again",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.Provision(cmd.Context(), args[0], recipe)
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				printRecipe(w, res.Recipe)
				fmt.Fprintf(w, "Applied recipe %s to %s\n", res.Recipe.Name, res.Name)
			})
		}),
	}
	cmd.Flags().StringVar(&recipe, "recipe", "", "recipe from the site config (default: the env's recorded recipe, then defaults.recipe)")
	return cmd
}

func (a *app) envProtectCmd() *cobra.Command {
	var off bool
	cmd := &cobra.Command{
		Use:   "protect <name> [--off]",
		Short: "Protect an environment from env destroy and env gc, or with --off remove the protection",
		Args:  exactArgs(1, "name"),
		RunE: a.action(func(cmd *cobra.Command, args []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.Protect(args[0], !off)
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				if res.Protected {
					fmt.Fprintf(w, "%s is protected: env destroy and env gc refuse it\n", res.Name)
				} else {
					fmt.Fprintf(w, "%s is no longer protected\n", res.Name)
				}
			})
		}),
	}
	cmd.Flags().BoolVar(&off, "off", false, "remove the protection")
	return cmd
}

func (a *app) envGCCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "gc [--yes]",
		Short: "Destroy every expired environment (--ttl) that is not protected",
		Args:  exactArgs(0),
		RunE: a.action(func(cmd *cobra.Command, _ []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, gcErr := m.GC(cmd.Context(), yes)
			if res == nil {
				return gcErr
			}
			err = a.emit(res, func(w io.Writer) {
				if len(res.Envs) == 0 {
					fmt.Fprintln(w, "No expired environments.")
				}
				for _, e := range res.Envs {
					switch e.Outcome {
					case env.GCDestroyed:
						fmt.Fprintf(w, "Destroyed %s (%s on %s), expired %s\n", e.Name, env.GuestRef(e.Instance), e.Host, e.ExpiresAt.Format(time.RFC3339))
						a.writeGuestOutput(w, e.GuestOutput, false)
					case env.GCSkipped:
						fmt.Fprintf(w, "Skipped %s (%s), expired %s\n", e.Name, e.Reason, e.ExpiresAt.Format(time.RFC3339))
					case env.GCFailed:
						fmt.Fprintf(w, "FAILED %s: %s\n", e.Name, e.Error)
						a.writeGuestOutput(w, e.GuestOutput, !e.GuestGone)
					}
				}
			})
			if err != nil || gcErr == nil {
				return err
			}
			// The per-env results are printed; only the exit code is left.
			return reported{gcErr}
		}),
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm destroying the expired environments")
	return cmd
}

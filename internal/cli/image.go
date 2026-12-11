package cli

import (
	"fmt"
	"io"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/wellavelino/province/internal/env"
)

func (a *app) imageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "image",
		Short: "Bake, list and prune Incus images (province/auto/... and custom aliases)",
	}
	cmd.AddCommand(a.imageBakeCmd(), a.imageListCmd(), a.imagePruneCmd())
	return cmd
}

func (a *app) imageBakeCmd() *cobra.Command {
	var o env.BakeOpts
	cmd := &cobra.Command{
		Use:   "bake",
		Short: "Bake a reusable Incus VM or container image with bootstrap, recipe and optional cache-warming script",
		Args:  exactArgs(0),
		RunE: a.action(func(cmd *cobra.Command, _ []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.BakeImage(cmd.Context(), o)
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				if res.Action == env.ImageReused {
					fmt.Fprintf(w, "Image %s on %s already exists (reused; pass --force to rebake)\n", res.Alias, res.Host)
					return
				}
				fmt.Fprintf(w, "Baked %s image %s on %s (from %s, %d GiB disk, %d MiB RAM)\n",
					res.Kind, res.Alias, res.Host, res.Base, res.DiskGiB, res.RAMMiB)
			})
		}),
	}
	f := cmd.Flags()
	f.StringVar(&o.Host, "host", "", "target host (default: defaults.host)")
	f.StringVar(&o.Recipe, "recipe", "", "recipe from the site config to bake (packages and tools only)")
	f.StringVar(&o.Kind, "kind", "", "guest kind: vm (default) or lxc")
	f.StringVar(&o.Base, "base", "", "base image (default: host image)")
	f.StringVar(&o.Alias, "alias", "", "custom image alias (default: province/auto/<recipe>-<hash>)")
	f.BoolVar(&o.Docker, "docker", false, "bake Docker installed and disabled")
	f.IntVar(&o.Disk, "disk", 0, "builder root disk size in GiB (default: host bake_disk or 4)")
	f.IntVar(&o.RAM, "ram", 0, "builder memory limit in MiB (default: host bake_ram or 2048)")
	f.IntVar(&o.CPU, "cpu", 0, "builder vCPUs (default: 2)")
	f.StringVar(&o.ScriptPath, "script", "", "host script run as root inside the builder to warm caches")
	f.StringArrayVar(&o.Inputs, "input", nil, "host file copied next to the --script hook (repeatable)")
	f.BoolVar(&o.Force, "force", false, "rebake and replace the alias even if it already exists")
	return cmd
}

// imageList is the --json result of image list.
type imageList struct {
	Images []env.AutoImage `json:"images"`
}

func printImages(w io.Writer, imgs []env.AutoImage) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "HOST\tALIAS\tSTATE\tSIZE\tCREATED")
	for _, i := range imgs {
		state := "stale"
		if i.Current {
			state = "current"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d MiB\t%s\n", i.Host, i.Alias, state, i.Size>>20, i.CreatedAt.Format(time.DateTime))
	}
	tw.Flush()
}

func (a *app) imageListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List the province/auto/ images of every Incus host; current ones are what a create would use now",
		Args:  exactArgs(0),
		RunE: a.action(func(cmd *cobra.Command, _ []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			imgs, err := m.Images(cmd.Context())
			if err != nil {
				return err
			}
			if imgs == nil {
				imgs = []env.AutoImage{}
			}
			return a.emit(imageList{Images: imgs}, func(w io.Writer) {
				if len(imgs) == 0 {
					fmt.Fprintln(w, "No auto images.")
					return
				}
				printImages(w, imgs)
			})
		}),
	}
}

func (a *app) imagePruneCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "prune [--yes]",
		Short: "Delete the stale province/auto/ images (no create would use them now); without --yes, only list them",
		Args:  exactArgs(0),
		RunE: a.action(func(cmd *cobra.Command, _ []string) error {
			m, err := a.manager()
			if err != nil {
				return err
			}
			res, err := m.PruneImages(cmd.Context(), yes)
			if err != nil {
				return err
			}
			return a.emit(res, func(w io.Writer) {
				switch {
				case len(res.Stale) == 0:
					fmt.Fprintln(w, "No stale auto images.")
					return
				case !res.Removed:
					printImages(w, res.Stale)
					fmt.Fprintln(w, "Pass --yes to delete them.")
					return
				}
				skipped := map[string]bool{}
				for _, s := range res.Skipped {
					skipped[s] = true
					fmt.Fprintf(w, "Skipped %s: a bake holds its lock\n", s)
				}
				for _, i := range res.Stale {
					if !skipped[i.Alias] {
						fmt.Fprintf(w, "Deleted %s on %s\n", i.Alias, i.Host)
					}
				}
			})
		}),
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "confirm deleting the stale images")
	return cmd
}

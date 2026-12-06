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
		Short: "List and prune the images Incus hosts with bake: auto baked (province/auto/...)",
	}
	cmd.AddCommand(a.imageListCmd(), a.imagePruneCmd())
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

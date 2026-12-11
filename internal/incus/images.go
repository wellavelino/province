package incus

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/wellavelino/province/internal/run"
)

// Image is one image on the host's remote, in its project.
type Image struct {
	Fingerprint       string
	Aliases           []string
	Type              string // "container" or "virtual-machine"
	Cached            bool
	UpdateSourceAlias string
	Size              int64 // bytes
	CreatedAt         time.Time
}

// BuilderOpts configures the temporary instance launched to bake an image.
type BuilderOpts struct {
	Image   string
	Name    string
	VM      bool
	CPU     int    // default 2
	RAMMiB  int    // default 2048
	DiskGiB int    // root disk size in GiB (0 omits the size override)
	Pool    string // storage pool (required)
	Network string // eth0 network (optional)
}

// ImageStore is what an image bake asks of one Incus host, besides Exec
// and Ping on the builder: list, build, publish and delete images.
type ImageStore interface {
	// Images lists the images of the host's project with their aliases.
	Images(ctx context.Context) ([]Image, error)
	// LaunchBuilder starts a builder VM or container from o.Image with
	// explicit CPU, RAM, root disk pool/size and optional network.
	LaunchBuilder(ctx context.Context, o BuilderOpts) error
	// Stop stops instance name.
	Stop(ctx context.Context, name string) error
	// Publish publishes stopped instance name as an image called alias.
	// With reuse, an existing alias is atomically moved to the new image;
	// without reuse, an existing alias is an error.
	Publish(ctx context.Context, name, alias string, reuse bool) error
	// DeleteInstance deletes instance name, running or not.
	DeleteInstance(ctx context.Context, name string) error
	// DeleteImage deletes the image with fingerprint, aliases included;
	// ErrNotFound if there is none.
	DeleteImage(ctx context.Context, fingerprint string) error
	// DeleteAlias deletes alias, leaving its image; ErrNotFound if there
	// is none.
	DeleteAlias(ctx context.Context, alias string) error
}

var _ ImageStore = (*CLI)(nil)

type rawImage struct {
	Fingerprint  string `json:"fingerprint"`
	Type         string `json:"type"`
	Cached       bool   `json:"cached"`
	Size         int64  `json:"size"`
	CreatedAt    string `json:"created_at"`
	UpdateSource *struct {
		Alias string `json:"alias"`
	} `json:"update_source"`
	Aliases []struct {
		Name string `json:"name"`
	} `json:"aliases"`
}

func decodeImages(raw []rawImage) []Image {
	out := make([]Image, 0, len(raw))
	for _, r := range raw {
		img := Image{
			Fingerprint: r.Fingerprint,
			Type:        r.Type,
			Cached:      r.Cached,
			Size:        r.Size,
		}
		if r.UpdateSource != nil {
			img.UpdateSourceAlias = r.UpdateSource.Alias
		}
		img.CreatedAt, _ = time.Parse(time.RFC3339Nano, r.CreatedAt)
		for _, a := range r.Aliases {
			img.Aliases = append(img.Aliases, a.Name)
		}
		out = append(out, img)
	}
	return out
}

// Images implements ImageStore.
func (c *CLI) Images(ctx context.Context) ([]Image, error) {
	var raw []rawImage
	if err := c.query(ctx, "/1.0/images", &raw); err != nil {
		return nil, err
	}
	return decodeImages(raw), nil
}

func (c *CLI) run(ctx context.Context, what string, args ...string) error {
	if err := c.Runner.Run(ctx, c.cmd(nil, nil, args...)); err != nil {
		return fmt.Errorf("incus %s on remote %s: %w", what, c.Remote, err)
	}
	return nil
}

// LaunchBuilder implements ImageStore.
func (c *CLI) LaunchBuilder(ctx context.Context, o BuilderOpts) error {
	cpu := o.CPU
	if cpu <= 0 {
		cpu = 2
	}
	ram := o.RAMMiB
	if ram <= 0 {
		ram = 2048
	}
	args := []string{"launch", o.Image, c.Remote + ":" + o.Name}
	if o.VM {
		args = append(args, "--vm")
	}
	args = append(args, "-c", "limits.cpu="+strconv.Itoa(cpu), "-c", "limits.memory="+strconv.Itoa(ram)+"MiB")
	if o.Pool != "" {
		args = append(args, "--storage", o.Pool)
	}
	if o.DiskGiB > 0 {
		args = append(args, "-d", "root,size="+strconv.Itoa(o.DiskGiB)+"GiB")
	}
	if o.Network != "" {
		args = append(args, "--network", o.Network)
	}
	return c.run(ctx, "launch", append(args, "-q")...)
}

// Stop implements ImageStore.
func (c *CLI) Stop(ctx context.Context, name string) error {
	return c.run(ctx, "stop", "stop", c.Remote+":"+name)
}

// Publish implements ImageStore. Uncompressed: every create from the
// image unpacks it, and that took 4.9 s compressed against 3.2 s not
// (VM, dir pool); publishing is faster too, and the image barely larger.
func (c *CLI) Publish(ctx context.Context, name, alias string, reuse bool) error {
	args := []string{"publish", c.Remote + ":" + name, c.Remote + ":", "--alias", alias}
	if reuse {
		args = append(args, "--reuse")
	}
	args = append(args, "--compression", "none", "-q")
	return c.run(ctx, "publish", args...)
}

// DeleteInstance implements ImageStore.
func (c *CLI) DeleteInstance(ctx context.Context, name string) error {
	return c.run(ctx, "delete", "delete", "--force", c.Remote+":"+name)
}

// ErrNotFound is a delete of an image or alias the store does not have.
var ErrNotFound = errors.New("not found")

func notFound(err error) error {
	var ee *run.ExitError
	if errors.As(err, &ee) && strings.Contains(ee.Stderr, " not found") {
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	return err
}

// DeleteImage implements ImageStore.
func (c *CLI) DeleteImage(ctx context.Context, fingerprint string) error {
	return notFound(c.run(ctx, "image delete", "image", "delete", c.Remote+":"+fingerprint))
}

// DeleteAlias implements ImageStore.
func (c *CLI) DeleteAlias(ctx context.Context, alias string) error {
	return notFound(c.run(ctx, "image alias delete", "image", "alias", "delete", c.Remote+":"+alias))
}

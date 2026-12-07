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
	Fingerprint string
	Aliases     []string
	Size        int64 // bytes
	CreatedAt   time.Time
}

// ImageStore is what an image bake asks of one Incus host, besides Exec
// and Ping on the builder: list, build, publish and delete images.
type ImageStore interface {
	// Images lists the images of the host's project with their aliases.
	Images(ctx context.Context) ([]Image, error)
	// LaunchVM starts VM name from image, with a root disk of diskGiB in
	// pool, a NIC on network when set, and the builder's CPU and memory
	// limits. Neither comes from the project's default profile.
	LaunchVM(ctx context.Context, image, name string, diskGiB int, pool, network string) error
	// Stop stops instance name.
	Stop(ctx context.Context, name string) error
	// Publish publishes stopped instance name as an image called alias.
	// It fails if the alias exists.
	Publish(ctx context.Context, name, alias string) error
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

// Images implements ImageStore.
func (c *CLI) Images(ctx context.Context) ([]Image, error) {
	var raw []struct {
		Fingerprint string `json:"fingerprint"`
		Size        int64  `json:"size"`
		CreatedAt   string `json:"created_at"`
		Aliases     []struct {
			Name string `json:"name"`
		} `json:"aliases"`
	}
	if err := c.query(ctx, "/1.0/images", &raw); err != nil {
		return nil, err
	}
	out := make([]Image, 0, len(raw))
	for _, r := range raw {
		img := Image{Fingerprint: r.Fingerprint, Size: r.Size}
		img.CreatedAt, _ = time.Parse(time.RFC3339Nano, r.CreatedAt)
		for _, a := range r.Aliases {
			img.Aliases = append(img.Aliases, a.Name)
		}
		out = append(out, img)
	}
	return out, nil
}

func (c *CLI) run(ctx context.Context, what string, args ...string) error {
	if err := c.Runner.Run(ctx, c.cmd(nil, nil, args...)); err != nil {
		return fmt.Errorf("incus %s on remote %s: %w", what, c.Remote, err)
	}
	return nil
}

// LaunchVM implements ImageStore.
func (c *CLI) LaunchVM(ctx context.Context, image, name string, diskGiB int, pool, network string) error {
	args := []string{"launch", image, c.Remote + ":" + name, "--vm",
		"-c", "limits.cpu=2", "-c", "limits.memory=2GiB", "--storage", pool, "-d", "root,size=" + strconv.Itoa(diskGiB) + "GiB"}
	if network != "" {
		args = append(args, "--network", network)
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
func (c *CLI) Publish(ctx context.Context, name, alias string) error {
	return c.run(ctx, "publish", "publish", c.Remote+":"+name, c.Remote+":", "--alias", alias, "--compression", "none", "-q")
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

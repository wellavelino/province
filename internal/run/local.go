package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// waitDelay bounds how long Wait lingers on I/O after the process exits or
// is killed, so a stdin reader that never ends cannot hang province.
const waitDelay = 10 * time.Second

// Local runs commands as local processes.
type Local struct{}

func (Local) command(ctx context.Context, c Cmd) (*exec.Cmd, *Tail) {
	cmd := exec.CommandContext(ctx, c.Name, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = c.Env
	cmd.Stdin = c.Stdin
	cmd.Stdout = c.Stdout
	t := NewTail(8 << 10)
	if c.Stderr != nil {
		cmd.Stderr = io.MultiWriter(c.Stderr, t)
	} else {
		cmd.Stderr = t
	}
	cmd.WaitDelay = waitDelay
	if c.OwnGroup {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	return cmd, t
}

// Run implements Runner.
func (l Local) Run(ctx context.Context, c Cmd) error {
	cmd, t := l.command(ctx, c)
	return wrap(ctx, c, cmd.Run(), t)
}

// Pipe implements Runner. src.Stdout and dst.Stdin are ignored: an OS pipe
// connects the two processes directly, so dst sees EOF as soon as src exits
// and a src failure is reported even if dst exits cleanly.
func (l Local) Pipe(ctx context.Context, src, dst Cmd) error {
	pr, pw, err := os.Pipe()
	if err != nil {
		return err
	}
	srcCmd, srcTail := l.command(ctx, src)
	srcCmd.Stdout = pw
	dstCmd, dstTail := l.command(ctx, dst)
	dstCmd.Stdin = pr

	if err := srcCmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		return wrap(ctx, src, err, srcTail)
	}
	if err := dstCmd.Start(); err != nil {
		pr.Close()
		pw.Close()
		_ = srcCmd.Process.Kill()
		_ = srcCmd.Wait()
		return wrap(ctx, dst, err, dstTail)
	}
	// The children hold their own copies; closing ours lets EOF and EPIPE through.
	pr.Close()
	pw.Close()
	srcErr := wrap(ctx, src, srcCmd.Wait(), srcTail)
	dstErr := wrap(ctx, dst, dstCmd.Wait(), dstTail)
	return errors.Join(srcErr, dstErr)
}

func wrap(ctx context.Context, c Cmd, err error, t *Tail) error {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return &CanceledError{Cmd: c.Name, Err: ctx.Err(), Stderr: t.String()}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return &ExitError{Cmd: c.String(), Code: ee.ExitCode(), Stderr: t.String()}
	}
	return fmt.Errorf("%s: %w", c.Name, err)
}

// Tail keeps the last max bytes written to it. It is safe for concurrent
// use, so one Tail can capture both streams of a process. Once it has
// dropped bytes, String starts at the first whole line kept, under
// CutMarker: a cut inside a secret would leave a fragment the redactor
// cannot match, and secrets hold no newline. A cut on a line boundary
// keeps that line; a cut that leaves no newline yields CutMarker alone.
type Tail struct {
	mu     sync.Mutex
	max    int
	b      []byte
	cut    bool
	atLine bool // the last byte dropped was a newline
}

// CutMarker is the first line of a Tail that dropped bytes.
const CutMarker = "(earlier output omitted)"

// NewTail returns a Tail that keeps the last max bytes.
func NewTail(max int) *Tail { return &Tail{max: max} }

func (t *Tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if over := len(t.b) - t.max; over > 0 {
		t.atLine = t.b[over-1] == '\n'
		t.b = append(t.b[:0], t.b[over:]...)
		t.cut = true
	}
	return len(p), nil
}

// String returns the bytes kept, from the first whole line under
// CutMarker if any were dropped.
func (t *Tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.cut {
		return string(t.b)
	}
	rest := string(t.b)
	if !t.atLine {
		_, rest, _ = strings.Cut(rest, "\n")
	}
	return CutMarker + "\n" + rest
}

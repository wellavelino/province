// Package run executes local processes; every remote action goes through it
// as an ssh invocation.
package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// Cmd is one process invocation. A nil Env inherits the parent environment.
type Cmd struct {
	Name   string
	Args   []string
	Dir    string
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	// OwnGroup keeps a terminal's Ctrl-C from reaching the command: only a
	// canceled context ends it.
	OwnGroup bool
}

// Argv returns Name followed by Args.
func (c Cmd) Argv() []string { return append([]string{c.Name}, c.Args...) }

// String renders the argv for messages.
func (c Cmd) String() string { return strings.Join(c.Argv(), " ") }

// Runner runs commands.
type Runner interface {
	// Run runs c; a non-zero exit is returned as *ExitError.
	Run(ctx context.Context, c Cmd) error
	// Pipe runs src and dst with src's stdout connected to dst's stdin.
	// It returns an error if either fails.
	Pipe(ctx context.Context, src, dst Cmd) error
}

// ExitError is a process that exited non-zero.
type ExitError struct {
	Cmd    string
	Code   int
	Stderr string // tail of the process's stderr
	// Guest: the command ran inside an env, so Stderr is the guest's text.
	// Error() leaves it out and GuestOutput returns it, so it reaches
	// --json as data (guest_output), never as part of province's message.
	Guest bool
}

// ErrorLines caps the stderr lines an ExitError puts in its message. The
// full output reaches the operator only where it is streamed (the CLI's
// --verbose) or dumped on failure (quiet commands).
const ErrorLines = 15

func (e *ExitError) Error() string {
	msg := fmt.Sprintf("%s: exit status %d", e.Cmd, e.Code)
	if e.Guest {
		return msg
	}
	if s := e.stderrTail(); s != "" {
		return msg + ": " + s
	}
	return msg
}

// GuestOutput returns the stderr tail of a command run inside an env, or
// "" for any other command (its stderr is in Error()).
func (e *ExitError) GuestOutput() string {
	if !e.Guest {
		return ""
	}
	return e.stderrTail()
}

// CanceledError is a process ended because its context ended. It is
// (errors.Is) the context's error, and keeps what the process printed on
// stderr first: in quiet mode nothing streamed it.
type CanceledError struct {
	Cmd    string // the command's name
	Err    error  // the context's error
	Stderr string // tail of the process's stderr
	// Guest: the command ran inside an env (see ExitError.Guest).
	Guest bool
}

// Error is "<name>: <ctx error>"; the stderr tail stays out of it.
func (e *CanceledError) Error() string { return e.Cmd + ": " + e.Err.Error() }

// Unwrap returns the context's error.
func (e *CanceledError) Unwrap() error { return e.Err }

// GuestOutput returns the stderr tail of a command run inside an env, or "".
func (e *CanceledError) GuestOutput() string {
	if !e.Guest {
		return ""
	}
	return stderrTail(e.Stderr)
}

// omitted ends the first line of a cut stderr tail.
const omitted = " earlier stderr lines omitted)"

// TailCut reports whether s, a stderr tail as GuestOutput returns it (and
// maybe redacted or escaped since), lost earlier output: lines beyond
// ErrorLines, or bytes beyond the Tail that captured it.
func TailCut(s string) bool {
	first, _, _ := strings.Cut(s, "\n")
	return first == CutMarker || strings.HasPrefix(first, "(") && strings.HasSuffix(first, omitted)
}

// stderrTail is the last ErrorLines lines of Stderr, trimmed.
func (e *ExitError) stderrTail() string { return stderrTail(e.Stderr) }

// stderrTail is the last ErrorLines lines of s, trimmed. A line redrawn
// with carriage returns (a progress bar) keeps only its last version, as a
// terminal shows it.
func stderrTail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		l = strings.TrimRight(l, "\r")
		lines[i] = l[strings.LastIndexByte(l, '\r')+1:]
	}
	if n := len(lines) - ErrorLines; n > 0 {
		lines = append([]string{fmt.Sprintf("(%d"+omitted, n)}, lines[n:]...)
	}
	return strings.Join(lines, "\n")
}

// MarkGuest flags the *ExitError or *CanceledError in err as a command run inside an env
// and returns err. Call it on the error of an exec in a guest before
// wrapping it, so the guest's stderr stays out of every wrapping message.
func MarkGuest(err error) error {
	var ee *ExitError
	if errors.As(err, &ee) {
		ee.Guest = true
	}
	var ce *CanceledError
	if errors.As(err, &ce) {
		ce.Guest = true
	}
	return err
}

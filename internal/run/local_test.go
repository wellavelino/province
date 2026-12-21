package run

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestRunExitErrorKeepsCodeAndStderr(t *testing.T) {
	var own bytes.Buffer
	err := Local{}.Run(context.Background(), Cmd{Name: "sh", Args: []string{"-c", "echo boom >&2; exit 3"}, Stderr: &own})
	var ee *ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("err = %v, want *ExitError", err)
	}
	if ee.Code != 3 || strings.TrimSpace(ee.Stderr) != "boom" {
		t.Fatalf("ExitError = %+v", ee)
	}
	// The caller's own stderr writer still sees the output.
	if strings.TrimSpace(own.String()) != "boom" {
		t.Fatalf("caller stderr = %q", own.String())
	}
}

func TestRunPassesStdinEnvAndDir(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	err := Local{}.Run(context.Background(), Cmd{
		Name:   "sh",
		Args:   []string{"-c", `printf '%s|%s|' "$X" "$(pwd)"; cat`},
		Env:    []string{"X=1"},
		Dir:    dir,
		Stdin:  strings.NewReader("in"),
		Stdout: &out,
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := "1|" + dir + "|in"; out.String() != want {
		t.Fatalf("out = %q, want %q", out.String(), want)
	}
}

func TestPipeDeliversBytes(t *testing.T) {
	var out bytes.Buffer
	err := Local{}.Pipe(context.Background(),
		Cmd{Name: "printf", Args: []string{"abc"}},
		Cmd{Name: "cat", Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "abc" {
		t.Fatalf("out = %q", out.String())
	}
}

func TestPipeReportsFailingSource(t *testing.T) {
	// A dump that dies midway must be an error even though the receiver
	// wrote what it got and exited 0.
	var out bytes.Buffer
	err := Local{}.Pipe(context.Background(),
		Cmd{Name: "sh", Args: []string{"-c", "printf abc; exit 3"}},
		Cmd{Name: "cat", Stdout: &out})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 3 {
		t.Fatalf("err = %v, want ExitError code 3", err)
	}
	if out.String() != "abc" {
		t.Fatalf("out = %q", out.String())
	}
}

func TestPipeReportsFailingDestination(t *testing.T) {
	err := Local{}.Pipe(context.Background(),
		Cmd{Name: "printf", Args: []string{"abc"}},
		Cmd{Name: "sh", Args: []string{"-c", "cat >/dev/null; exit 4"}})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 4 {
		t.Fatalf("err = %v, want ExitError code 4", err)
	}
}

func TestContextCancelKillsChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := Local{}.Run(ctx, Cmd{Name: "sleep", Args: []string{"30"}})
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("child not killed promptly: %v", time.Since(start))
	}
}

func TestMissingBinary(t *testing.T) {
	err := Local{}.Run(context.Background(), Cmd{Name: "province-no-such-binary"})
	var ee *ExitError
	if err == nil || errors.As(err, &ee) {
		t.Fatalf("err = %v, want a start error", err)
	}
}

func TestExitErrorKeepsOnlyTheLastStderrLines(t *testing.T) {
	err := Local{}.Run(context.Background(), Cmd{Name: "sh", Args: []string{"-c", "i=1; while [ $i -le 40 ]; do echo line$i >&2; i=$((i+1)); done; exit 1"}})
	msg := err.Error()
	if strings.Contains(msg, "line25\n") || !strings.Contains(msg, "line26\n") || !strings.HasSuffix(msg, "line40") {
		t.Fatalf("message = %q", msg)
	}
	if !strings.Contains(msg, "(25 earlier stderr lines omitted)") || strings.Count(msg, "\n") != ErrorLines {
		t.Fatalf("message = %q", msg)
	}
	var ee *ExitError
	if errors.As(err, &ee); !strings.Contains(ee.Stderr, "line1\n") {
		t.Fatal("full stderr tail no longer kept on the error value")
	}
}

func TestGuestExitErrorKeepsStderrOutOfMessage(t *testing.T) {
	err := MarkGuest(Local{}.Run(context.Background(), Cmd{Name: "sh", Args: []string{"-c", "i=1; while [ $i -le 40 ]; do echo line$i >&2; i=$((i+1)); done; exit 1"}}))
	if msg := err.Error(); strings.Contains(msg, "line40") || !strings.HasSuffix(msg, "exit status 1") {
		t.Fatalf("message = %q", msg)
	}
	var ee *ExitError
	errors.As(err, &ee)
	out := ee.GuestOutput()
	if !strings.HasPrefix(out, "(25 earlier stderr lines omitted)\nline26\n") || !strings.HasSuffix(out, "line40") {
		t.Fatalf("guest output = %q", out)
	}
}

// Tail is shared by concurrent writers (tofu's stdout and stderr in quiet
// mode); under -race this catches a missing lock, and the content stays
// capped at max.
func TestTailConcurrentWritesStayCapped(t *testing.T) {
	tl := NewTail(64)
	var wg sync.WaitGroup
	for _, s := range []string{"a", "b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 1000 {
				tl.Write([]byte(strings.Repeat(s, 6) + "\n"))
			}
		}()
	}
	wg.Wait()
	kept, ok := strings.CutPrefix(tl.String(), CutMarker+"\n")
	if !ok || len(kept) == 0 || len(kept) > 64 || !strings.HasSuffix(kept, "\n") {
		t.Fatalf("String = %q, want the marker then at most 64 bytes of whole lines", tl.String())
	}
}

func TestTailCut(t *testing.T) {
	cut := (&ExitError{Stderr: strings.Repeat("x\n", ErrorLines+3), Guest: true}).GuestOutput()
	for s, want := range map[string]bool{
		cut:                                   true,
		"E: boom":                             false,
		"(a value)\nsecond":                   false,
		"x\n(3 earlier stderr lines omitted)": false,
	} {
		if got := TailCut(s); got != want {
			t.Errorf("TailCut(%q) = %v, want %v", s, got, want)
		}
	}
}

// A Tail that dropped bytes starts at a whole line under a marker, so a
// secret cut at the byte boundary leaves no fragment (secrets hold no
// newline) and the cut shows even when the tail has few lines.
func TestTailCutStartsAtALineWithMarker(t *testing.T) {
	const max, cut = 8 << 10, 10
	const secret = "province@pve!cli=FAKE-EXAMPLE-0000-1111-222233334444"
	big := strings.Repeat("x", 999) + "\n"
	rest := max + cut - len(secret) - 1
	body := strings.Repeat(big, rest/len(big))
	body += strings.Repeat("y", rest-len(body)-1) + "\n"
	tl := NewTail(max)
	tl.Write([]byte(secret + "\n"))
	tl.Write([]byte(body))
	got := tl.String()
	if strings.Count(got, "\n") > ErrorLines {
		t.Fatalf("setup: %d lines", strings.Count(got, "\n"))
	}
	if strings.Contains(got, secret[cut:]) || strings.Contains(got, secret[cut+5:]) {
		t.Fatalf("secret fragment kept: %q", got[:100])
	}
	if !strings.HasPrefix(got, "(earlier output omitted)\n"+big) {
		t.Fatalf("starts %q", got[:100])
	}
	if g := (&ExitError{Stderr: got, Guest: true}).GuestOutput(); !TailCut(g) {
		t.Fatalf("TailCut false for %q", g[:100])
	}

	small := NewTail(max)
	small.Write([]byte("a\nb\n"))
	if small.String() != "a\nb\n" {
		t.Fatalf("uncut tail = %q", small.String())
	}
}

// A cut that leaves no whole line yields the marker alone; a cut exactly
// on a line boundary keeps the first line it left.
func TestTailCutEdges(t *testing.T) {
	tl := NewTail(8)
	tl.Write([]byte("abc\n0123456789"))
	if got := tl.String(); got != CutMarker+"\n" {
		t.Fatalf("no whole line: %q", got)
	}
	tl = NewTail(8)
	tl.Write([]byte("abc\nline1\nzz"))
	if got := tl.String(); got != CutMarker+"\nline1\nzz" {
		t.Fatalf("cut on a line boundary: %q", got)
	}
	tl = NewTail(8)
	tl.Write([]byte("abcd\n"))
	tl.Write([]byte("line1\nzz"))
	if got := tl.String(); got != CutMarker+"\nline1\nzz" {
		t.Fatalf("cut on a line boundary over two writes: %q", got)
	}
}

// A command ended by its context keeps its stderr tail: the error still
// reads "<name>: <ctx error>" and is the ctx error, and once marked as a
// guest command its tail is its GuestOutput.
func TestCanceledCommandKeepsStderrTail(t *testing.T) {
	cctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	// exec: sh is replaced, so the kill closes stderr at once.
	err := Local{}.Run(cctx, Cmd{Name: "sh", Args: []string{"-c", "echo diag: backend unreachable >&2; exec sleep 5"}})
	if !errors.Is(err, context.DeadlineExceeded) || err.Error() != "sh: context deadline exceeded" {
		t.Fatalf("err = %v", err)
	}
	var ce *CanceledError
	if !errors.As(MarkGuest(err), &ce) || ce.GuestOutput() != "diag: backend unreachable" {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(err.Error(), "diag") {
		t.Fatalf("guest text in the message: %v", err)
	}
}

// A progress bar redraws its line with carriage returns; the tail keeps
// what a terminal would show last on each line.
func TestStderrTailCollapsesCarriageReturns(t *testing.T) {
	e := &ExitError{Stderr: "installing mise\r\n\r####  6.8%\r########  23.3%\r################ 100.0%\nmise: installed\r\n", Guest: true}
	want := "installing mise\n################ 100.0%\nmise: installed"
	if got := e.GuestOutput(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A terminal's Ctrl-C goes to its foreground process group.
func TestOwnGroup(t *testing.T) {
	for _, own := range []bool{false, true} {
		var out strings.Builder
		if err := (Local{}).Run(context.Background(), Cmd{Name: "sh", Args: []string{"-c", "ps -o pgid= -p $$ 2>/dev/null || cut -d' ' -f5 /proc/$$/stat"}, Stdout: &out, OwnGroup: own}); err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(out.String()) != strconv.Itoa(syscall.Getpgrp()); got != own {
			t.Errorf("OwnGroup %v: own group = %v (pgid %q)", own, got, out.String())
		}
	}
}

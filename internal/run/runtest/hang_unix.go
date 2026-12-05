//go:build unix

package runtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ExpectKilledOnCancel puts a stub of command name first on PATH that
// records its PID, ignores SIGTERM, SIGINT and SIGHUP, and sleeps for
// good: a client that will not end on its own. It runs exec, cancels its
// context once the stub is up, and fails t unless exec returns an error
// promptly, the stub process is gone, and no goroutine is left behind.
//
// The stub execs sleep, so the process killed is the one holding the
// output pipes; a real client that leaves a child holding them is bounded
// by run.Local's WaitDelay instead.
func ExpectKilledOnCancel(t *testing.T, name string, exec func(ctx context.Context) error) {
	t.Helper()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	stub := "#!/bin/sh\ntrap '' TERM INT HUP\necho $$ > " + pidFile + ".tmp && mv " + pidFile + ".tmp " + pidFile + "\nexec sleep 600\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- exec(ctx) }()

	var pid int
	for pid == 0 {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		if time.Since(start) > 10*time.Second {
			t.Fatal("the stub did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a cancelled exec returned no error")
		}
	case <-time.After(5 * time.Second):
		// run.Local's WaitDelay is 10s: returning within 5s shows the
		// process was killed, not waited out.
		t.Fatal("exec did not return after its context was cancelled")
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("stub process %d still exists after cancel (kill 0: %v)", pid, err)
	}
	// The goroutines exec started (os/exec's copiers, the context
	// watcher) end shortly after it returns.
	for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > before; {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines: %d before, %d after", before, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

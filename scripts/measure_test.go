package scripts

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// measureStub writes a stub province that records each call, fails every
// create (exit 1, "failed": something may exist) and fails the first
// $DESTROY_FAILS destroys of each env, and a project with a lockfile.
func measureStub(t *testing.T) (dir, project string) {
	t.Helper()
	dir = t.TempDir()
	province := `#!/usr/bin/env bash
echo "$*" >>"$T/calls"
case "$*" in
*" env create "*)
  echo '{"error":"boom","code":"failed"}'
  exit 1 ;;
*" env destroy "*)
  name=$(sed 's/.* env destroy \([^ ]*\) .*/\1/' <<<"$*")
  n=$(( $(cat "$T/destroy.$name" 2>/dev/null || echo 0) + 1 ))
  echo "$n" >"$T/destroy.$name"
  if [ "$n" -le "$DESTROY_FAILS" ]; then
    echo '{"error":"tofu destroy failed","code":"failed"}'
    exit 1
  fi
  echo '{"name":"'"$name"'"}' ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "province"), []byte(province), 0o755); err != nil {
		t.Fatal(err)
	}
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Fatal("measure-bake.sh needs jq on PATH")
	}
	if err := os.Symlink(jq, filepath.Join(dir, "jq")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"rsync", "ssh"} {
		os.WriteFile(filepath.Join(dir, c), []byte("#!/bin/sh\necho \"unexpected $0\" >&2\nexit 1\n"), 0o755)
	}
	project = t.TempDir()
	os.WriteFile(filepath.Join(project, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o600)
	cfg := filepath.Join(project, "site.yaml")
	os.WriteFile(cfg, []byte("user: dev\n"), 0o600)
	return dir, project
}

func runMeasure(t *testing.T, dir, project, destroyFails string) (calls []string, stderr string, code int) {
	t.Helper()
	cfg := filepath.Join(project, "site.yaml")
	cmd := exec.Command("bash", "measure-bake.sh", "--base-config", cfg, "--web-config", cfg,
		"--checkout", project, "--runs", "2", "--out", filepath.Join(dir, "out"))
	cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin", "T=" + dir, "DESTROY_FAILS=" + destroyFails}
	var e bytes.Buffer
	cmd.Stderr = &e
	err := cmd.Run()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "calls"))
	return strings.Split(strings.TrimSpace(string(b)), "\n"), e.String(), cmd.ProcessState.ExitCode()
}

func count(calls []string, sub string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

// A failed destroy stops the measurement: no further env is created, the
// leftover is retried on the way out, and the run exits non-zero even when
// the retry works.
func TestMeasureFailedDestroyStopsAndRetries(t *testing.T) {
	dir, project := measureStub(t)
	calls, stderr, code := runMeasure(t, dir, project, "1")
	if code == 0 {
		t.Fatalf("exit 0 after a failed destroy:\n%s", stderr)
	}
	if count(calls, " env create ") != 1 {
		t.Fatalf("measurement went on after a failed destroy:\n%s", strings.Join(calls, "\n"))
	}
	if count(calls, " env destroy ") != 2 {
		t.Fatalf("want the destroy and one retry:\n%s", strings.Join(calls, "\n"))
	}
	if strings.Contains(stderr, "left over") {
		t.Fatalf("reports a leftover after a retry that worked:\n%s", stderr)
	}
}

// An env that cannot be destroyed even on the retry is named, and the run
// exits non-zero.
func TestMeasureLeftoverIsReported(t *testing.T) {
	dir, project := measureStub(t)
	calls, stderr, code := runMeasure(t, dir, project, "99")
	if code == 0 {
		t.Fatalf("exit 0 with an env left over:\n%s", stderr)
	}
	if count(calls, " env destroy ") != 2 {
		t.Fatalf("want the destroy and one retry:\n%s", strings.Join(calls, "\n"))
	}
	name := strings.Fields(calls[0])[4]
	if !strings.Contains(stderr, "left over: "+name) {
		t.Fatalf("leftover %s not named:\n%s", name, stderr)
	}
}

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

// measureStub writes a stub province that records each call and answers
// creates by $CREATE (failed: exit 1, something may exist; refused: exit 2;
// ok: bootstrapped) and fails the first $DESTROY_FAILS destroys of each env;
// stub rsync and ssh, where the install fails when its flags match
// $INSTALL_FAIL; and a project with a lockfile.
func measureStub(t *testing.T) (dir, project string) {
	t.Helper()
	dir = t.TempDir()
	province := `#!/usr/bin/env bash
echo "$*" >>"$T/calls"
case "$*" in
*" env create "*)
  name=$(sed 's/.* env create \([^ ]*\) .*/\1/' <<<"$*")
  case "${CREATE:-failed}" in
  ok)
    echo '{"status":"bootstrapped","ssh":"ssh dev@'"$name"'","timings_ms":{"total":40000,"tofu_apply":6000,"prepare":20000,"bootstrap":9000,"recipe":3000}}' ;;
  refused)
    echo '{"error":"no","code":"refused"}'
    exit 2 ;;
  *)
    echo '{"error":"boom","code":"failed"}'
    exit 1 ;;
  esac ;;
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
		t.Fatal("measure-bake.sh needs jq on PATH: see Development in README.md")
	}
	if err := os.Symlink(jq, filepath.Join(dir, "jq")); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "rsync"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	ssh := `#!/usr/bin/env bash
case "${!#}" in
*"pnpm install"*)
  if [ -n "${INSTALL_FAIL:-}" ] && [[ "${!#}" == *"$INSTALL_FAIL"* ]]; then
    exit 1
  fi ;;
esac
exit 0
`
	os.WriteFile(filepath.Join(dir, "ssh"), []byte(ssh), 0o755)
	project = t.TempDir()
	os.WriteFile(filepath.Join(project, "pnpm-lock.yaml"), []byte("lockfileVersion: '9.0'\n"), 0o600)
	cfg := filepath.Join(project, "site.yaml")
	os.WriteFile(cfg, []byte("user: dev\n"), 0o600)
	return dir, project
}

func runMeasure(t *testing.T, dir, project, destroyFails string, env ...string) (calls []string, stderr string, code int) {
	t.Helper()
	cfg := filepath.Join(project, "site.yaml")
	cmd := exec.Command("bash", "measure-bake.sh", "--base-config", cfg, "--web-config", cfg,
		"--checkout", project, "--runs", "2", "--out", filepath.Join(dir, "out"))
	cmd.Env = append([]string{"PATH=" + dir + ":/usr/bin:/bin", "T=" + dir, "DESTROY_FAILS=" + destroyFails}, env...)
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

func summary(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "out", "summary.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Every run bootstrapped and every install worked: exit 0, every env
// destroyed, every run counted.
func TestMeasureAllGood(t *testing.T) {
	dir, project := measureStub(t)
	calls, stderr, code := runMeasure(t, dir, project, "0", "CREATE=ok")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, stderr)
	}
	if c, d := count(calls, " env create "), count(calls, " env destroy "); c != 5 || d != 5 {
		t.Fatalf("creates %d, destroys %d, want 5 each:\n%s", c, d, strings.Join(calls, "\n"))
	}
	if s := summary(t, dir); !strings.Contains(s, "runs counted\t2\t2") || !strings.Contains(s, "installs counted (exit 0)\t2\t2") ||
		!strings.Contains(s, "offline web install: status bootstrapped, exit 0") || strings.Contains(s, "FAILED") {
		t.Fatalf("summary:\n%s", s)
	}
}

// Refused creates measure nothing: the run fails, and says why.
func TestMeasureRefusedCreatesFail(t *testing.T) {
	dir, project := measureStub(t)
	calls, stderr, code := runMeasure(t, dir, project, "0", "CREATE=refused")
	if code == 0 {
		t.Fatalf("exit 0 with every create refused:\n%s", stderr)
	}
	if count(calls, " env destroy ") != 0 {
		t.Fatalf("destroyed an env a refused create never made:\n%s", strings.Join(calls, "\n"))
	}
	s := summary(t, dir)
	for _, want := range []string{"FAILED", "create refused", "no counted runs for base", "no counted runs for web", "offline"} {
		if !strings.Contains(s, want) || !strings.Contains(stderr, want) {
			t.Errorf("summary and stderr lack %q:\nsummary:\n%s\nstderr:\n%s", want, s, stderr)
		}
	}
}

// A failed install, here only the --offline one, fails the run.
func TestMeasureFailedInstallFails(t *testing.T) {
	dir, project := measureStub(t)
	_, stderr, code := runMeasure(t, dir, project, "0", "CREATE=ok", "INSTALL_FAIL=--offline")
	if code == 0 {
		t.Fatalf("exit 0 with the offline install failed:\n%s", stderr)
	}
	s := summary(t, dir)
	if !strings.Contains(s, "FAILED") || !strings.Contains(s, "run offline, web: install exited 1") || !strings.Contains(stderr, "install exited 1") {
		t.Fatalf("summary:\n%s\nstderr:\n%s", s, stderr)
	}
}

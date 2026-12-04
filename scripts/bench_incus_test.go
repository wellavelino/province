// Package scripts holds tests for the shell scripts in this directory.
package scripts

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// benchStubs writes stub province, incus, ps and curl commands into a bin
// dir. Each records its argv, one line per call, to $T/argv. The province
// stub fails `env create` when $T/fail-create exists.
func benchStubs(t *testing.T) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	stubs := map[string]string{
		"province": `#!/usr/bin/env bash
echo "province $*" >>"$T/argv"
case "$1 $2" in
"env create")
  if [ -e "$T/fail-create" ]; then
    echo "province: bootstrap failed" >&2
    echo '{"code":"failed","error":"bootstrap failed"}'
    exit 1
  fi
  echo "province-bootstrap: installing base packages" >&2
  echo '{"status":"bootstrapped","kind":"vm","tailscale_ip":"100.64.0.9","timings_ms":{"tofu_init":10,"tofu_apply":20,"prepare":30,"bootstrap":40,"total":100}}'
  ;;
"env destroy") echo '{"destroyed":true,"warnings":[]}'; touch "$T/destroyed-$3" ;;
esac
`,
		"incus": `#!/usr/bin/env bash
echo "incus $*" >>"$T/argv"
case "$*" in
*"free -m"*) printf '               total        used        free      shared  buff/cache   available\nMem:            1967         301         1200           1         466        1666\n' ;;
*"df -m /"*) printf 'Filesystem 1M-blocks Used Available Use%% Mounted on\n/dev/sda2 3900 933 2800 25%% /\n' ;;
*"systemd-analyze"*) echo 'Startup finished in 1.234s (firmware) + 2.5s (loader) + 3.1s (kernel) + 9.8s (userspace) = 16.634s' ;;
"image list"*) echo '[{"fingerprint":"aaa","cached":true},{"fingerprint":"bbb","cached":false}]' ;;
"info "*) exit 1 ;;
"network acl show"*) exit 1 ;;
esac
exit 0
`,
		"ps": `#!/usr/bin/env bash
echo "ps $*" >>"$T/argv"
echo "  954000 /usr/bin/qemu-system-x86_64 -S -name bench-x,debug-threads=on"
for n in $(ls "$T" | sed -n 's/^created-//p'); do echo "  975000 /usr/bin/qemu-system-x86_64 -S -name $n,debug-threads=on"; done
`,
		"curl": `#!/usr/bin/env bash
echo "curl $*" >>"$T/argv"
cat >"$T/curl-stdin"
echo '{"devices":[]}'
`,
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin, dir
}

// runBench runs scripts/bench-incus.sh with the stubs first on PATH.
func runBench(t *testing.T, bin, dir string, env []string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	// The province stub records the instance it "created" so the ps stub
	// can report a QEMU process for it.
	wrap := filepath.Join(bin, "province")
	body, _ := os.ReadFile(wrap)
	body = bytes.Replace(body, []byte(`"env create")`), []byte(`"env create")
  touch "$T/created-$3"`), 1)
	if err := os.WriteFile(wrap, body, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{"bench-incus.sh"}, args...)...)
	cmd.Env = append([]string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"T=" + dir,
		"HOME=" + dir,
		"BENCH_SETTLE=0",
	}, env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	return o.String(), e.String(), err
}

func jsonLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line is not JSON: %q: %v", sc.Text(), err)
		}
		out = append(out, m)
	}
	return out
}

func readNames(t *testing.T, out string) []string {
	t.Helper()
	b, _ := os.ReadFile(strings.TrimSuffix(out, ".jsonl") + ".names")
	return strings.Fields(string(b))
}

const secret = "tskey-auth-SECRETVALUE"

func TestBenchOneLinePerRun(t *testing.T) {
	bin, dir := benchStubs(t)
	out := filepath.Join(dir, "out.jsonl")
	_, stderr, err := runBench(t, bin, dir, []string{"TS_AUTHKEY=" + secret, "TS_API_KEY=k-api"},
		"--runs", "2", "--ram", "1024,2048", "--label", "base", "--out", out)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	lines := jsonLines(t, out)
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4 (2 runs x 2 ram)", len(lines))
	}
	for _, key := range []string{"label", "run", "case", "ok", "error", "wall_ms", "timings_ms", "host_qemu_rss_mib",
		"guest", "guest_disk_used_mib", "guest_boot", "destroy_ms", "province_sha", "started_at"} {
		if _, ok := lines[0][key]; !ok {
			t.Errorf("line has no %q: %v", key, lines[0])
		}
	}
	l := lines[0]
	if l["ok"] != true || l["label"] != "base" {
		t.Errorf("ok/label: %v", l)
	}
	c := l["case"].(map[string]any)
	if c["ram_mib"] != 1024.0 || c["kind"] != "vm" || c["cold"] != false || c["docker"] != false {
		t.Errorf("case: %v", c)
	}
	if lines[1]["case"].(map[string]any)["ram_mib"] != 2048.0 || lines[1]["run"] != 1.0 {
		t.Errorf("runs are not interleaved: second line %v", lines[1])
	}
	if l["host_qemu_rss_mib"] != 952.0 { // 975000 KiB = 952 MiB, its own process, not bench-x
		t.Errorf("rss: %v", l["host_qemu_rss_mib"])
	}
	g := l["guest"].(map[string]any)
	if g["used_mib"] != 301.0 || g["buffcache_mib"] != 466.0 || l["guest_disk_used_mib"] != 933.0 {
		t.Errorf("guest: %v disk %v", g, l["guest_disk_used_mib"])
	}
	if l["timings_ms"].(map[string]any)["bootstrap"] != 40.0 {
		t.Errorf("timings: %v", l["timings_ms"])
	}
	if l["guest_boot"].(map[string]any)["userspace_ms"] != 9800.0 {
		t.Errorf("guest_boot: %v", l["guest_boot"])
	}
	raw, _ := os.ReadFile(out)
	if bytes.Contains(raw, []byte("100.64.")) {
		t.Error("the JSONL carries a tailnet address")
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if bytes.Contains(argv, []byte(secret)) || bytes.Contains(argv, []byte("k-api")) {
		t.Errorf("a key reached a command line:\n%s", argv)
	}
	if n := strings.Count(string(argv), "province env destroy"); n != 4 {
		t.Errorf("%d destroys, want 4", n)
	}
	if names := readNames(t, out); len(names) != 4 || !strings.HasPrefix(names[0], "bench-") {
		t.Errorf("names file = %q, want the 4 env names", names)
	}
	if !strings.Contains(string(argv), "--ram 2048") || !strings.Contains(string(argv), "--apply --json") {
		t.Errorf("create args:\n%s", argv)
	}
	if strings.Contains(string(argv), "image delete") {
		t.Error("a warm run deleted cached images")
	}
}

// bench-sandbox.sh points BENCH_NAMES at a fixed file for its down.
func TestBenchNamesGoToBenchNames(t *testing.T) {
	bin, dir := benchStubs(t)
	out := filepath.Join(dir, "out.jsonl")
	names := filepath.Join(dir, "x.names")
	if _, stderr, err := runBench(t, bin, dir, []string{"TS_AUTHKEY=" + secret, "BENCH_NAMES=" + names}, "--runs", "1", "--out", out); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	b, _ := os.ReadFile(names)
	if got := strings.Fields(string(b)); len(got) != 1 || !strings.HasPrefix(got[0], "bench-") {
		t.Errorf("BENCH_NAMES file = %q", got)
	}
	if got := readNames(t, out); len(got) != 0 {
		t.Errorf("names also went to FILE.names: %q", got)
	}
}

func TestBenchColdDeletesOnlyCachedImages(t *testing.T) {
	bin, dir := benchStubs(t)
	out := filepath.Join(dir, "out.jsonl")
	if _, stderr, err := runBench(t, bin, dir, []string{"TS_AUTHKEY=" + secret}, "--runs", "1", "--cold", "--out", out); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if !strings.Contains(string(argv), "image delete local:aaa") || strings.Contains(string(argv), "bbb") {
		t.Errorf("cold run must delete cached image aaa only:\n%s", argv)
	}
	if c := jsonLines(t, out)[0]["case"].(map[string]any); c["cold"] != true {
		t.Errorf("case: %v", c)
	}
}

func TestBenchFailedCreateRecordsErrorAndCleansUp(t *testing.T) {
	bin, dir := benchStubs(t)
	out := filepath.Join(dir, "out.jsonl")
	if err := os.WriteFile(filepath.Join(dir, "fail-create"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, stderr, err := runBench(t, bin, dir, []string{"TS_AUTHKEY=" + secret}, "--runs", "1", "--out", out)
	if err == nil {
		t.Fatalf("a failed run must make the script exit non-zero\n%s", stderr)
	}
	lines := jsonLines(t, out)
	if len(lines) != 1 || lines[0]["ok"] != false || lines[0]["error"] != "bootstrap failed" {
		t.Fatalf("lines: %v", lines)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if !strings.Contains(string(argv), "province env destroy") {
		t.Errorf("no destroy after a failed create:\n%s", argv)
	}
}

func TestBenchRefusesWithoutAuthKey(t *testing.T) {
	bin, dir := benchStubs(t)
	_, stderr, err := runBench(t, bin, dir, nil, "--runs", "1")
	if err == nil || !strings.Contains(stderr, "TS_AUTHKEY") {
		t.Fatalf("err %v, stderr %q", err, stderr)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "argv")); statErr == nil {
		t.Error("ran commands without a key")
	}
}

func TestBenchDeletesLeftoverTailnetNodesWithKeyOnStdin(t *testing.T) {
	bin, dir := benchStubs(t)
	out := filepath.Join(dir, "out.jsonl")
	if _, stderr, err := runBench(t, bin, dir, []string{"TS_AUTHKEY=" + secret, "TS_API_KEY=k-api"}, "--runs", "1", "--out", out); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	argv, _ := os.ReadFile(filepath.Join(dir, "argv"))
	if !strings.Contains(string(argv), "curl ") || !strings.Contains(string(argv), "-K -") {
		t.Errorf("no tailnet check with curl -K -:\n%s", argv)
	}
	in, _ := os.ReadFile(filepath.Join(dir, "curl-stdin"))
	if !bytes.Contains(in, []byte("k-api")) {
		t.Errorf("curl's stdin does not carry the API key: %q", in)
	}
}

func TestBenchSummary(t *testing.T) {
	bin, dir := benchStubs(t)
	out := filepath.Join(dir, "out.jsonl")
	if _, stderr, err := runBench(t, bin, dir, []string{"TS_AUTHKEY=" + secret}, "--runs", "3", "--label", "base", "--out", out); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	stdout, stderr, err := runBench(t, bin, dir, nil, "--summary", out)
	if err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	for _, want := range []string{"| label |", "| base | vm 2048 MiB warm | 3/3 |", "| 952 (952-952) |"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("summary has no %q:\n%s", want, stdout)
		}
	}
}

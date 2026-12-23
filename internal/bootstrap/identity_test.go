package bootstrap

import (
	"os/exec"
	"strings"
	"testing"
)

// A process that has ended but that its parent has not collected can't be
// stopped, so waiting for it would never end.
func TestIdentityPidsSkipsEnded(t *testing.T) {
	script := string(IdentityScript())
	i := strings.Index(script, "ended() {")
	j := strings.Index(script, "# stop_all ends")
	if i < 0 || j < i {
		t.Fatal("no pids function")
	}
	fn := script[i:j]
	// tail takes the place of the shell that would collect the ended sleep.
	out, err := exec.Command("bash", "-c", fn+`
cp "$(command -v sleep)" "$1/a) b"
bash -c '"$0/a) b" 0.05 & exec tail -f /dev/null' "$1" &
parent=$!
"$1/a) b" 30 &
alive=$!
trap 'kill $parent $alive' EXIT
for _ in $(seq 100); do
  if grep -qs '^State:.Z' "/proc/$(cat /proc/$parent/task/$parent/children | tr -d ' ')/status"; then ended=1; break; fi
  sleep 0.05
done
[ -n "${ended:-}" ] || { echo "it did not end"; exit 1; }
[ "$(pids 'a) b')" = "$alive" ] || { echo "found $(pids 'a) b'), want $alive"; exit 1; }
`, "bash", t.TempDir()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}

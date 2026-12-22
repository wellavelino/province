package alert

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const token = "a-token-of-enough-length"

// rig is a Server whose fork and command wait until the test lets them end.
type rig struct {
	*Server
	url          string
	held         string
	now          time.Time
	forks, thens chan error // the results
	stop         func() error
	log          chan string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{now: time.Unix(1e9, 0), forks: make(chan error), thens: make(chan error), log: make(chan string, 100)}
	wait := func(ctx context.Context, c chan error) error {
		select {
		case err := <-c:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.Server = &Server{
		Token: token,
		Now:   func() time.Time { return r.now },
		Held:  func() (string, error) { return r.held, nil },
		Fork:  func(ctx context.Context) (any, error) { return "the fork", wait(ctx, r.forks) },
		Then: func(ctx context.Context, fork any) error {
			if fork != "the fork" {
				t.Errorf("the command got %v", fork)
			}
			return wait(ctx, r.thens)
		},
		Logf: func(format string, _ ...any) { r.log <- format },
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	r.url = "http://" + l.Addr().String() + "/alert"
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan error, 1)
	go func() { ended <- r.Run(ctx, l) }()
	r.stop = func() error {
		cancel()
		select {
		case err := <-ended:
			ended <- err
			return err
		case <-time.After(5 * time.Second):
			return errors.New("Run does not end")
		}
	}
	t.Cleanup(func() {
		if err := r.stop(); err != nil {
			t.Error(err)
		}
	})
	return r
}

// send returns the status and the reply.
func (r *rig) send(t *testing.T, method, body, auth string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, r.url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&got)
	return resp.StatusCode, got
}

func (r *rig) wantIgnored(t *testing.T, body, reason string) {
	t.Helper()
	code, got := r.send(t, "POST", body, "Bearer "+token)
	if why, _ := got["ignored"].(string); code != 200 || !strings.Contains(why, reason) {
		t.Errorf("%d %v, want it ignored: %s", code, got, reason)
	}
}

func (r *rig) wantStarted(t *testing.T, body string) {
	t.Helper()
	if code, got := r.send(t, "POST", body, "Bearer "+token); code != 202 || got["state"] != Copying {
		t.Errorf("%d %v", code, got)
	}
}

func (r *rig) waitFor(t *testing.T, state string) map[string]any {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		_, got := r.send(t, "GET", "", "Bearer "+token)
		if got["state"] == state {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("%v, want %s", got, state)
		}
	}
}

func TestAlert(t *testing.T) {
	r := newRig(t)
	r.waitFor(t, "waiting")
	r.wantIgnored(t, `{"status":"resolved","alerts":[]}`, "resolved")
	r.wantStarted(t, `{"status":"firing","alerts":[{"labels":{"alertname":"stuck"}}]}`)
	logged := len(r.log)
	r.wantIgnored(t, "", "being copied")
	if len(r.log) != logged {
		t.Error("it printed while the envs were being copied")
	}
	r.forks <- nil
	if got := r.waitFor(t, Running); got["fork"] != "the fork" {
		t.Errorf("%v", got)
	}
	r.wantIgnored(t, "", "still runs")
	r.thens <- nil
	r.waitFor(t, Done)

	r.held = "r1 is still there"
	r.wantIgnored(t, "", "r1")
	r.held = ""
	r.wantStarted(t, "not JSON")
	r.forks <- nil
	r.thens <- errors.New("exit status 1")
	if got := r.waitFor(t, Failed); got["error"] != "exit status 1" || got["fork"] != "the fork" {
		t.Errorf("%v", got)
	}
	r.wantStarted(t, "") // the copies are gone, and only a failed copy makes it wait
}

func TestFailedForkIsNotTriedAgainAtOnce(t *testing.T) {
	r := newRig(t)
	r.wantStarted(t, "")
	r.forks <- errors.New("no memory left")
	if got := r.waitFor(t, Failed); got["error"] != "no memory left" || got["fork"] != nil {
		t.Errorf("%v", got)
	}
	r.wantIgnored(t, "", "failed less than")
	r.update(func() { r.now = r.now.Add(retryAfter) })
	r.wantStarted(t, "")
}

func TestStopEndsTheIncident(t *testing.T) {
	for _, forked := range []bool{false, true} {
		r := newRig(t)
		r.wantStarted(t, "")
		if forked {
			r.forks <- nil
			r.waitFor(t, Running)
		}
		if err := r.stop(); err != nil {
			t.Fatal(err)
		}
		if r.last.State != Failed {
			t.Errorf("forked %v: Run ended before the incident: %+v", forked, r.last)
		}
		if why, err := r.start(canceled()); why == "" || err != nil {
			t.Errorf("an alert started something after the stop: %v", err)
		}
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestAlertRefusals(t *testing.T) {
	r := newRig(t)
	for _, auth := range []string{"", token, "Bearer ", "Bearer " + token + "x", "Basic " + token} {
		for _, method := range []string{"GET", "POST"} {
			if code, _ := r.send(t, method, "", auth); code != 401 {
				t.Errorf("%s with %q: %d", method, auth, code)
			}
		}
	}
	if code, _ := r.send(t, "DELETE", "", "Bearer "+token); code != 405 {
		t.Errorf("DELETE: %d", code)
	}
	if code, _ := r.send(t, "POST", strings.Repeat("x", maxBody+1), "Bearer "+token); code != 400 {
		t.Errorf("a big body: %d", code)
	}
	if r.last != nil {
		t.Errorf("one of them started %+v", r.last)
	}
}

func TestCheckAddress(t *testing.T) {
	for addr, ok := range map[string]bool{
		"127.0.0.1:9099": true, "[::1]:9099": true, "192.168.1.2:80": true, "100.64.0.7:80": true, "[fd7a:115c:a1e0::1]:80": true,
		"0.0.0.0:9099": false, "[::]:9099": false, ":9099": false, "8.8.8.8:80": false, "100.128.0.1:80": false, "localhost:80": false, "": false,
	} {
		if err := CheckAddress(addr); (err == nil) != ok {
			t.Errorf("%q: %v", addr, err)
		}
	}
}

func TestReadToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	for _, c := range []struct {
		text string
		mode os.FileMode
		want string // of the error
	}{
		{token + "\n", 0o600, ""},
		{token, 0o400, ""},
		{token, 0o640, "chmod 600"},
		{"short", 0o600, "at least"},
		{token + " " + token, 0o600, "one word"},
	} {
		_ = os.Remove(path)
		if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, c.mode); err != nil {
			t.Fatal(err)
		}
		got, err := ReadToken(path)
		if c.want == "" && (err != nil || got != token) || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%q %o: %q, %v", c.text, c.mode, got, err)
		}
	}
	if _, err := ReadToken(path + "-none"); err == nil {
		t.Error("no file, no error")
	}
}

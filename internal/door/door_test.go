package door

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wellavelino/province/internal/run"
)

func TestParse(t *testing.T) {
	for arg, want := range map[string]Service{
		"wiki.corp:443":              {"wiki.corp", 443, "wiki.corp:443"},
		"Pay.example:443=[::1]:9000": {"pay.example", 443, "[::1]:9000"},
		"db_1:5432=10.0.0.4:5433":    {"db_1", 5432, "10.0.0.4:5433"},
	} {
		if got, err := Parse(arg); err != nil || got != want {
			t.Errorf("%s: %+v, %v", arg, got, err)
		}
	}
	for _, arg := range []string{
		"", "wiki", "wiki:", ":80", "wiki:0", "wiki:70000", "wiki:http", "10.0.0.1:80", "[::1]:80", "localhost:80", "localhost.:80", "ip6-localhost:80", "controlplane.Tailscale.com:443", "tailscale.com.:443", "x:443=login.tailscale.com:443",
		"a b:80", "a\nb:80", "*:80", "-x:80", "wiki:80=", "wiki:80=other", "wiki:80=:90", strings.Repeat("a", 254) + ":80",
	} {
		if got, err := Parse(arg); err == nil {
			t.Errorf("%q is accepted: %+v", arg, got)
		}
	}
}

func TestLoopbacks(t *testing.T) {
	var services []Service
	for i := range 3000 {
		services = append(services, Service{Name: fmt.Sprint("s", i)})
	}
	seen := map[string]string{}
	for name, ip := range loopbacks(services) {
		if seen[ip] != "" || !strings.HasPrefix(ip, "127.77.") || net.ParseIP(ip) == nil {
			t.Fatalf("%s and %s have %s", name, seen[ip], ip)
		}
		seen[ip] = name
	}
}

// fakeGuest is a machine whose sshd is the Go one. It listens on the
// addresses asked for in this process.
func fakeGuest(t *testing.T) func(context.Context, io.Reader, io.Writer, ...string) error {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return func(_ context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
		cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if got := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))); got != argv[4] {
				return nil, fmt.Errorf("key %s, want %s", got, argv[4])
			}
			return nil, nil
		}}
		cfg.AddHostKey(host)
		c, chans, reqs, err := ssh.NewServerConn(&stdio{stdin.(*os.File), stdout.(*os.File)}, cfg)
		if err != nil {
			return err
		}
		go func() {
			for ch := range chans {
				_ = ch.Reject(ssh.Prohibited, "no")
			}
		}()
		var ls []net.Listener
		for req := range reqs {
			var want struct {
				Host string
				Port uint32
			}
			if req.Type != "tcpip-forward" || ssh.Unmarshal(req.Payload, &want) != nil {
				_ = req.Reply(false, nil)
				continue
			}
			l, err := net.Listen("tcp", fmt.Sprintf("%s:%d", want.Host, want.Port))
			_ = req.Reply(err == nil, nil)
			if err != nil {
				continue
			}
			ls = append(ls, l)
			go func() {
				for {
					in, err := l.Accept()
					if err != nil {
						return
					}
					ch, r, err := c.OpenChannel("forwarded-tcpip", ssh.Marshal(struct {
						Host  string
						Port  uint32
						From  string
						FPort uint32
					}{want.Host, want.Port, "127.0.0.1", 1}))
					if err != nil {
						in.Close()
						continue
					}
					go ssh.DiscardRequests(r)
					go func() { _, _ = io.Copy(ch, in); _ = ch.CloseWrite() }()
					go func() { _, _ = io.Copy(in, ch); in.Close() }()
				}
			}()
		}
		for _, l := range ls {
			l.Close()
		}
		return nil
	}
}

// log keeps what a door prints.
type log struct {
	mu    sync.Mutex
	lines []string
}

func (l *log) f(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *log) wait(t *testing.T, want string) {
	t.Helper()
	for range 500 {
		l.mu.Lock()
		all := strings.Join(l.lines, "\n")
		l.mu.Unlock()
		if strings.Contains(all, want) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no %q in %q", want, l.lines)
}

func port(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// use opens a door to a web server, calls it as the machine would, and closes
// the door.
func use(t *testing.T, guest func(context.Context, io.Reader, io.Writer, ...string) error, whileOpen func()) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "hello ", r.Host) }))
	defer srv.Close()
	wiki := Service{"wiki.corp", port(t), srv.Listener.Addr().String()}
	dead := Service{"dead.corp", port(t), fmt.Sprintf("127.0.0.1:%d", port(t))}
	ips := loopbacks([]Service{wiki, dead})
	if c, err := net.Dial("tcp", net.JoinHostPort(ips["wiki.corp"], strconv.Itoa(wiki.Port))); err == nil {
		c.Close()
	} else if strings.Contains(err.Error(), "assign") {
		t.Skip("this system has only 127.0.0.1")
	}

	var l log
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		err := (&Door{Services: []Service{wiki, dead}, Exec: guest, Logf: l.f}).Run(ctx)
		l.f("ended: %v", err)
		done <- err
	}()
	l.wait(t, "dead.corp")
	if whileOpen != nil {
		whileOpen()
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	for range 3 {
		res, err := client.Get(fmt.Sprintf("http://%s:%d/", ips["wiki.corp"], wiki.Port))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if !strings.HasPrefix(string(b), "hello") {
			t.Fatalf("got %q", b)
		}
	}
	l.wait(t, "done, ")
	if _, err := client.Get(fmt.Sprintf("http://%s:%d/", ips["dead.corp"], dead.Port)); err == nil {
		t.Fatal("a service that is down answered")
	}
	l.wait(t, "no connection: ")

	idle, err := net.Dial("tcp", net.JoinHostPort(ips["wiki.corp"], strconv.Itoa(wiki.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the door does not close while a connection is open")
	}
	if _, err := client.Get(fmt.Sprintf("http://%s:%d/", ips["wiki.corp"], wiki.Port)); err == nil {
		t.Fatal("the service still answers after the door closed")
	}
}

func TestDoor(t *testing.T) { use(t, fakeGuest(t), nil) }

// open runs a door until the returned function is called, which gives what
// Run returned.
func open(t *testing.T, d *Door) (closeDoor func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	return func() error {
		t.Helper()
		cancel()
		return ends(t, done)
	}
}

func ends(t *testing.T, done chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the door does not end")
		return nil
	}
}

func TestDoorFails(t *testing.T) {
	// A command that dies while it is given input, run as province runs vx.
	start := time.Now()
	d := &Door{Services: []Service{{"wiki", 80, "wiki:80"}}, Logf: t.Logf,
		Exec: func(ctx context.Context, stdin io.Reader, stdout io.Writer, _ ...string) error {
			return run.Local{}.Run(ctx, run.Cmd{Name: "sh", Args: []string{"-c", "echo no sshd >&2; exit 7"}, Stdin: stdin, Stdout: stdout})
		}}
	err := d.Run(context.Background())
	var ee *run.ExitError
	if !errors.As(err, &ee) || ee.Code != 7 || time.Since(start) > 5*time.Second {
		t.Fatalf("got %v after %s", err, time.Since(start))
	}
	// A machine that never answers ends with ctx.
	d.Exec = func(ctx context.Context, stdin io.Reader, _ io.Writer, _ ...string) error {
		_, err := io.Copy(io.Discard, stdin)
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := d.Run(ctx); err != nil {
		t.Fatalf("got %v", err)
	}
}

// The session ends while the door is open.
func TestDoorSessionDies(t *testing.T) {
	var l log
	boom := errors.New("machine is gone")
	die := make(chan struct{})
	guest := fakeGuest(t)
	d := &Door{Services: []Service{{"wiki", port(t), "127.0.0.1:1"}}, Logf: l.f,
		Exec: func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
			go func() { _ = guest(ctx, stdin, stdout, argv...) }()
			<-die
			return boom
		}}
	done := make(chan error, 1)
	go func() { done <- d.Run(context.Background()) }()
	l.wait(t, "is open")
	close(die)
	if err := ends(t, done); !errors.Is(err, boom) || strings.Contains(err.Error(), "EOF") {
		t.Fatalf("got %v", err)
	}
}

// A machine that opens connections all the time, also while the door opens
// and closes, can neither hold it open nor get more than maxConns.
func TestDoorFlood(t *testing.T) {
	sink, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	var l log
	var services []Service
	for i := range 8 {
		services = append(services, Service{fmt.Sprint("s", i), port(t), "sink:1"})
	}
	var dials, most atomic.Int32
	d := &Door{Services: services, Exec: fakeGuest(t), Logf: l.f,
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", sink.Addr().String())
			if n := dials.Add(1); err == nil && n > most.Load() {
				most.Store(n)
			}
			return c, err
		}}
	quit := make(chan struct{})
	var wg sync.WaitGroup
	for i, s := range services {
		addr := net.JoinHostPort(loopbacks(services)[s.Name], strconv.Itoa(services[i].Port))
		for range 4 {
			wg.Go(func() {
				var held []net.Conn
				defer func() {
					for _, c := range held {
						c.Close()
					}
				}()
				for {
					select {
					case <-quit:
						return
					default:
					}
					if c, err := net.Dial("tcp", addr); err == nil && len(held) < 50 {
						held = append(held, c)
					} else if err == nil {
						c.Close()
					}
					time.Sleep(time.Millisecond)
				}
			})
		}
	}
	closeDoor := open(t, d)
	l.wait(t, "s7:")
	l.wait(t, "refused, 64 connections")
	if err := closeDoor(); err != nil {
		t.Errorf("got %v", err)
	}
	close(quit)
	wg.Wait()
	if n := most.Load(); n > maxConns {
		t.Errorf("%d connections were made", n)
	}
}

// TestDoorRealSSHD runs the guest script with this computer's sshd. It needs
// root and a host key: PROVINCE_TEST_SSHD=1 go test ./internal/door
func TestDoorRealSSHD(t *testing.T) {
	if os.Getenv("PROVINCE_TEST_SSHD") == "" {
		t.Skip("PROVINCE_TEST_SSHD is not set")
	}
	hosts := filepath.Join(t.TempDir(), "hosts")
	const before = "127.0.0.1 localhost\n10.9.9.9 wiki.corp\n"
	if err := os.WriteFile(hosts, []byte(before), 0o644); err != nil {
		t.Fatal(err)
	}
	guest := func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error {
		// The machine's /etc/hosts is a file of this test.
		cmd := exec.CommandContext(ctx, "unshare", append([]string{"-m", "sh", "-c", `mount --bind "$0" /etc/hosts && exec "$@"`, hosts}, argv...)...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, os.Stderr
		return cmd.Run()
	}
	use(t, guest, func() {
		b, err := os.ReadFile(hosts)
		if err != nil || !strings.HasPrefix(string(b), "127.77.") || !strings.Contains(string(b), " dead.corp # province door ") || !strings.HasSuffix(string(b), before) {
			t.Errorf("hosts while open: %q, %v", b, err)
		}
	})
	if b, err := os.ReadFile(hosts); err != nil || string(b) != before {
		t.Errorf("hosts after: %q, %v", b, err)
	}
}

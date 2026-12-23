package door

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const secret = "s3cret-key"

func TestParseKeys(t *testing.T) {
	services := []Service{{Name: "api.corp", Port: 443}, {Name: "git.corp", Port: 443}}
	env := func(k string) string {
		return map[string]string{"KEY": secret, "LINE": secret + "\n", "TWO": "a b"}[k]
	}
	keys, err := ParseKeys([]string{"API.corp=KEY", "git.corp=KEY:private-token"}, services, env)
	if err != nil {
		t.Fatal(err)
	}
	if keys["api.corp"] != (Key{"Authorization", secret}) || keys["git.corp"] != (Key{"Private-Token", secret}) {
		t.Errorf("%+v", keys)
	}
	for _, args := range [][]string{
		{""}, {secret}, {"api.corp"}, {"api.corp="}, {"=KEY"}, {"api.corp=" + secret}, {"other.corp=KEY"}, {"api.corp=KEY", "api.corp=KEY:X-Api-Key"},
		{"api.corp=LINE"}, {"api.corp=TWO"}, {"api.corp=KEY:"}, {"api.corp=KEY:a b"}, {"api.corp=KEY:host"}, {"api.corp=KEY:connection"}, {"api.corp=KEY:proxy-authorization"},
	} {
		if keys, err := ParseKeys(args, services, env); err == nil {
			t.Errorf("%q is accepted: %+v", args, keys)
		} else if strings.Contains(err.Error(), secret) {
			t.Errorf("%q: the error has the key: %v", args, err)
		}
	}
}

func TestKeyIn(t *testing.T) {
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	auth := Key{"Authorization", secret}
	for _, c := range []struct {
		key        Key
		sent, want string
	}{
		{auth, "Bearer x", "Bearer " + secret},
		{auth, "token x y", "token " + secret},
		{auth, "x", secret},
		{auth, "", secret},
		{auth, "Basic " + b64("me:x"), "Basic " + b64("me:"+secret)},
		{auth, "basic " + b64("me:x:y"), "basic " + b64("me:"+secret)},
		{auth, "Basic " + b64("x:"), "Basic " + b64(secret+":")},
		{auth, "Basic ?", "Basic ?"},
		{Key{"X-Api-Key", secret}, "Bearer x", secret},
	} {
		if got, ok := c.key.in(c.sent); got != c.want || ok != (got != c.sent) {
			t.Errorf("%s %q: %q, want %q", c.key.Header, c.sent, got, c.want)
		}
	}
}

// keyedDoor opens a door with a key to a TLS server that answers with what it
// got, and returns an HTTP client that is the machine, and what the door
// prints.
func keyedDoor(t *testing.T, name string, h http.HandlerFunc) (*http.Client, Service, *log) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	s := Service{name, port(t), srv.Listener.Addr().String()}
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	ip := loopbacks([]Service{s})[name]
	if l, err := net.Listen("tcp", ip+":0"); err != nil {
		t.Skip("this system has only 127.0.0.1")
	} else {
		l.Close()
	}

	guest, trust := fakeGuest(t), x509.NewCertPool()
	exec := func(ctx context.Context, in io.Reader, out io.Writer, argv ...string) error {
		if !trust.AppendCertsFromPEM([]byte(argv[7])) {
			t.Error("the machine got no certificate")
		}
		return guest(ctx, in, out, argv...)
	}
	l, opened := &log{}, make(chan struct{})
	closeDoor := open(t, &Door{Services: []Service{s}, Keys: Keys{name: {"Authorization", secret}, "elsewhere": {"X", "y"}}, Exec: exec, Logf: l.f, Opened: func() { close(opened) }, roots: roots})
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatalf("the door does not open: %q", l.lines)
	}
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: trust},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip, strconv.Itoa(s.Port)))
		},
	}}
	t.Cleanup(func() {
		if err := closeDoor(); err != nil {
			t.Error(err)
		}
		client.CloseIdleConnections()
		if all := strings.Join(l.lines, "\n"); strings.Contains(all, secret) {
			t.Errorf("the door prints the key: %s", all)
		}
	})
	return client, s, l
}

func TestKeyedDoor(t *testing.T) {
	// httptest's certificate is for example.com.
	client, s, l := keyedDoor(t, "example.com", func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s host=%s auth=%q other=%q body=%d", r.Method, r.URL, r.Host, r.Header["Authorization"], r.Header["X-Other"], len(b))
	})
	host := fmt.Sprintf("example.com:%d", s.Port)
	call := func(method, body string, change func(*http.Request)) string {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), method, "https://"+host+"/a?b=c", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		change(req)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return strconv.Itoa(res.StatusCode) + " " + string(b)
	}
	for _, c := range []struct {
		name, method, body string
		change             func(*http.Request)
		want               string
	}{
		{"placeholder", "GET", "", func(r *http.Request) { r.Header.Set("Authorization", "Bearer placeholder") }, `200 GET /a?b=c host=` + host + ` auth=["Bearer ` + secret + `"] other=[] body=0`},
		{"no header", "GET", "", func(*http.Request) {}, `200 GET /a?b=c host=` + host + ` auth=[] other=[] body=0`},
		{"other header", "GET", "", func(r *http.Request) { r.Header.Set("X-Other", "placeholder") }, `200 GET /a?b=c host=` + host + ` auth=[] other=["placeholder"] body=0`},
		{"large body", "POST", strings.Repeat("x", 3<<20), func(r *http.Request) { r.Header.Set("Authorization", "Bearer p") }, `200 POST /a?b=c host=` + host + ` auth=["Bearer ` + secret + `"] other=[] body=3145728`},
		{"other site of the server", "GET", "", func(r *http.Request) { r.Host = "evil.example"; r.Header.Set("Authorization", "Bearer p") }, `200 GET /a?b=c host=` + host + ` auth=["Bearer ` + secret + `"] other=[] body=0`},
		{"trace", "TRACE", "", func(r *http.Request) { r.Header.Set("Authorization", "Bearer p") }, "405 "},
	} {
		if got := call(c.method, c.body, c.change); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
	}
	l.wait(t, `"GET" with the key`)

	// Go's client doesn't send these.
	for target, want := range map[string]string{
		"x:https://evil.example/steal":  "400 Bad Request",
		"*":                             "400 Bad Request",
		"https://evil.example/steal":    "GET /steal host=" + host,
		"https://a:b@evil.example/a%2f": "GET /a%2f host=" + host,
		"//evil.example/steal":          "host=" + host,
	} {
		tr := client.Transport.(*http.Transport)
		raw, err := tr.DialContext(t.Context(), "tcp", "")
		if err != nil {
			t.Fatal(err)
		}
		c := tls.Client(raw, &tls.Config{RootCAs: tr.TLSClientConfig.RootCAs, ServerName: "example.com"})
		fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: example.com\r\nAuthorization: Bearer p\r\nConnection: close\r\n\r\n", target)
		b, _ := io.ReadAll(c)
		c.Close()
		if !strings.Contains(string(b), want) || strings.Contains(string(b), "host=evil") {
			t.Errorf("%s: %q, want %q", target, b, want)
		}
	}
}

// abandon opens many connections to a service with a key, sends request over
// each, reads until answered is true for what came back, and leaves. It fails if
// what served them does not end soon.
func abandon(t *testing.T, d *Door, request string, answered func(string) bool) {
	t.Helper()
	s := Service{"example.com", 443, "example.com:443"}
	d.Logf = func(string, ...any) {}
	d.Services, d.Keys = []Service{s}, Keys{s.Name: {"Authorization", secret}}
	_, certs, err := d.certificates()
	if err != nil {
		t.Fatal(err)
	}
	web := d.serveKeyed(s, d.Keys[s.Name], certs[s.Name])
	defer web.stop()
	before := runtime.NumGoroutine()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 40 {
				raw, err := web.connect(t.Context())
				if err != nil {
					t.Error(err)
					return
				}
				c := tls.Client(raw, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec
				fmt.Fprint(c, request)
				var got string
				for b := make([]byte, 1024); !answered(got); {
					n, err := c.Read(b)
					if err != nil {
						t.Error(err)
						break
					}
					got += string(b[:n])
				}
				time.Sleep(2 * time.Millisecond)
				raw.Close()
			}
		})
	}
	wg.Wait()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		n := runtime.NumGoroutine() - before
		if n < 20 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines stay after 320 connections", n)
		}
	}
}

// The machine may leave before a slow service has answered. No connection or
// request may go on then, because its slot of the door is free again.
func TestKeyedDoorSlowService(t *testing.T) {
	for name, request := range map[string]string{
		"get":            "GET / HTTP/1.1\r\nHost: x\r\n\r\n",
		"body not sent":  "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n",
		"body half sent": "POST / HTTP/1.1\r\nHost: x\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			var dials, most atomic.Int64
			abandon(t, &Door{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
				n := dials.Add(1)
				defer dials.Add(-1)
				for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
				}
				select { // a dial goes on for a while when its request is gone
				case <-ctx.Done():
				case <-time.After(2 * time.Second):
				}
				return nil, errors.New("no answer")
			}}, request, func(string) bool { return true })
			if n := most.Load(); n == 0 || n > maxConns {
				t.Errorf("%d connections at once, want at most %d", n, maxConns)
			}
		})
	}
}

// The same after an upgrade, with a service that does not close its end.
func TestKeyedDoorAbandonedUpgrade(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		t.Cleanup(func() { c.Close() })
		fmt.Fprint(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	}))
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	var up atomic.Int64
	abandon(t, &Door{roots: roots, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		if err != nil {
			return nil, err
		}
		up.Add(1)
		return &counted{Conn: c, open: &up}, nil
	}}, "GET / HTTP/1.1\r\nHost: x\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n",
		func(got string) bool { return strings.Contains(got, "\r\n\r\n") })
	for deadline := time.Now().Add(5 * time.Second); up.Load() != 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d connections to the service stay open", up.Load())
		}
	}
}

type counted struct {
	net.Conn
	open *atomic.Int64
	once sync.Once
}

func (c *counted) Close() error {
	c.once.Do(func() { c.open.Add(-1) })
	return c.Conn.Close()
}

// TestKeyedDoorStreams wants each part of an answer at once, and a connection
// that is used both ways.
func TestKeyedDoorStreams(t *testing.T) {
	next := make(chan struct{})
	client, s, _ := keyedDoor(t, "example.com", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") != "" {
			c, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer c.Close()
			fmt.Fprint(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
			line, _ := rw.ReadString('\n')
			fmt.Fprint(c, "echo ", line)
			return
		}
		fmt.Fprint(w, "one")
		w.(http.Flusher).Flush()
		<-next
		fmt.Fprint(w, "two")
	})
	url := fmt.Sprintf("https://example.com:%d/", s.Port)
	res, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b := make([]byte, 3)
	if _, err := io.ReadFull(res.Body, b); err != nil || string(b) != "one" {
		t.Fatalf("%q, %v", b, err)
	}
	close(next)
	if b, err := io.ReadAll(res.Body); err != nil || string(b) != "two" {
		t.Fatalf("%q, %v", b, err)
	}

	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "echo")
	res, err = client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	fmt.Fprint(res.Body.(io.Writer), "hi\n")
	if line, err := bufio.NewReader(res.Body).ReadString('\n'); line != "echo hi\n" {
		t.Errorf("%q, %v", line, err)
	}
}

// An answer that the service breaks off must not look complete.
func TestKeyedDoorCutAnswer(t *testing.T) {
	client, s, _ := keyedDoor(t, "example.com", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "one")
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	res, err := client.Get(fmt.Sprintf("https://example.com:%d/", s.Port))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if b, err := io.ReadAll(res.Body); err == nil || string(b) != "one" {
		t.Errorf("%q, %v", b, err)
	}
}

// TestKeyedDoorWrongService wants no key sent to a server that is not the
// service, nor over a connection without TLS.
func TestKeyedDoorWrongService(t *testing.T) {
	client, s, l := keyedDoor(t, "api.corp", func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("a server without a certificate for api.corp got a call: %v", r.Header)
	})
	res, err := client.Get(fmt.Sprintf("https://api.corp:%d/", s.Port))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusBadGateway {
		t.Error(res.Status)
	}
	l.wait(t, "api.corp")
	l.wait(t, "no answer: ")
	res, err = client.Get(fmt.Sprintf("http://api.corp:%d/", s.Port))
	if err == nil {
		res.Body.Close()
		if res.StatusCode != http.StatusBadRequest {
			t.Errorf("without TLS: %s", res.Status)
		}
	}
}

// TestKeyedDoorRealGuest runs the real script, which needs root, sshd and
// ca-certificates, and changes this machine's /etc for a moment.
func TestKeyedDoorRealGuest(t *testing.T) {
	if os.Getenv("PROVINCE_TEST_SSHD") == "" {
		t.Skip("PROVINCE_TEST_SSHD is not set")
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "got ", r.Header.Get("Authorization"))
	}))
	defer srv.Close()
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	state := func() string {
		b, err := exec.Command("sh", "-c", "sha256sum /etc/ssl/certs/ca-certificates.crt /etc/hosts; ls /etc/ssl/certs /usr/local/share/ca-certificates | sort | sha256sum").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if out, err := exec.Command("update-ca-certificates", "--fresh").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	before := state()
	s := Service{"example.com", port(t), srv.Listener.Addr().String()}
	var l log
	opened := make(chan struct{})
	closeDoor := open(t, &Door{
		Services: []Service{s}, Keys: Keys{s.Name: {"Authorization", secret}}, Logf: l.f, roots: roots, Opened: func() { close(opened) },
		Exec: func(ctx context.Context, in io.Reader, out io.Writer, argv ...string) error {
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, os.Stderr
			return cmd.Run()
		},
	})
	select {
	case <-opened:
	case <-time.After(20 * time.Second):
		t.Fatalf("the door does not open: %q", l.lines)
	}
	for _, argv := range [][]string{
		{"curl", "-sS", "--noproxy", "*", "--cacert", "/etc/ssl/certs/ca-certificates.crt", "-H", "Authorization: Bearer placeholder", fmt.Sprintf("https://example.com:%d/", s.Port)},
		{"/usr/bin/python3", "-c", "import ssl,urllib.request as u;print(u.build_opener(u.ProxyHandler({}),u.HTTPSHandler(context=ssl.create_default_context(capath='/etc/ssl/certs'))).open(u.Request('" + fmt.Sprintf("https://example.com:%d/", s.Port) + "',headers={'Authorization':'Bearer placeholder'})).read().decode())"},
	} {
		b, err := exec.Command(argv[0], argv[1:]...).CombinedOutput()
		if err != nil || strings.TrimSpace(string(b)) != "got Bearer "+secret {
			t.Errorf("%s: %q, %v", argv[0], b, err)
		}
	}
	if err := closeDoor(); err != nil {
		t.Error(err)
	}
	if after := state(); after != before {
		t.Errorf("the door leaves something behind:\n%s\n%s", before, after)
	}
}

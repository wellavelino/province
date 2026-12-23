package door

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	stdlog "log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/province/internal/errs"
)

// Key is a secret that a door puts into the calls to one service. The machine
// never holds it: it sends a placeholder, or anything else, in its place.
type Key struct {
	Header string // the header that carries it
	value  string
}

// Keys has the keys by the name of their service.
type Keys map[string]Key

// ParseKeys reads <name>=<variable> or <name>=<variable>:<header> for services.
// The key itself is in that environment variable, so that it is on no command
// line. Without a header it goes into Authorization.
func ParseKeys(args []string, services []Service, getenv func(string) string) (Keys, error) {
	keys := Keys{}
	for _, arg := range args {
		name, from, ok := strings.Cut(arg, "=")
		if !ok {
			name = "" // the argument could be the key itself, put there by mistake
		}
		name = strings.ToLower(name)
		variable, header, other := strings.Cut(from, ":")
		if !other {
			header = "Authorization"
		}
		header = textproto.CanonicalMIMEHeaderKey(header)
		value := getenv(variable)
		var err error
		switch {
		case name == "" || variable == "":
			err = errors.New("want <name>=<variable>, or <name>=<variable>:<header>")
		case !slices.ContainsFunc(services, func(s Service) bool { return s.Name == name }):
			err = errors.New("the copy is given no service of that name")
		case keys[name].value != "":
			err = errors.New("that service has a key already")
		case !isToken(header) || slices.Contains(notForKeys, header):
			err = errors.New("a key cannot go into that header")
		case value == "":
			err = errors.New("that environment variable is not set")
		case strings.ContainsFunc(value, func(r rune) bool { return r <= ' ' || r > '~' }):
			err = errors.New("the value of that environment variable cannot be in a header: does it have a space or a new line?")
		}
		if err != nil {
			// Without the rest, for the same reason.
			return nil, errs.Refusedf("--key for %q: %v", name, err)
		}
		keys[name] = Key{Header: header, value: value}
	}
	return keys, nil
}

func isToken(s string) bool {
	return s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
	})
}

// notForKeys are headers that net/http sets by itself or doesn't pass on.
var notForKeys = []string{
	"Host", "Connection", "Content-Length", "Transfer-Encoding", "Trailer", "Te", "Upgrade", "Keep-Alive",
	"Proxy-Connection", "Proxy-Authenticate", "Proxy-Authorization", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
}

// Values returns the secrets, for a redactor.
func (k Keys) Values() []string {
	var all []string
	for _, key := range k {
		all = append(all, key.value, base64.StdEncoding.EncodeToString([]byte(key.value)))
	}
	return all
}

// in returns what the machine sent in the key's header, with the key in place
// of the machine's own. It is false if there was no place for it.
func (k Key) in(sent string) (string, bool) {
	if k.Header != "Authorization" {
		return k.value, true
	}
	scheme, rest, ok := strings.Cut(sent, " ")
	if !ok {
		return k.value, true
	}
	if !strings.EqualFold(scheme, "Basic") {
		return scheme + " " + k.value, true // Bearer, token
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rest))
	if err != nil {
		return sent, false
	}
	user, password, _ := strings.Cut(string(b), ":")
	if password == "" {
		user = k.value // some services take the key as the user name
	} else {
		password = k.value
	}
	return scheme + " " + base64.StdEncoding.EncodeToString([]byte(user+":"+password)), true
}

// Example returns what a machine may send in the key's header.
func (k Key) Example() string {
	if k.Header == "Authorization" {
		return "Bearer placeholder"
	}
	return "placeholder"
}

// authority signs the certificates the machine sees for services with a key.
// It lives for one door, its own key never leaves this process, and it is good
// for those services' names only.
type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newAuthority(names []string) (*authority, error) {
	a := &authority{}
	var err error
	if a.key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		return nil, err
	}
	t := certFor("province door")
	t.IsCA, t.BasicConstraintsValid, t.MaxPathLenZero = true, true, true
	t.KeyUsage = x509.KeyUsageCertSign
	t.PermittedDNSDomains, t.PermittedDNSDomainsCritical = names, true
	der, err := x509.CreateCertificate(rand.Reader, t, t, a.key.Public(), a.key)
	if err != nil {
		return nil, err
	}
	a.pem = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	a.cert, err = x509.ParseCertificate(der)
	return a, err
}

func (a *authority) issue(name string) (tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	t := certFor(name)
	t.DNSNames = []string{name}
	t.KeyUsage = x509.KeyUsageDigitalSignature
	t.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	der, err := x509.CreateCertificate(rand.Reader, t, a.cert, key.Public(), a.key)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, err
}

func certFor(name string) *x509.Certificate {
	if len(name) > 64 {
		name = "province door" // the most a common name can hold
	}
	return &x509.Certificate{
		SerialNumber: new(big.Int).SetBytes([]byte(rand.Text())),
		Subject:      pkix.Name{CommonName: name},
		// The clock of a copy may be off.
		NotBefore: time.Now().Add(-7 * 24 * time.Hour),
		NotAfter:  time.Now().Add(365 * 24 * time.Hour),
	}
}

const maxHeader = 64 << 10

// keyed is a web server between the machine and a service with a key.
type keyed struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
	srv   *http.Server
	up    *http.Transport
}

// serveKeyed answers for s with cert, and passes each request on to s with the
// key in it. Both sides are always TLS, and the service has to prove that it is
// s.Name, so the key goes to no other.
func (d *Door) serveKeyed(s Service, key Key, cert tls.Certificate) *keyed {
	name := strings.TrimSuffix(s.Name, ".")
	host := name
	if s.Port != 443 {
		host = net.JoinHostPort(name, strconv.Itoa(s.Port))
	}
	k := &keyed{conns: make(chan net.Conn), done: make(chan struct{})}
	k.up = &http.Transport{
		DialContext:         func(ctx context.Context, _, _ string) (net.Conn, error) { return d.dial(ctx, s.Target) },
		TLSClientConfig:     &tls.Config{ServerName: name, RootCAs: d.roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: dialTimeout,
		IdleConnTimeout:     time.Minute,
		DisableCompression:  true,
		// A dial goes on when the machine has left, and its slot is free again.
		MaxConnsPerHost: maxConns,
	}
	silent := stdlog.New(io.Discard, "", 0)
	proxy := &httputil.ReverseProxy{
		Transport:     k.up,
		ErrorLog:      silent,
		FlushInterval: -1, // at once: an answer may come word by word
		Rewrite: func(r *httputil.ProxyRequest) {
			// Not what the machine asked for: a server can hold many sites.
			in := r.Out.URL
			r.Out.URL = &url.URL{Scheme: "https", Host: host, Path: in.Path, RawPath: in.RawPath, RawQuery: in.RawQuery}
			r.Out.Host = host
			put := false
			sent := r.Out.Header[key.Header]
			for i := range sent {
				var ok bool
				sent[i], ok = key.in(sent[i])
				put = put || ok
			}
			if put {
				d.Logf("%s: %.16q with the key", s, r.Out.Method)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				d.Logf("%s: no answer: %v", s, err)
			}
			w.WriteHeader(http.StatusBadGateway)
		},
	}
	k.srv = &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodTrace || r.Method == http.MethodConnect {
				w.WriteHeader(http.StatusMethodNotAllowed) // TRACE sends the headers back
				return
			}
			if r.URL.Opaque != "" || !strings.HasPrefix(r.URL.Path, "/") {
				w.WriteHeader(http.StatusBadRequest) // it could name another site
				return
			}
			proxy.ServeHTTP(w, r)
		}),
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    maxHeader,
		ErrorLog:          silent,
		// Without this a request would go on after the machine has left, and
		// its slot is free again: net/http doesn't see that in every case.
		// ReverseProxy breaks off an answer that was cut off only if it finds
		// the server in the context.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			calls := c.(*tls.Conn).NetConn().(served).ctx
			return context.WithValue(calls, http.ServerContextKey, ctx.Value(http.ServerContextKey))
		},
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){}, // HTTP/1.1 only
	}
	go func() { _ = k.srv.ServeTLS(k, "", "") }()
	return k
}

// connect opens a connection to the web server. A connection of the ssh
// package has no deadlines, which net/http needs, so it cannot be used itself.
func (k *keyed) connect(ctx context.Context) (net.Conn, error) {
	ours, theirs := net.Pipe()
	calls, cancel := context.WithCancel(ctx)
	select {
	case k.conns <- served{theirs, calls}:
		return whole{ours, cancel}, nil
	case <-ctx.Done():
	case <-k.done:
	}
	cancel()
	return nil, net.ErrClosed
}

func (k *keyed) stop() {
	_ = k.srv.Close()
	k.up.CloseIdleConnections()
}

func (k *keyed) Accept() (net.Conn, error) {
	select {
	case c := <-k.conns:
		return c, nil
	case <-k.done:
		return nil, net.ErrClosed
	}
}

func (k *keyed) Close() error {
	k.once.Do(func() { close(k.done) })
	return nil
}

func (*keyed) Addr() net.Addr { return addr{} }

// served is the web server's end of a pipe. Its requests end with ctx.
type served struct {
	net.Conn
	ctx context.Context
}

// whole is the machine's end. It closes as a whole once the machine sends no
// more, and ends the requests that were made over it.
type whole struct {
	net.Conn
	cancel context.CancelFunc
}

func (w whole) CloseWrite() error { return w.Close() }

func (w whole) Close() error {
	w.cancel()
	return w.Conn.Close()
}

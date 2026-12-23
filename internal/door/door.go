// Package door lets a sealed machine reach named services, and nothing else.
//
// The machine needs no network for it. Province runs an sshd in the machine,
// for one session only, over the machine's console channel. It asks that sshd
// to listen on loopback addresses in the machine, and connects each connection
// made there to the service itself, from outside. So the machine can name only
// the services it was given, uses the network of whoever runs province to
// reach them, and loses them when province ends.
package door

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/wellavelino/province/internal/errs"
)

// Service is one service a machine may reach.
type Service struct {
	Name   string // the host name programs in the machine use
	Port   int
	Target string // host:port connected to, as seen from outside the machine
}

func (s Service) String() string {
	addr := net.JoinHostPort(s.Name, strconv.Itoa(s.Port))
	if s.Target != addr {
		return addr + " (" + s.Target + ")"
	}
	return addr
}

// Parse reads <name>:<port> or <name>:<port>=<host>:<port>. The second form
// sends what is meant for the name to another service, such as a stand-in.
func Parse(arg string) (Service, error) {
	addr, target, other := strings.Cut(arg, "=")
	name, port, err := splitAddr(addr)
	name = strings.ToLower(name)
	if err == nil && net.ParseIP(name) != nil {
		err = fmt.Errorf("%s is an address: programs in the copy need a name", name)
	}
	if err == nil && !validHost(name) {
		err = fmt.Errorf("%q is not a host name", name)
	}
	if n := strings.TrimSuffix(name, "."); err == nil && (n == "localhost" || n == "ip6-localhost" || n == "ip6-loopback") {
		err = errors.New("localhost is the copy itself")
	}
	host := name
	if !other {
		target = addr
	} else if err == nil {
		host, _, err = splitAddr(target)
	}
	if err == nil && (tailscales(name) || tailscales(host)) {
		err = errors.New("the copy holds the original's Tailscale login, and going online with it would break the original")
	}
	if err != nil {
		return Service{}, errs.Refusedf("--to %s: %v (want <name>:<port>, or <name>:<port>=<host>:<port>)", arg, err)
	}
	return Service{Name: name, Port: port, Target: target}, nil
}

// tailscales tells whether host is one of Tailscale's own servers.
func tailscales(host string) bool {
	host = "." + strings.TrimSuffix(strings.ToLower(host), ".")
	return strings.HasSuffix(host, ".tailscale.com")
}

func splitAddr(addr string) (string, int, error) {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.Atoi(p)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, fmt.Errorf("%q is not a port", p)
	}
	if host == "" {
		return "", 0, errors.New("no host")
	}
	return host, port, nil
}

// validHost keeps out what has a meaning in /etc/hosts or sshd's options.
func validHost(name string) bool {
	return len(name) <= 253 && !strings.HasPrefix(name, "-") && strings.Trim(strings.ToLower(name), "abcdefghijklmnopqrstuvwxyz0123456789-._") == "" &&
		!strings.ContainsFunc(name, func(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune(`"'\*?/,`, r) })
}

// loopbacks gives each name an address of its own in 127.77.0.0/16, so that
// services with the same port don't clash.
func loopbacks(services []Service) map[string]string {
	ips, used := map[string]string{}, map[uint16]bool{}
	for _, s := range services {
		if ips[s.Name] != "" {
			continue
		}
		h := fnv.New32a()
		h.Write([]byte(s.Name))
		n := uint16(h.Sum32())
		for used[n] || n == 0 || n == 0xffff {
			n++
		}
		used[n] = true
		ips[s.Name] = fmt.Sprintf("127.77.%d.%d", n>>8, n&0xff)
	}
	return ips
}

// guest starts the session's sshd. It adds the names to /etc/hosts, in front
// so that they win, and takes out exactly those lines at the end.
//
// With $4 it also makes the machine trust that certificate until then.
//
//	$1 public key, $2 lines for /etc/hosts, $3 PermitListen, $4 certificate
const guest = `set -eu
dir=$(mktemp -d /run/province-door.XXXXXX)
tag="# province door ${dir##*.}"
ca=/usr/local/share/ca-certificates/province-door-${dir##*.}.crt
cleanup() {
  grep -vF "$tag" /etc/hosts >"$dir/hosts" || true
  cat "$dir/hosts" >/etc/hosts
  if [ -e "$ca" ]; then
    rm -f "$ca"
    update-ca-certificates --fresh </dev/null >/dev/null 2>&1 || true
  fi
  rm -rf "$dir"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
printf '%s\n' "$1" >"$dir/key"
{ printf '%s\n' "$2" | sed "s/\$/ $tag/"; cat /etc/hosts; } >"$dir/hosts"
cat "$dir/hosts" >/etc/hosts
if [ -n "$4" ]; then
  command -v update-ca-certificates >/dev/null || { echo "a service with a key needs the package ca-certificates in the machine" >&2; exit 1; }
  mkdir -p "${ca%/*}"
  printf '%s' "$4" >"$ca"
  said=$(update-ca-certificates </dev/null 2>&1) || { printf '%s\n' "$said" >&2; exit 1; }
fi
mkdir -p /run/sshd
/usr/sbin/sshd -i -e -f /dev/null -o LogLevel=ERROR -o UsePAM=yes -o StrictModes=no \
  -o HostKey=/etc/ssh/ssh_host_ed25519_key -o AuthorizedKeysFile="$dir/key" \
  -o PermitRootLogin=prohibit-password -o AuthenticationMethods=publickey \
  -o AllowTcpForwarding=remote -o GatewayPorts=clientspecified -o "PermitListen=$3" \
  -o AllowStreamLocalForwarding=no -o AllowAgentForwarding=no -o X11Forwarding=no \
  -o PermitTunnel=no -o PermitTTY=no -o ForceCommand=/bin/false`

// Door is an open door of one machine.
type Door struct {
	Services []Service
	Keys     Keys // of the services that need one
	// Exec runs argv as root in the machine.
	Exec func(ctx context.Context, stdin io.Reader, stdout io.Writer, argv ...string) error
	// Dial connects to a service; nil means the network of this computer.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	Logf func(format string, args ...any)
	// Opened, if not nil, is called once all services can be reached.
	Opened func()

	roots *x509.CertPool // that a service with a key is checked against; nil means this computer's
}

const (
	openTimeout  = 30 * time.Second
	dialTimeout  = 10 * time.Second
	closeTimeout = 10 * time.Second
	// A machine with Java takes long to change what it trusts.
	trustTimeout = 30 * time.Second
	// maxConns bounds what a machine can cost this computer. Each connection
	// holds up to 2 MB that its other end has not read.
	maxConns = 64
)

// Run keeps the door open until ctx is done, which is not an error.
func (d *Door) Run(ctx context.Context) error {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return err
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		return err
	}
	trust, certs, err := d.certificates()
	if err != nil {
		return err
	}
	openTimeout, closeTimeout := openTimeout, closeTimeout
	if trust != "" {
		openTimeout += trustTimeout
		closeTimeout += trustTimeout
	}
	ips := loopbacks(d.Services)
	var hosts, listen []string
	named := map[string]bool{}
	for _, s := range d.Services {
		if !named[s.Name] {
			named[s.Name] = true
			hosts = append(hosts, ips[s.Name]+" "+s.Name)
		}
		listen = append(listen, net.JoinHostPort(ips[s.Name], strconv.Itoa(s.Port)))
	}

	// The session outlives ctx a little, so that the guest can clean up.
	execCtx, kill := context.WithCancel(context.WithoutCancel(ctx))
	defer kill()
	// Files, not io.Pipe: a command that dies would wait for its stdin to end.
	inR, inW, err := os.Pipe()
	if err != nil {
		return err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return err
	}
	ended := make(chan error, 1)
	go func() {
		err := d.Exec(execCtx, inR, outW, "sh", "-c", guest, "province-door",
			strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))), strings.Join(hosts, "\n"), strings.Join(listen, " "), trust)
		if err == nil {
			err = errors.New("the session in the machine ended")
		}
		outW.Close()
		inR.Close()
		ended <- err
	}()
	conn := &stdio{outR, inW}
	// finish ends the session and returns why it had ended before that, if so.
	finish := func() error {
		if trust != "" {
			d.Logf("closing: the machine takes out the certificate, which can take some seconds")
		}
		conn.Close()
		select {
		case err := <-ended:
			return err
		case <-time.After(closeTimeout):
			d.Logf("warning: the machine did not end the session in %s: its /etc/hosts may still name the services, and it may still trust the certificate for those with a key", closeTimeout)
			kill()
			return <-ended
		}
	}

	opening, opened := context.WithTimeout(ctx, openTimeout)
	defer opened()
	stop := context.AfterFunc(opening, func() { conn.Close() })
	c, chans, reqs, err := ssh.NewClientConn(conn, "machine", &ssh.ClientConfig{
		User: "root",
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		// The session runs over the machine's own console channel, so there is
		// nobody else it could be.
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec
	})
	if err != nil {
		serr := finish()
		switch {
		case ctx.Err() != nil:
			return nil
		case opening.Err() != nil:
			return fmt.Errorf("the machine did not open the door in %s: %w", openTimeout, serr)
		}
		return fmt.Errorf("open the door: %w", errors.Join(err, serr))
	}
	client := ssh.NewClient(c, chans, reqs)
	serving, end := context.WithCancel(ctx)
	defer end()
	var wg sync.WaitGroup
	slots := make(chan struct{}, maxConns)
	for i, s := range d.Services {
		l, lerr := client.Listen("tcp", listen[i])
		if lerr != nil {
			err = fmt.Errorf("%s: the machine cannot listen on %s (is another door for it open?): %w", s, listen[i], lerr)
			break
		}
		d.Logf("%s is open", s)
		// At once: connections nobody accepts would block the next Listen.
		dial := func(ctx context.Context) (net.Conn, error) { return d.dial(ctx, s.Target) }
		if key, ok := d.Keys[s.Name]; ok {
			web := d.serveKeyed(s, key, certs[strings.TrimSuffix(s.Name, ".")])
			defer web.stop()
			dial = web.connect
		}
		wg.Go(func() { d.serve(serving, l, s, slots, dial) })
	}
	stop()
	closed := false
	if err == nil {
		if d.Opened != nil {
			d.Opened()
		}
		gone := make(chan error, 1)
		go func() { gone <- client.Wait() }()
		select {
		case <-ctx.Done():
		case err = <-gone:
			if errors.Is(err, io.EOF) {
				err = nil // says nothing: serr does
			}
			closed = true
		}
	}
	end()
	client.Close()
	serr := finish()
	wg.Wait()
	if ctx.Err() != nil {
		d.Logf("closed")
		return nil
	}
	if closed {
		return fmt.Errorf("the door closed: %w", errors.Join(err, serr))
	}
	return errors.Join(err, serr)
}

// certificates makes one for each service with a key, by its name, and returns
// what the machine has to trust for them: nothing if there are none.
func (d *Door) certificates() (trust string, certs map[string]tls.Certificate, err error) {
	var names []string
	for _, s := range d.Services {
		if _, ok := d.Keys[s.Name]; ok {
			names = append(names, strings.TrimSuffix(s.Name, "."))
		}
	}
	if names == nil {
		return "", nil, nil
	}
	ca, err := newAuthority(names)
	if err != nil {
		return "", nil, err
	}
	certs = map[string]tls.Certificate{}
	for _, name := range names {
		if certs[name], err = ca.issue(name); err != nil {
			return "", nil, err
		}
	}
	return ca.pem, certs, nil
}

func (d *Door) dial(ctx context.Context, target string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	if d.Dial != nil {
		return d.Dial(ctx, "tcp", target)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", target)
}

// serve connects what the machine opens to s, until the session ends. slots
// holds one entry per connection of the door.
func (d *Door) serve(ctx context.Context, l net.Listener, s Service, slots chan struct{}, dial func(context.Context) (net.Conn, error)) {
	var wg sync.WaitGroup
	defer wg.Wait()
	full := false
	for {
		in, err := l.Accept()
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			continue // that connection failed; the session takes on more
		}
		select {
		case slots <- struct{}{}:
			full = false
		default:
			wg.Go(func() { discard(in) })
			if !full {
				d.Logf("%s: refused, %d connections are open already", s, maxConns)
			}
			full = true
			continue
		}
		wg.Go(func() {
			defer func() { <-slots }()
			defer discard(in)
			out, err := dial(ctx)
			if err != nil {
				d.Logf("%s: no connection: %v", s, err)
				return
			}
			defer out.Close()
			d.Logf("%s: connected", s)
			sent, got := pipe(ctx, in, out)
			d.Logf("%s: done, %d bytes sent, %d received", s, sent, got)
		})
	}
}

// discard closes c and drops what the machine still sends on it. A machine
// that never confirms the close would otherwise leave up to 2 MB here.
func discard(c net.Conn) {
	c.Close()
	_, _ = io.Copy(io.Discard, c)
}

// pipe copies both ways until both ends are done or ctx is.
func pipe(ctx context.Context, in, out net.Conn) (sent, got int64) {
	stop := context.AfterFunc(ctx, func() { in.Close(); out.Close() })
	defer stop()
	var wg sync.WaitGroup
	oneWay := func(dst, src net.Conn, n *int64) {
		var err error
		if *n, err = io.Copy(dst, src); err != nil {
			in.Close()
			out.Close()
			return
		}
		if w, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = w.CloseWrite()
		}
	}
	wg.Go(func() { oneWay(out, in, &sent) })
	wg.Go(func() { oneWay(in, out, &got) })
	wg.Wait()
	return sent, got
}

// stdio is a command's stdin and stdout as a connection.
type stdio struct {
	*os.File // its stdout
	w        *os.File
}

func (s *stdio) Write(p []byte) (int, error) { return s.w.Write(p) }

func (s *stdio) Close() error { return errors.Join(s.w.Close(), s.File.Close()) }

func (*stdio) LocalAddr() net.Addr  { return addr{} }
func (*stdio) RemoteAddr() net.Addr { return addr{} }

type addr struct{}

func (addr) Network() string { return "exec" }
func (addr) String() string  { return "machine" }

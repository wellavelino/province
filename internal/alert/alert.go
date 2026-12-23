// Package alert lets a monitoring system start a group fork: it serves one web
// address, and an alert that arrives there has the envs copied at once.
package alert

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wellavelino/province/internal/errs"
)

// The states of an Incident.
const (
	Copying = "copying" // the envs are being copied
	Running = "running" // the copies are there, and the command runs
	Done    = "done"
	Failed  = "failed"
)

const (
	// minToken is the shortest token accepted, in bytes.
	minToken = 20
	// maxBody is how much of an alert is read.
	maxBody = 1 << 20
	// retryAfter is how long alerts are ignored after a copy that failed: each
	// try pauses the envs.
	retryAfter = time.Minute
)

// Incident is what one alert set off.
type Incident struct {
	State      string    `json:"state"`
	ReceivedAt time.Time `json:"received_at"`
	// Fork is the result of the group fork, once it is made.
	Fork  any    `json:"fork,omitempty"`
	Error string `json:"error,omitempty"`

	failedAt time.Time // when the fork failed
}

// Server handles one incident at a time.
type Server struct {
	Token string
	Now   func() time.Time
	// Held says why no copies can be made now, such as that the last ones are
	// still there; "" if they can.
	Held func() (string, error)
	// Fork copies the envs.
	Fork func(ctx context.Context) (any, error)
	// Then runs once the copies are there; it may be nil.
	Then func(ctx context.Context, fork any) error
	Logf func(format string, args ...any)

	mu   sync.Mutex // guards last and jobs.Add
	last *Incident
	jobs sync.WaitGroup
}

// CheckAddress accepts <ip>:<port> on this computer, a private network or a
// tailnet. The token goes over the wire unencrypted, so no other address is.
func CheckAddress(addr string) error {
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		return errs.Refusedf("--listen %q is not <ip>:<port>", addr)
	}
	ip := ap.Addr().Unmap()
	if !ip.IsLoopback() && !ip.IsPrivate() && !netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
		return errs.Refusedf("--listen %s: name one address of this computer, on a private network or a tailnet; the token is sent unencrypted", addr)
	}
	return nil
}

// ReadToken reads the token callers must send from a file that only its owner
// can read.
func ReadToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", errs.Refusedf("--token-file: %v", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", errs.Refusedf("--token-file: %v", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return "", errs.Refusedf("--token-file %s can be read by others: run `chmod 600 %s`", path, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", errs.Refusedf("--token-file: %v", err)
	}
	token := strings.TrimSpace(string(b))
	if len(token) < minToken || strings.ContainsAny(token, " \t\r\n") {
		return "", errs.Refusedf("--token-file %s must hold one word of at least %d characters: `openssl rand -hex 32` makes one", path, minToken)
	}
	return token, nil
}

// Run serves on l until ctx is canceled, and then ends an incident under way:
// its fork and its command get a canceled context, and Run waits for them.
func (s *Server) Run(ctx context.Context, l net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /alert", func(w http.ResponseWriter, r *http.Request) { s.alert(ctx, w, r) })
	mux.HandleFunc("GET /alert", s.show)
	srv := &http.Server{
		Handler:           s.authorized(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          log.New(io.Discard, "", 0), // see start
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(l) }()
	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	cancel()
	_ = srv.Close()
	// Waits for a start under way; later ones see that ctx is canceled.
	s.update(func() {})
	s.jobs.Wait()
	return err
}

func (s *Server) authorized(next http.Handler) http.Handler {
	want := sha256.Sum256([]byte("Bearer " + s.Token))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			reply(w, http.StatusUnauthorized, map[string]string{"error": "send the token as Authorization: Bearer <token>"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// alert starts an incident, or says why not. Of the body it uses only the
// status that Alertmanager and Grafana send: whoever can write an alert's text
// must not reach the command or an AI agent it starts.
func (s *Server) alert(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		reply(w, http.StatusBadRequest, map[string]string{"error": "the alert could not be read, or is over 1 MiB"})
		return
	}
	var msg struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &msg) == nil && msg.Status == "resolved" {
		reply(w, http.StatusOK, map[string]string{"ignored": "the alert is resolved"})
		return
	}
	ignored, err := s.start(ctx)
	switch {
	case err != nil:
		reply(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	case ignored != "":
		reply(w, http.StatusOK, map[string]string{"ignored": ignored})
	default:
		reply(w, http.StatusAccepted, map[string]string{"state": Copying})
	}
}

// start begins an incident unless there is a reason to ignore the alert.
func (s *Server) start(ctx context.Context) (ignored string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return "province is stopping", nil
	}
	// Nothing is printed while the envs are being copied: if nobody reads
	// stderr any more, a write would end province with the envs paused.
	if s.last != nil && s.last.State == Copying {
		return "the envs are being copied", nil
	}
	defer func() {
		if ignored != "" {
			s.Logf("ignored an alert: %s", ignored)
		}
	}()
	if s.last != nil && s.last.State == Running {
		return "the command for the last alert still runs", nil
	}
	if s.last != nil && !s.last.failedAt.IsZero() && s.Now().Sub(s.last.failedAt) < retryAfter {
		return "copying the envs failed less than " + retryAfter.String() + " ago", nil
	}
	held, err := s.Held()
	if held != "" || err != nil {
		return held, err
	}
	s.Logf("an alert arrived: copying the envs")
	in := &Incident{State: Copying, ReceivedAt: s.Now().UTC()}
	s.last = in
	s.jobs.Go(func() { s.handle(ctx, in) })
	return "", nil
}

// handle prints before it changes the state: after that, the next alert may
// have the envs paused already.
func (s *Server) handle(ctx context.Context, in *Incident) {
	fork, err := s.Fork(ctx)
	if err != nil {
		if ctx.Err() != nil {
			s.Logf("stopped while the envs were being copied: %v", err)
		} else {
			s.Logf("copying the envs failed: %v", err)
		}
		s.update(func() { in.State, in.Error, in.failedAt = Failed, err.Error(), s.Now() })
		return
	}
	if s.Then == nil {
		s.update(func() { in.State, in.Fork = Done, fork })
		return
	}
	s.update(func() { in.State, in.Fork = Running, fork })
	if err := s.Then(ctx, fork); err != nil {
		if ctx.Err() != nil {
			s.Logf("stopped the command; the copies are kept")
		} else {
			s.Logf("the command failed: %v", err)
		}
		s.update(func() { in.State, in.Error = Failed, err.Error() })
		return
	}
	s.Logf("the command is done")
	s.update(func() { in.State = Done })
}

func (s *Server) update(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// show replies with the last incident, so that a program can wait until its
// state is copied before it restarts.
func (s *Server) show(w http.ResponseWriter, _ *http.Request) {
	var last *Incident
	s.update(func() {
		if s.last != nil {
			in := *s.last
			last = &in
		}
	})
	if last == nil {
		reply(w, http.StatusOK, map[string]string{"state": "waiting"})
		return
	}
	reply(w, http.StatusOK, last)
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

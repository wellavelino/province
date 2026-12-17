package incus

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wellavelino/province/internal/run/runtest"
)

func TestAPIInstanceACLandImageLifecycle(t *testing.T) {
	var mu sync.Mutex
	var reqs []string
	var lastPost InstancePost
	stateCalls := 0
	aclCreated := false

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.Method+" "+r.URL.RequestURI())
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/1.0":
			json.NewEncoder(w).Encode(map[string]any{
				"type": "sync", "status_code": 200,
				"metadata": map[string]any{
					"api_extensions": []string{ExtBridgeACLDevices},
					"environment":    map[string]any{"driver": "lxc | qemu", "firewall": "nftables", "server_version": "6.0.6"},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/1.0/network-acls":
			if aclCreated {
				w.WriteHeader(http.StatusConflict)
				json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": 409, "error": "The network ACL already exists"})
				return
			}
			aclCreated = true
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200})
		case r.Method == http.MethodPut && r.URL.Path == "/1.0/network-acls/province-demo":
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200})
		case r.Method == http.MethodDelete && r.URL.Path == "/1.0/network-acls/province-demo":
			if !aclCreated {
				w.WriteHeader(http.StatusNotFound)
				json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": 404, "error": "not found"})
				return
			}
			aclCreated = false
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200})
		case r.Method == http.MethodPost && r.URL.Path == "/1.0/instances":
			if err := json.NewDecoder(r.Body).Decode(&lastPost); err != nil {
				t.Errorf("decode post: %v", err)
			}
			json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/op-create"})
		case r.Method == http.MethodGet && r.URL.Path == "/1.0/operations/op-create/wait":
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": map[string]any{"status_code": 200}})
		case r.Method == http.MethodPut && r.URL.Path == "/1.0/instances/demo/state":
			json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/op-state"})
		case r.Method == http.MethodGet && r.URL.Path == "/1.0/operations/op-state/wait":
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": map[string]any{"status_code": 200}})
		case r.Method == http.MethodGet && r.URL.Path == "/1.0/instances/demo/state":
			mu.Lock()
			stateCalls++
			n := stateCalls
			mu.Unlock()
			procs := int64(-1)
			if n >= 2 {
				procs = 15
			}
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": map[string]any{"status": "Running", "processes": procs}})
		case r.Method == http.MethodDelete && r.URL.Path == "/1.0/instances/demo":
			json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/op-del"})
		case r.Method == http.MethodGet && r.URL.Path == "/1.0/operations/op-del/wait":
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": map[string]any{"status_code": 200}})
		case r.Method == http.MethodPost && r.URL.Path == "/1.0/images":
			json.NewEncoder(w).Encode(map[string]any{"type": "async", "status_code": 100, "operation": "/1.0/operations/op-pub"})
		case r.Method == http.MethodGet && r.URL.Path == "/1.0/operations/op-pub/wait":
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200, "metadata": map[string]any{"status_code": 200, "metadata": map[string]any{"fingerprint": "fp123"}}})
		case r.Method == http.MethodPost && r.URL.Path == "/1.0/images/aliases":
			json.NewEncoder(w).Encode(map[string]any{"type": "sync", "status_code": 200})
		case r.Method == http.MethodDelete && r.URL.Path == "/1.0/images/missing":
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": 404, "error": "Image not found"})
		default:
			w.WriteHeader(http.StatusNotFound)
			json.NewEncoder(w).Encode(map[string]any{"type": "error", "error_code": 404, "error": "unexpected " + r.Method + " " + r.URL.Path})
		}
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	runner := &runtest.Fake{T: t}
	runner.On([]string{"incus", "--project", "dev", "exec", "box:demo", "-T", "--", "true"}, runtest.Response{})
	api := &API{
		Remote:  "box",
		Project: "dev",
		BaseURL: srv.URL,
		HTTP:    srv.Client(),
		CLI:     &CLI{Runner: runner, Remote: "box", Project: "dev"},
	}
	ctx := context.Background()

	s, err := api.Server(ctx)
	if err != nil || !s.VMs() || s.Firewall != "nftables" {
		t.Fatalf("Server = %+v, %v", s, err)
	}

	acl, err := BuildIsolatedACL("demo", []string{"10.0.100.1"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := api.CreateACL(ctx, acl); err != nil {
		t.Fatalf("CreateACL: %v", err)
	}
	// Second CreateACL hits 409 and falls back to PUT cleanly.
	if err := api.CreateACL(ctx, acl); err != nil {
		t.Fatalf("CreateACL idempotent: %v", err)
	}

	if err := api.CreateInstance(ctx, InstanceSpec{
		Name: "demo", Image: "images:debian/13", Pool: "default", Network: "incusbr0",
		CPU: 2, RAM: 2048, Disk: 16, VM: true, Isolated: true,
	}); err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	if lastPost.Source.Server != "https://images.linuxcontainers.org" || lastPost.Source.Alias != "debian/13" || lastPost.Type != TypeVM {
		t.Fatalf("post = %+v", lastPost)
	}

	// First Ping sees processes=-1 and returns without spawning `incus exec`.
	if err := api.Ping(ctx, "demo"); err == nil || len(runner.Calls()) != 0 {
		t.Fatalf("first ping: err=%v, cli calls=%v", err, runner.Calls())
	}
	// Second Ping sees processes=15 and confirms once with `incus exec -- true`.
	if err := api.Ping(ctx, "demo"); err != nil || len(runner.Calls()) != 1 {
		t.Fatalf("second ping: err=%v, cli calls=%v", err, runner.Calls())
	}

	if err := api.Publish(ctx, "demo", "province/auto/web-0123456789ab", false); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if err := api.DeleteImage(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteImage missing = %v, want ErrNotFound", err)
	}
	if err := api.DeleteInstance(ctx, "demo"); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	if err := api.DeleteACL(ctx, "province-demo"); err != nil {
		t.Fatalf("DeleteACL: %v", err)
	}
	// Deleting an already-gone ACL is idempotent.
	if err := api.DeleteACL(ctx, "province-demo"); err != nil {
		t.Fatalf("DeleteACL second: %v", err)
	}
	// Every request carried project=dev.
	for _, r := range reqs {
		if !strings.Contains(r, "project=dev") {
			t.Errorf("request missing project=dev: %s", r)
		}
	}
}

func TestDialAPIUnixSocket(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "incus.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"type": "sync", "status_code": 200,
			"metadata": []map[string]any{{"name": "default"}},
		})
	})}
	go srv.Serve(ln)
	defer srv.Close()

	t.Setenv("INCUS_SOCKET", sock)
	api, err := DialAPI("local", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := api.HasStoragePool(context.Background(), "default")
	if err != nil || !ok {
		t.Fatalf("HasStoragePool over unix socket: %v, %v", ok, err)
	}
}

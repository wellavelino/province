package env

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wellavelino/province/internal/config"
	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/incus"
)

var ctx = context.Background()

func TestCreateInvalidNameTouchesNothing(t *testing.T) {
	r := newRig(t)
	for _, name := range []string{"Demo", "../x", "", "a_b"} {
		_, err := r.m.Create(ctx, CreateOpts{Name: name, Apply: true})
		if errs.KindOf(err) != errs.Refused {
			t.Errorf("%q: err = %v", name, err)
		}
	}
	if r.mutations() != 0 || r.apiCalls() != 0 {
		t.Fatalf("calls made: %v", r.j.Entries())
	}
	if _, err := os.Stat(r.m.Cfg.StateDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("state dir created for an invalid name")
	}
}

func TestCreateApplyWithoutAuthKeyRefused(t *testing.T) {
	r := newRig(t)
	r.m.Secrets.AuthKey = ""
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "TS_AUTHKEY") {
		t.Fatalf("err = %v", err)
	}
	if r.mutations() != 0 || r.apiCalls() != 0 {
		t.Fatalf("calls made: %v", r.j.Entries())
	}
}

func TestCreatePreflightFailuresStopBeforeTofu(t *testing.T) {
	cases := map[string]struct {
		mut  func(r *rig)
		want string
	}{
		"storage pool": {func(r *rig) { r.incus["box1"].Pools = nil }, "storage pool default"},
		"network":      {func(r *rig) { r.m.Cfg.Hosts[0].Network = "incusbr9"; r.incus["box1"].Networks = []string{"incusbr0"} }, "network incusbr9"},
		"api down":     {func(r *rig) { r.incus["box1"].Fail = func(string) error { return errors.New("connection refused") } }, "connection refused"},
		"key file":     {func(r *rig) { r.m.Cfg.SSHPublicKeys = []string{"/nonexistent/id.pub"} }, "ssh public key"},
		"private key":  {func(r *rig) { writeKeyFile(t, r, pubKey+"\n"+privKey) }, "line 2: this is a private key"},
	}
	for name, c := range cases {
		r := newRig(t)
		c.mut(r)
		_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
		if errs.KindOf(err) != errs.Preflight || errs.ExitCode(err) != 2 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v (kind %s)", name, err, errs.KindOf(err))
		}
		if r.mutations() != 0 {
			t.Errorf("%s: mutations after failed preflight: %v", name, r.j.Entries())
		}
	}
}

func TestCreatePlanOnly(t *testing.T) {
	r := newRig(t)
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo", CPU: 4})
	if err != nil {
		t.Fatal(err)
	}
	dir := r.dir("demo")
	if want := []string{"box1 HasStoragePool default", "tofu Init " + dir, "tofu Plan " + dir}; !slices.Equal(r.j.Entries(), want) {
		t.Fatalf("calls = %v", r.j.Entries())
	}
	if res.Status != StatusPlanned || res.Plan != "Plan: 1 to add" || !res.Changes {
		t.Fatalf("result = %+v", res)
	}
	for _, f := range []string{"main.tf.json", ".gitignore", MetadataFile} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	gi, _ := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if string(gi) != ".terraform/\n" {
		t.Errorf(".gitignore = %q", gi)
	}
	md := r.metadata(t, "demo")
	if md.Status != StatusPlanned || md.Host != "box1" || md.CPU != 4 || md.Instance != "" {
		t.Fatalf("metadata = %+v", md)
	}
	// The planned sizes carry over to a later --apply without flags.
	tf, _ := os.ReadFile(filepath.Join(dir, "main.tf.json"))
	if !strings.Contains(string(tf), `"limits.cpu": "4"`) {
		t.Fatal("main.tf.json lacks the requested cpu")
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	if md := r.metadata(t, "demo"); md.CPU != 4 {
		t.Fatalf("re-plan lost cpu: %+v", md)
	}
}

func TestCreateApplyOrderAndStatuses(t *testing.T) {
	r := newRig(t)
	dir := r.dir("demo")
	var atExec *Metadata
	r.incus["box1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "box1 Exec") {
			atExec, _ = readMetadata(dir)
		}
		return nil
	}
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"box1 HasStoragePool default", "tofu Init " + dir, "tofu Apply " + dir, "box1 Exec demo bash -s"}
	if got := r.j.Entries(); !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if atExec == nil || atExec.Status != StatusApplied || atExec.Instance != "demo" {
		t.Fatalf("metadata during bootstrap = %+v", atExec)
	}
	md := r.metadata(t, "demo")
	if md.Status != StatusBootstrapped || md.TailscaleIP != "100.64.0.7" || md.Instance != "demo" {
		t.Fatalf("metadata = %+v", md)
	}
	if res.SSH != "ssh dev@demo" || res.TailscaleIP != "100.64.0.7" || res.Status != StatusBootstrapped {
		t.Fatalf("result = %+v", res)
	}
}

func TestCreateAuthKeyOnlyInBootstrapStdin(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	stdins := r.incus["box1"].ExecStdins() // the bootstrap only: a fresh guest is not probed
	if len(stdins) != 1 || !strings.Contains(stdins[0], "TS_AUTHKEY="+authKey+"\n") {
		t.Fatalf("auth key not on bootstrap stdin")
	}
	for _, e := range r.j.Entries() {
		if strings.Contains(e, authKey) {
			t.Fatalf("auth key in a call's arguments: %s", e)
		}
	}
	err := filepath.Walk(r.m.Cfg.StateDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), authKey) {
			t.Errorf("secret written to %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.log.String(), authKey) {
		t.Fatal("auth key logged")
	}
}

// failedBootstrap seeds demo as a guest whose bootstrap failed.
func failedBootstrap(t *testing.T, r *rig) { createdAs(t, r, StatusBootstrapFailed) }

// createdAs seeds demo as a created guest recorded with status st.
func createdAs(t *testing.T, r *rig, st Status) {
	t.Helper()
	seed(t, r, Metadata{Name: "demo", Backend: "incus", Kind: KindLXC, Host: "box1", Instance: "demo", Status: st})
	r.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
}

// A guest this run's tofu apply made from a planned env was never
// bootstrapped, so it cannot have joined: no probe, the key is sent.
func TestCreateFreshGuestSkipsJoinedProbe(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	for _, c := range r.incus["box1"].Calls() {
		if strings.Contains(c, "tailscale ip -4") {
			t.Fatalf("probed a fresh guest: %v", r.incus["box1"].Calls())
		}
	}
	if stdins := r.incus["box1"].ExecStdins(); len(stdins) != 1 || !strings.Contains(stdins[0], "TS_AUTHKEY="+authKey+"\n") {
		t.Fatal("auth key not sent to a fresh guest")
	}
}

// A re-run on a guest that already joined the tailnet (its bootstrap
// failed after tailscale up, say in the Docker install) does not send the
// auth key again.
// It holds for a guest whose apply was recorded but whose bootstrap never
// ran (applied) as for one whose bootstrap failed.
func TestCreateRerunOnJoinedGuestSendsNoKey(t *testing.T) {
	for _, st := range []Status{StatusApplied, StatusBootstrapFailed} {
		r := newRig(t)
		createdAs(t, r, st)
		r.incus["box1"].ExecOuts = map[string]string{"sh -c tailscale ip -4 2>/dev/null || true": "100.64.0.7\n"}
		if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
		stdins := r.incus["box1"].ExecStdins()
		// The probe gets no stdin; the bootstrap gets an empty key.
		if len(stdins) != 1 || strings.Contains(stdins[0], authKey) || !strings.Contains(stdins[0], "\nTS_AUTHKEY=''\n") {
			t.Fatalf("%s: bootstrap stdin for a joined guest carries the auth key or no empty TS_AUTHKEY", st)
		}
		if !strings.Contains(r.log.String(), "already on the tailnet; not sending the auth key") {
			t.Fatalf("%s: log = %q", st, r.log.String())
		}
		if md := r.metadata(t, "demo"); md.Status != StatusBootstrapped || md.TailscaleIP != "100.64.0.7" {
			t.Fatalf("%s: metadata = %+v", st, md)
		}
	}
}

// A probe that fails (the guest could not run it) counts as not joined.
func TestCreateFailedProbeSendsKey(t *testing.T) {
	r := newRig(t)
	failedBootstrap(t, r)
	r.incus["box1"].Fail = func(call string) error {
		if call == "box1 Exec demo sh -c tailscale ip -4 2>/dev/null || true" {
			return errors.New("incus exec box1:demo: exit status 255")
		}
		return nil
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if stdins := r.incus["box1"].ExecStdins(); len(stdins) != 1 || !strings.Contains(stdins[0], "TS_AUTHKEY="+authKey+"\n") {
		t.Fatal("auth key not sent after a failed probe")
	}
}

func TestCreateBootstrapFailureKeepsStateAndRerunRecovers(t *testing.T) {
	r := newRig(t)
	r.incus["box1"].Fail = func(call string) error {
		if strings.HasPrefix(call, "box1 Exec") {
			return errors.New("apt-get: network unreachable")
		}
		return nil
	}
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
	if err == nil || errs.ExitCode(err) != 1 || !strings.Contains(err.Error(), "province env create demo --apply") {
		t.Fatalf("err = %v", err)
	}
	if md := r.metadata(t, "demo"); md.Status != StatusBootstrapFailed || md.Instance != "demo" {
		t.Fatalf("metadata = %+v", md)
	}

	// Re-run: apply again (no-op for tofu if nothing changed) and bootstrap again.
	r.incus["box1"].Fail = nil
	r.incus["box1"].List = []incus.Instance{{Name: "demo", Status: "running", Type: incus.TypeContainer, Env: "demo"}}
	before := len(r.j.Entries())
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	dir := r.dir("demo")
	want := []string{"box1 Instances", "box1 HasStoragePool default", "tofu Init " + dir, "tofu Apply " + dir, "box1 Exec demo sh -c tailscale ip -4 2>/dev/null || true", "box1 Exec demo bash -s"}
	if got := r.j.Entries()[before:]; !slices.Equal(got, want) {
		t.Fatalf("re-run calls = %v", got)
	}
	if md := r.metadata(t, "demo"); md.Status != StatusBootstrapped {
		t.Fatalf("metadata = %+v", md)
	}
}

func TestCreateMissingResultLineIsBootstrapFailure(t *testing.T) {
	r := newRig(t)
	r.incus["box1"].ExecOut = "done?\n"
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err == nil {
		t.Fatal("no error")
	}
	if md := r.metadata(t, "demo"); md.Status != StatusBootstrapFailed {
		t.Fatalf("metadata = %+v", md)
	}
}

func TestCreateExistingBootstrappedRefused(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	before := len(r.j.Entries())
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v", err)
	}
	if len(r.j.Entries()) != before {
		t.Fatalf("calls after refusal: %v", r.j.Entries()[before:])
	}
}

func TestCreateOtherHostForExistingEnvRefused(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo"}); err != nil {
		t.Fatal(err)
	}
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Host: "box2", Apply: true})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "box1") {
		t.Fatalf("err = %v", err)
	}
}

func TestCreatePayloadOptionsReachBootstrap(t *testing.T) {
	cases := map[string]struct {
		tun    string
		docker bool
	}{
		"plain":      {config.TunUserspace, false},
		"tun device": {config.TunDevice, false},
		"docker":     {config.TunUserspace, true},
		"both":       {config.TunDevice, true},
	}
	for name, c := range cases {
		r := newRig(t)
		r.m.Cfg.Tailscale.Tun = c.tun
		if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true, Docker: c.docker}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		stdin := r.incus["box1"].ExecStdins()[0]
		if !strings.Contains(stdin, "P_TUN="+c.tun+"\n") {
			t.Errorf("%s: payload tun wrong", name)
		}
		if !strings.Contains(stdin, "P_TS_SSH=1\n") {
			t.Errorf("%s: Tailscale SSH not on by default", name)
		}
	}
}

func TestCreateApplyFailureKeepsPlannedStatus(t *testing.T) {
	r := newRig(t)
	r.tofu.Fail = func(call string) error {
		if strings.HasPrefix(call, "Apply") {
			return errors.New("tofu apply: 403 Permission check failed")
		}
		return nil
	}
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
	if err == nil || errs.ExitCode(err) != 1 || !strings.Contains(err.Error(), "--apply") {
		t.Fatalf("err = %v", err)
	}
	if md := r.metadata(t, "demo"); md.Status != StatusPlanned {
		t.Fatalf("metadata = %+v", md)
	}
	for _, c := range r.incus["box1"].Calls() {
		if strings.Contains(c, "Exec") {
			t.Fatal("bootstrap ran after a failed apply")
		}
	}
}

func TestCreateUsesTheChosenHost(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Host: "box2"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.tofuHosts, []string{"box2"}) {
		t.Fatalf("tofu built for %v", r.tofuHosts)
	}
	if len(r.incus["box1"].Calls()) != 0 || len(r.incus["box2"].Calls()) == 0 {
		t.Fatalf("preflight asked the wrong host: box1 %v, box2 %v", r.incus["box1"].Calls(), r.incus["box2"].Calls())
	}
}

func TestCreateTailscaleSSHOffReachesPayload(t *testing.T) {
	r := newRig(t)
	off := false
	r.m.Cfg.Tailscale.SSH = &off
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if stdin := r.incus["box1"].ExecStdins()[0]; !strings.Contains(stdin, "P_TS_SSH=0\n") {
		t.Fatal("payload does not turn Tailscale SSH off")
	}
}

// privKey is a made-up private key file (not a real key).
const privKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW\n-----END OPENSSH PRIVATE KEY-----\n"

func writeKeyFile(t *testing.T, r *rig, body string) {
	t.Helper()
	if err := os.WriteFile(r.m.Cfg.SSHPublicKeys[0], []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCreateRejectsBadKeyLinesWithoutEchoingThem(t *testing.T) {
	for name, body := range map[string]string{
		"private key":  privKey,
		"bad base64":   "ssh-ed25519 b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ! dev\n",
		"unknown type": "ssh-dss b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAA dev\n",
	} {
		r := newRig(t)
		writeKeyFile(t, r, body)
		_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true})
		if errs.KindOf(err) != errs.Preflight || !strings.Contains(err.Error(), "line 1") {
			t.Errorf("%s: err = %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQ") {
			t.Errorf("%s: error echoes the key material: %v", name, err)
		}
		if r.mutations() != 0 {
			t.Errorf("%s: mutations after rejected key: %v", name, r.j.Entries())
		}
	}
}

func TestCreateReportsPhaseTimings(t *testing.T) {
	r := newRig(t)
	withRecipes(r)
	now := clock(r)
	advance := func(d time.Duration) { *now = now.Add(d) }
	r.tofu.OnCall = func(c string) {
		r.j.Add("tofu " + c)
		switch {
		case strings.HasPrefix(c, "Init"):
			advance(2 * time.Second)
		case strings.HasPrefix(c, "Plan"):
			advance(4 * time.Second)
		case strings.HasPrefix(c, "Apply"):
			advance(30 * time.Second)
		}
	}
	plan, err := r.m.Create(ctx, CreateOpts{Name: "demo", Recipe: "go", Expose: 3000, Yes: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]int64{"tofu_init": 2000, "tofu_plan": 4000, "total": 6000}; !maps.Equal(plan.Timings, want) {
		t.Fatalf("plan timings = %v, want %v", plan.Timings, want)
	}

	bashes := 0
	r.incus["box1"].ExecOuts = map[string]string{statusCmd: statusFunnelOK}
	r.incus["box1"].Fail = func(call string) error {
		switch call {
		case "box1 Exec demo bash -s":
			if bashes++; bashes == 1 {
				advance(90 * time.Second) // bootstrap
			} else {
				advance(7 * time.Second) // recipe
			}
		case "box1 Exec demo " + funnelCmd:
			advance(3 * time.Second)
		}
		return nil
	}
	res, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true, Yes: true})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"tofu_init": 2000, "tofu_apply": 30000, "prepare": 0, "bootstrap": 90000, "funnel": 3000, "recipe": 7000, "total": 132000}
	if !maps.Equal(res.Timings, want) {
		t.Fatalf("apply timings = %v, want %v", res.Timings, want)
	}
	if !strings.Contains(r.log.String(), "province: timings: tofu_init 2s, tofu_apply 30s, prepare 0s, bootstrap 1m30s, funnel 3s, recipe 7s, total 2m12s") {
		t.Fatalf("log = %s", r.log.String())
	}
}

// Create works in env o.Name's directory, whatever name the record in it
// carries: every write and tofu call goes there.
func TestCreateUsesTheNamedDirectory(t *testing.T) {
	r := newRig(t)
	dir := r.dir("demo")
	if err := mkdirAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := r.m.writeMetadata(dir, &Metadata{Name: "other", Backend: "incus", Host: "box1", Status: StatusPlanned}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); err != nil {
		t.Fatal(err)
	}
	for _, e := range r.j.Entries() {
		if strings.HasPrefix(e, "tofu ") && !strings.HasSuffix(e, " "+dir) {
			t.Errorf("tofu call outside %s: %s", dir, e)
		}
	}
	if _, err := os.Stat(r.dir("other")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created %s: %v", r.dir("other"), err)
	}
	if md := r.metadata(t, "demo"); md.Status != StatusBootstrapped {
		t.Fatalf("record in %s = %+v", dir, md)
	}
}

// TestCreateSendsTheHostsAuthKey: each host's auth_key_env picks the key
// its guests join with, whatever the tag is called.
func TestCreateSendsTheHostsAuthKey(t *testing.T) {
	const ciKey = "tskey-auth-ci-runner"
	r := newRig(t)
	r.m.Cfg.Hosts[1].AuthKeyEnv = "TS_AUTHKEY_CI_RUNNER_7"
	r.m.Cfg.Hosts[1].Tag = "tag:ci-runner-7"
	r.m.Secrets.AuthKeys = map[string]string{"TS_AUTHKEY_CI_RUNNER_7": ciKey}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Host: "box2", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo2", Host: "box1", Apply: true}); err != nil {
		t.Fatal(err)
	}
	box2, box1 := r.incus["box2"].ExecStdins(), r.incus["box1"].ExecStdins()
	if len(box2) != 1 || !strings.Contains(box2[0], "TS_AUTHKEY="+ciKey+"\n") || !strings.Contains(box2[0], "P_TAG=tag:ci-runner-7\n") || strings.Contains(box2[0], authKey) {
		t.Fatalf("box2 bootstrap did not get its own key and tag")
	}
	if len(box1) != 1 || !strings.Contains(box1[0], "TS_AUTHKEY="+authKey+"\n") || strings.Contains(box1[0], ciKey) {
		t.Fatalf("box1 bootstrap did not get the default key")
	}
}

func TestCreateApplyRefusalNamesTheHostsKeyVar(t *testing.T) {
	r := newRig(t)
	r.m.Cfg.Hosts[1].AuthKeyEnv = "TS_AUTHKEY_X" // not set; TS_AUTHKEY is
	_, err := r.m.Create(ctx, CreateOpts{Name: "demo", Host: "box2", Apply: true})
	if errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "TS_AUTHKEY_X is not set") || !strings.Contains(err.Error(), "box2") {
		t.Fatalf("err = %v", err)
	}
	if r.mutations() != 0 {
		t.Fatalf("calls made: %v", r.j.Entries())
	}
	if _, err := os.Stat(r.dir("demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused create left state: %v", err)
	}
	// A plan needs no key.
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Host: "box2"}); err != nil {
		t.Fatalf("plan: %v", err)
	}
}

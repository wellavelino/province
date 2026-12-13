package env

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wellavelino/province/internal/errs"
)

// busy asserts err is the busy refusal for env name: exit 2, errBusy.
func busy(t *testing.T, what string, err error, name string) {
	t.Helper()
	if !errors.Is(err, errBusy) || errs.ExitCode(err) != 2 || errs.KindOf(err) != errs.Refused || !strings.Contains(err.Error(), "env "+name+" is busy") {
		t.Fatalf("%s: err = %v (kind %s)", what, err, errs.KindOf(err))
	}
}

func TestLockedEnvRefusesDestroyProtectAndApply(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	seed(t, r, Metadata{Name: "planned", Host: "pve1", Node: "pve1", Status: StatusPlanned})
	unlock, err := r.m.lock("demo", false)
	if err != nil {
		t.Fatal(err)
	}
	unlockPlanned, err := r.m.lock("planned", false)
	if err != nil {
		t.Fatal(err)
	}

	_, err = r.m.Destroy(ctx, "demo")
	busy(t, "destroy", err, "demo")
	_, err = r.m.Protect("demo", true)
	busy(t, "protect", err, "demo")
	_, err = r.m.Expose(ctx, "demo", 8080)
	busy(t, "expose", err, "demo")
	_, err = r.m.Unexpose(ctx, "demo")
	busy(t, "unexpose", err, "demo")
	_, err = r.m.Provision(ctx, "demo", "base")
	busy(t, "provision", err, "demo")
	to, _ := r.m.Cfg.HostByName("pve2")
	if rr := r.m.Rehome(ctx, "demo", to, 200, ""); !rr.TofuOutOfSync || !strings.Contains(rr.Error, "env demo is busy") {
		t.Fatalf("rehome while busy: %+v", rr)
	}
	_, err = r.m.Create(ctx, CreateOpts{Name: "planned", Apply: true})
	busy(t, "create --apply", err, "planned")
	if r.mutations() != 0 || r.apiCalls() != 0 || len(r.tofuHosts) != 0 {
		t.Fatalf("a busy env was acted on: %v, %d api calls, tofu for %v", r.j.Entries(), r.apiCalls(), r.tofuHosts)
	}
	if md := r.metadata(t, "demo"); md.Protected || md.Status != StatusBootstrapped {
		t.Fatalf("record changed: %+v", md)
	}

	unlock()
	unlockPlanned()
	if _, err := r.m.Protect("demo", true); err != nil {
		t.Fatalf("after unlock: %v", err)
	}
	if !r.metadata(t, "demo").Protected {
		t.Fatal("protect did not apply after unlock")
	}
}

func TestPlanOfABusyEnvIsRefused(t *testing.T) {
	r := newRig(t)
	seed(t, r, Metadata{Name: "demo", Host: "pve1", Node: "pve1", Status: StatusPlanned})
	unlock, err := r.m.lock("demo", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	_, err = r.m.Create(ctx, CreateOpts{Name: "demo", Protect: true})
	busy(t, "plan", err, "demo")
	if r.metadata(t, "demo").Protected || len(r.tofuHosts) != 0 {
		t.Fatal("a plan of a busy env wrote its record or ran tofu")
	}
}

func TestGCSkipsBusyEnv(t *testing.T) {
	r := newRig(t)
	clock(r)
	expiredEnvs(t, r)
	unlock, err := r.m.lock("a", false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	res, err := r.m.GC(ctx, true)
	if err != nil {
		t.Fatalf("gc: %v", err)
	}
	got := map[string]GCEnv{}
	for _, e := range res.Envs {
		got[e.Name] = e
	}
	if a := got["a"]; a.Outcome != GCSkipped || a.Reason != "busy" {
		t.Fatalf("a = %+v", a)
	}
	if b := got["b"]; b.Outcome != GCDestroyed {
		t.Fatalf("b = %+v", b)
	}
	if res.Failed != 0 || !exists(r, "a") || exists(r, "b") {
		t.Fatalf("failed %d, a kept %v, b kept %v", res.Failed, exists(r, "a"), exists(r, "b"))
	}
	for _, e := range r.j.Entries() {
		if strings.Contains(e, r.dir("a")) || strings.Contains(e, " 105 ") {
			t.Fatalf("busy env a was acted on: %s", e)
		}
	}
}

func TestDestroyRemovesTheStateDirAndAWaiterFindsNoEnv(t *testing.T) {
	r := newRig(t)
	bootstrapped(t, r)
	if _, err := r.m.Destroy(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if exists(r, "demo") {
		entries, _ := os.ReadDir(r.dir("demo"))
		t.Fatalf("state dir kept: %v", entries)
	}
	// A command that waited on the lock finds the env gone.
	if _, err := r.m.Protect("demo", true); err == nil || !strings.Contains(err.Error(), "env demo not found") {
		t.Fatalf("protect after destroy: %v", err)
	}
	if exists(r, "demo") {
		t.Fatal("protect after destroy re-created the state dir")
	}
	// The lock files' dir is not an env.
	views, err := r.m.List(ctx)
	if err != nil || len(views) != 0 {
		t.Fatalf("list = %v, %v", views, err)
	}
}

func TestRefusedApplyOfANewEnvLeavesNoDir(t *testing.T) {
	r := newRig(t)
	if _, err := r.m.Create(ctx, CreateOpts{Name: "web", Host: "pve1", Kind: KindVM, Apply: true}); errs.KindOf(err) != errs.Refused {
		t.Fatalf("err = %v", err)
	}
	if exists(r, "web") {
		t.Fatal("refused --apply left a state dir")
	}
	r.clients["pve1"].Templates = nil
	if _, err := r.m.Create(ctx, CreateOpts{Name: "demo", Apply: true}); errs.KindOf(err) != errs.Preflight {
		t.Fatalf("err = %v", err)
	}
	if exists(r, "demo") {
		t.Fatal("failed preflight on --apply left a state dir")
	}
}

func TestEnvDestroyedUnderAHeldLockIsNotFound(t *testing.T) {
	r := newRig(t)
	seed(t, r, Metadata{Name: "demo", Host: "pve1", Status: StatusPlanned})
	unlock, err := r.m.lock("demo", false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(r.dir("demo")); err != nil {
		t.Fatal(err)
	}
	unlock()
	if _, err := r.m.lock("demo", false); err == nil || !strings.Contains(err.Error(), "env demo not found") {
		t.Fatalf("lock of a destroyed env: %v", err)
	}
	// Planned again: the same lock file, free.
	seed(t, r, Metadata{Name: "demo", Host: "pve1", Status: StatusPlanned})
	again, err := r.m.lock("demo", false)
	if err != nil {
		t.Fatalf("lock of the re-planned env: %v", err)
	}
	again()
}

func TestRecordlessDirGetsNoFileFromALockedCommand(t *testing.T) {
	r := newRig(t)
	if err := mkdirAll(r.dir("demo")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.m.Destroy(ctx, "demo"); err == nil || !strings.Contains(err.Error(), "env demo not found") {
		t.Fatalf("destroy: %v", err)
	}
	if _, err := r.m.Protect("demo", true); err == nil || !strings.Contains(err.Error(), "env demo not found") {
		t.Fatalf("protect: %v", err)
	}
	if entries, _ := os.ReadDir(r.dir("demo")); len(entries) != 0 {
		t.Fatalf("files written into the dir: %v", entries)
	}
}

func TestLockOfUnknownEnvCreatesNothing(t *testing.T) {
	r := newRig(t)
	_, err := r.m.lock("nope", false)
	if err == nil || !strings.Contains(err.Error(), "env nope not found") {
		t.Fatalf("err = %v", err)
	}
	if exists(r, "nope") {
		t.Fatal("lock created a state dir")
	}
	if _, err := os.Stat(filepath.Join(r.m.Cfg.StateDir, locksDir, "nope.lock")); err == nil {
		t.Fatal("lock created a lock file for an unknown env")
	}
	if _, err := r.m.lock("../x", false); errs.KindOf(err) != errs.Refused {
		t.Fatalf("bad name: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.m.Cfg.StateDir, "..", "x")); err == nil {
		t.Fatal("bad name created a path")
	}
}

func TestLockFailureIsPreflight(t *testing.T) {
	r := newRig(t)
	seed(t, r, Metadata{Name: "demo", Host: "pve1", Status: StatusPlanned})
	// .locks is a file, so no lock can be taken: exit 2, nothing changed.
	if err := os.WriteFile(filepath.Join(r.m.Cfg.StateDir, locksDir), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, cerr := r.m.Create(ctx, CreateOpts{Name: "demo"})
	_, derr := r.m.Destroy(ctx, "demo")
	_, perr := r.m.Protect("demo", true)
	for what, err := range map[string]error{"create": cerr, "destroy": derr, "protect": perr} {
		if errs.KindOf(err) != errs.Preflight || errs.ExitCode(err) != 2 || !strings.Contains(err.Error(), "lock env demo") {
			t.Errorf("%s: err = %v (kind %s)", what, err, errs.KindOf(err))
		}
	}
	if r.mutations() != 0 || len(r.tofuHosts) != 0 {
		t.Fatalf("acted without a lock: %v", r.j.Entries())
	}
}

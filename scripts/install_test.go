package scripts

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

var installTargets = []string{"linux_amd64", "linux_arm64"}

// fakeRelease writes, under dir, the files one release serves: an archive per
// target holding a `province` that prints version, and checksums.txt.
func fakeRelease(t *testing.T, dir, version string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	var sums strings.Builder
	for _, target := range installTargets {
		name := "province_" + target + ".tar.gz"
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		bin := "#!/bin/sh\necho \"province version " + version + "\"\n"
		for _, f := range []struct{ name, body string }{{"LICENSE", "license\n"}, {"province", bin}} {
			if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(f.body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&sums, "%x  %s\n", sha256.Sum256(buf.Bytes()), name)
	}
	if err := os.WriteFile(filepath.Join(dir, "checksums.txt"), []byte(sums.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fakeReleases lays out a releases root as GitHub serves it: latest/download
// (v9.9.9) and download/v1.2.3.
func fakeReleases(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	fakeRelease(t, filepath.Join(root, "latest", "download"), "v9.9.9")
	fakeRelease(t, filepath.Join(root, "download", "v1.2.3"), "v1.2.3")
	return root
}

// runInstall runs install.sh with sh, PROVINCE_BASE_URL at root, extra
// environment and, when fakeBin is not empty, fakeBin first on PATH.
func runInstall(t *testing.T, root, fakeBin string, env ...string) (string, error) {
	t.Helper()
	path := os.Getenv("PATH")
	if fakeBin != "" {
		path = fakeBin + string(os.PathListSeparator) + path
	}
	cmd := exec.Command("sh", filepath.Join("..", "install.sh"))
	cmd.Env = append([]string{
		"PATH=" + path,
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"PROVINCE_BASE_URL=file://" + root,
	}, env...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// fakeUname writes a uname that reports system and machine, so the tests
// do not depend on the host running them (install.sh refuses macOS).
func fakeUname(t *testing.T, system, machine string) string {
	t.Helper()
	fakeBin := t.TempDir()
	uname := "#!/bin/sh\ncase \"$1\" in -s) echo " + system + " ;; -m) echo " + machine + " ;; *) exit 1 ;; esac\n"
	if err := os.WriteFile(filepath.Join(fakeBin, "uname"), []byte(uname), 0o755); err != nil {
		t.Fatal(err)
	}
	return fakeBin
}

func TestInstallLatest(t *testing.T) {
	root := fakeReleases(t)
	linux := fakeUname(t, "Linux", "x86_64")
	dir := filepath.Join(t.TempDir(), "bin")
	out, err := runInstall(t, root, linux, "PROVINCE_INSTALL_DIR="+dir)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "province version v9.9.9") {
		t.Errorf("output does not show the installed version:\n%s", out)
	}
	if !strings.Contains(out, "not on your PATH") {
		t.Errorf("no PATH hint for a dir not on PATH:\n%s", out)
	}
	got, err := exec.Command(filepath.Join(dir, "province")).Output()
	if err != nil || strings.TrimSpace(string(got)) != "province version v9.9.9" {
		t.Errorf("installed binary: %q, %v", got, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("install dir holds %d entries, want only province", len(entries))
	}
}

func TestInstallVersion(t *testing.T) {
	root := fakeReleases(t)
	linux := fakeUname(t, "Linux", "x86_64")
	dir := t.TempDir()
	out, err := runInstall(t, root, linux, "PROVINCE_INSTALL_DIR="+dir, "PROVINCE_VERSION=v1.2.3")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, "province version v1.2.3") {
		t.Errorf("PROVINCE_VERSION=v1.2.3 did not install v1.2.3:\n%s", out)
	}
	for _, bad := range []string{"1.2.3", "v1.2.3/../x", "latest"} {
		out, err := runInstall(t, root, linux, "PROVINCE_INSTALL_DIR="+t.TempDir(), "PROVINCE_VERSION="+bad)
		if err == nil {
			t.Errorf("PROVINCE_VERSION=%q accepted:\n%s", bad, out)
		}
	}
}

func TestInstallChecksumMismatch(t *testing.T) {
	root := fakeReleases(t)
	linux := fakeUname(t, "Linux", "x86_64")
	dl := filepath.Join(root, "latest", "download")
	for _, target := range installTargets {
		f, err := os.OpenFile(filepath.Join(dl, "province_"+target+".tar.gz"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("tampered"); err != nil {
			t.Fatal(err)
		}
		f.Close()
	}
	dir := t.TempDir()
	out, err := runInstall(t, root, linux, "PROVINCE_INSTALL_DIR="+dir)
	if err == nil {
		t.Fatalf("a tampered archive installed:\n%s", out)
	}
	if !strings.Contains(out, "checksum") {
		t.Errorf("error does not name the checksum:\n%s", out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("install dir holds %d entries after a mismatch, want none", len(entries))
	}
}

func TestInstallUnknownArch(t *testing.T) {
	root := fakeReleases(t)
	fakeBin := fakeUname(t, "Linux", "riscv64")
	dir := t.TempDir()
	out, err := runInstall(t, root, fakeBin, "PROVINCE_INSTALL_DIR="+dir)
	if err == nil {
		t.Fatalf("riscv64 accepted:\n%s", out)
	}
	if !strings.Contains(out, "riscv64") {
		t.Errorf("error does not name the architecture:\n%s", out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("install dir holds %d entries, want none", len(entries))
	}
}

// macOS has no release build yet: the installer says so and installs nothing.
func TestInstallRefusesMacOS(t *testing.T) {
	root := fakeReleases(t)
	fakeBin := fakeUname(t, "Darwin", "arm64")
	dir := t.TempDir()
	out, err := runInstall(t, root, fakeBin, "PROVINCE_INSTALL_DIR="+dir)
	if err == nil {
		t.Fatalf("macOS accepted:\n%s", out)
	}
	if !strings.Contains(out, "macOS is still under development") {
		t.Errorf("error does not say macOS is under development:\n%s", out)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("install dir holds %d entries, want none", len(entries))
	}
}

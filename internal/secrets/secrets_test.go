package secrets

import (
	"bytes"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestFromEnvTailscale(t *testing.T) {
	s := FromEnv(env(map[string]string{EnvAuthKey: "tskey-auth-x"}))
	if s.AuthKey != "tskey-auth-x" || s.APIKey != "" || s.Tailnet != "-" {
		t.Fatalf("secrets = %+v", s)
	}
}

func TestScrub(t *testing.T) {
	r := FromEnvValues(env(map[string]string{EnvAuthKey: "tskey-auth-abc", EnvAPIKey: "tskey-api-def"}))
	in := "key=tskey-auth-abc api=tskey-api-def"
	got := r.Scrub(in)
	want := "key=[redacted] api=[redacted]"
	if got != want {
		t.Fatalf("Scrub = %q\nwant    %q", got, want)
	}
}

func TestScrubIgnoresUnsetSecrets(t *testing.T) {
	// TS_API_KEY is optional; an empty value must not match everywhere.
	r := FromEnvValues(env(map[string]string{EnvAuthKey: "tskey-auth-abc"}))
	if got := r.Scrub("plain text"); got != "plain text" {
		t.Fatalf("Scrub = %q", got)
	}
	if got := NewRedactor("", "  ").Scrub("abc"); got != "abc" {
		t.Fatalf("Scrub = %q", got)
	}
}

func TestWriterScrubsValuesSplitAcrossWrites(t *testing.T) {
	var out bytes.Buffer
	w := NewRedactor("tskey-auth-abc").Writer(&out)
	for _, chunk := range []string{"line one tskey-", "auth-abc end\nsecond tskey-au", "th-abc"} {
		if _, err := w.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(out.String(), "second") {
		t.Fatalf("partial line written before Flush: %q", out.String())
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if want := "line one [redacted] end\nsecond [redacted]"; out.String() != want {
		t.Fatalf("out = %q, want %q", out.String(), want)
	}
}

func TestAuthKeyFor(t *testing.T) {
	s := Secrets{AuthKey: "k0", AuthKeys: map[string]string{"TS_AUTHKEY_A": "ka"}}
	if s.AuthKeyFor(EnvAuthKey) != "k0" || s.AuthKeyFor("TS_AUTHKEY_A") != "ka" || s.AuthKeyFor("TS_AUTHKEY_B") != "" {
		t.Fatalf("AuthKeyFor: %q %q %q", s.AuthKeyFor(EnvAuthKey), s.AuthKeyFor("TS_AUTHKEY_A"), s.AuthKeyFor("TS_AUTHKEY_B"))
	}
}

func TestIsName(t *testing.T) {
	for _, n := range []string{EnvAuthKey, EnvAPIKey, "TS_AUTHKEY_AGENT", "TS_AUTHKEY_CI_RUNNER_7"} {
		if !IsName(n) {
			t.Errorf("IsName(%s) = false", n)
		}
	}
	for _, n := range []string{"PATH", "TS_TAILNET", "TS_AUTHKEYX", "HOME", "PROXMOX_VE_API_TOKEN"} {
		if IsName(n) {
			t.Errorf("IsName(%s) = true", n)
		}
	}
}

package secrets

import (
	"io"
	"strings"
	"testing"
)

// A line without an end must not fill the memory, nor leak a secret that is
// split between its parts.
func TestWriterLongLine(t *testing.T) {
	const secret = "tskey-auth-secret"
	var out strings.Builder
	w := NewRedactor(secret, "short").Writer(&out)
	want := 0
	for i := 0; i < 40*maxLine; i += 1000 {
		part := strings.Repeat("x", 1000-len(secret)) + secret
		want++
		for _, p := range []string{part[:990], part[990:]} {
			if _, err := io.WriteString(w, p); err != nil {
				t.Fatal(err)
			}
			if len(w.buf) > maxLine+1000 {
				t.Fatalf("it holds %d bytes", len(w.buf))
			}
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(out.String(), Mask); got != want || strings.Contains(out.String(), "tskey") {
		t.Errorf("%d masks, want %d", got, want)
	}
}

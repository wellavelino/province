package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wellavelino/province/internal/errs"
	"github.com/wellavelino/province/internal/run"
)

// errorDoc is a failure under --json. Error is province's own message;
// GuestOutput is text a guest produced (stderr of a command run inside the
// env, a value it reported), kept apart because it is data.
type errorDoc struct {
	Error       string    `json:"error"`
	Code        errs.Kind `json:"code"`
	GuestOutput string    `json:"guest_output,omitempty"`
}

// reported is a failure whose details the command already printed as its
// result: --json prints no second document for it, and the text mode one
// line on stderr.
type reported struct{ error }

func (r reported) Unwrap() error { return r.error }

// writeError reports err, scrubbed: as the single JSON document on stdout
// with --json, else as a line on stderr, followed by any guest output,
// labelled and indented (see writeGuestOutput).
func (a *app) writeError(err error) {
	msg := a.red.Scrub(err.Error())
	guest := a.red.Scrub(errs.GuestOutput(err))
	if a.json {
		if errors.As(err, new(reported)) {
			return
		}
		b, _ := json.Marshal(errorDoc{Error: msg, Code: errs.KindOf(err), GuestOutput: guest})
		_ = a.print(string(b) + "\n")
		return
	}
	fmt.Fprintf(a.stderr, "province: %s\n", escapeControl(msg))
	a.writeGuestOutput(a.stderr, escapeControl(guest), !errs.IsGuestGone(err))
}

// writeGuestOutput writes guest, text a guest produced, labelled and
// indented, if any; the caller escapes it (emit does for a result). With
// hint (a failure the operator will re-run while the guest still exists), if the guest's output was
// cut and was not streamed (no --verbose), a line on stderr, never on
// stdout, says a re-run with --verbose shows all of it.
func (a *app) writeGuestOutput(w io.Writer, guest string, hint bool) {
	if guest == "" {
		return
	}
	fmt.Fprintf(w, "guest output:\n  %s\n", strings.ReplaceAll(guest, "\n", "\n  "))
	if hint && !a.verbose && run.TailCut(guest) {
		fmt.Fprintln(a.stderr, "province: re-run with --verbose to see the guest's full output")
	}
}

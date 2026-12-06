package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/wellavelino/province/internal/errs"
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
// labelled and indented, and without --verbose a hint that a re-run with
// it shows the guest's full output (only its tail is kept).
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
	if guest != "" {
		fmt.Fprintf(a.stderr, "guest output:\n  %s\n", strings.ReplaceAll(escapeControl(guest), "\n", "\n  "))
		if !a.verbose {
			fmt.Fprintln(a.stderr, "province: re-run with --verbose to see the guest's full output")
		}
	}
}

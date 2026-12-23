package secrets

import (
	"bytes"
	"io"
	"sort"
	"strings"
	"sync"
)

// Mask replaces every secret value.
const Mask = "[redacted]"

// Redactor scrubs secret values from text. It is safe for concurrent use.
type Redactor struct {
	mu     sync.RWMutex
	values []string // longest first, so a value never leaves a fragment of a longer one
}

// NewRedactor scrubs the given values. Empty values are ignored.
func NewRedactor(values ...string) *Redactor {
	r := &Redactor{}
	r.Add(values...)
	return r
}

// Add registers more secret values. Empty values are ignored.
func (r *Redactor) Add(values ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			r.values = append(r.values, v)
		}
	}
	sort.Slice(r.values, func(i, j int) bool { return len(r.values[i]) > len(r.values[j]) })
}

// FromEnvValues builds a Redactor over every secret variable's raw value,
// valid or not.
func FromEnvValues(getenv func(string) string) *Redactor {
	var vals []string
	for _, n := range Names {
		vals = append(vals, getenv(n))
	}
	return NewRedactor(vals...)
}

// Scrub returns s with every secret replaced by Mask.
func (r *Redactor) Scrub(s string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, v := range r.values {
		s = strings.ReplaceAll(s, v, Mask)
	}
	return s
}

// longest is the length of the longest secret.
func (r *Redactor) longest() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(r.values) == 0 {
		return 0
	}
	return len(r.values[0])
}

// Writer returns a writer that scrubs each line before passing it to w.
// Secrets never contain newlines, so line buffering catches values split
// across writes; a line of more than maxLine bytes comes in parts. Call Flush
// to emit a trailing partial line.
func (r *Redactor) Writer(w io.Writer) *Writer {
	return &Writer{r: r, w: w}
}

// maxLine is how much of a line a Writer holds.
const maxLine = 64 << 10

// Writer is a line-buffered scrubbing writer, safe for concurrent use.
type Writer struct {
	mu  sync.Mutex
	r   *Redactor
	w   io.Writer
	buf []byte
}

func (w *Writer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	i := bytes.LastIndexByte(w.buf, '\n')
	if i < 0 && len(w.buf) > maxLine {
		// The end may be the start of a secret, so it stays.
		s := w.r.Scrub(string(w.buf))
		keep := min(w.r.longest(), len(s))
		w.buf = append(w.buf[:0], s[len(s)-keep:]...)
		if _, err := io.WriteString(w.w, s[:len(s)-keep]); err != nil {
			return 0, err
		}
		return len(p), nil
	}
	if i < 0 {
		return len(p), nil
	}
	out := w.r.Scrub(string(w.buf[:i+1]))
	w.buf = append(w.buf[:0], w.buf[i+1:]...)
	if _, err := io.WriteString(w.w, out); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush writes any buffered partial line.
func (w *Writer) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) == 0 {
		return nil
	}
	out := w.r.Scrub(string(w.buf))
	w.buf = w.buf[:0]
	_, err := io.WriteString(w.w, out)
	return err
}

package cli

import (
	"bytes"
	"io"
	"strings"
	"sync"
)

// stepPrefixes start the one-line step messages the bootstrap and recipe
// scripts print on stderr (internal/bootstrap).
var stepPrefixes = []string{"province-bootstrap: ", "province-recipe: "}

// maxStepLine caps the partial line stepLines holds; a longer line is
// dropped.
const maxStepLine = 4 << 10

// stepLines is the guests' stderr without --verbose: it writes to w only
// the complete lines that start with a step prefix, with control
// characters escaped (the guest wrote them). It never fails a write, so
// the command's own stderr capture always sees everything.
type stepLines struct {
	w io.Writer

	mu   sync.Mutex
	buf  []byte
	skip bool // inside a line longer than maxStepLine
}

func (s *stepLines) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rest := p
	for len(rest) > 0 {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			s.hold(rest)
			break
		}
		s.hold(rest[:i])
		if !s.skip {
			// A line redrawn with carriage returns counts from the last one.
			line := strings.TrimRight(string(s.buf), "\r")
			line = line[strings.LastIndexByte(line, '\r')+1:]
			for _, pre := range stepPrefixes {
				if strings.HasPrefix(line, pre) {
					io.WriteString(s.w, escapeControl(line)+"\n")
					break
				}
			}
		}
		s.buf, s.skip = s.buf[:0], false
		rest = rest[i+1:]
	}
	return len(p), nil
}

// hold appends b to the partial line, or drops the line once it is too long.
func (s *stepLines) hold(b []byte) {
	if s.skip {
		return
	}
	if len(s.buf)+len(b) > maxStepLine {
		s.buf, s.skip = s.buf[:0], true
		return
	}
	s.buf = append(s.buf, b...)
}

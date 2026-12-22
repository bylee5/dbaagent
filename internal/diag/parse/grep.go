package parse

import (
	"io"
	"strings"
)

// GrepLine is one output line of Grep.
type GrepLine struct {
	Line  int    `json:"line"`  // 1-based line number; 0 for a separator between groups
	Text  string `json:"text"`  // the line, or "--" for a separator
	Match bool   `json:"match"` // false for a context line
}

// MaxGrepContext is the largest number of context lines Grep shows.
const MaxGrepContext = 20

// Grep finds a fixed string, ignoring case, and shows context lines around each match like
// "grep -i -C<context>" (RainGauge search_sample ran grep with the user's pattern in a shell;
// this is a plain substring search). It stops after limit output lines and reports whether it
// stopped early.
func Grep(r io.Reader, pattern string, context, limit int) ([]GrepLine, bool, error) {
	if context < 0 {
		context = 0
	}
	if context > MaxGrepContext {
		context = MaxGrepContext
	}
	if pattern == "" || limit <= 0 {
		return nil, false, nil
	}
	needle := strings.ToLower(pattern)
	var out []GrepLine
	var before []GrepLine // ring of the last context lines
	after := 0            // context lines still to print after a match
	last := 0             // last line number printed
	n := 0
	full := false
	emit := func(l GrepLine) bool {
		if len(out) >= limit {
			full = true
			return false
		}
		out = append(out, l)
		last = l.Line
		return true
	}
	lr := newLineReader(r)
	for !full {
		s, err := lr.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, false, err
		}
		n++
		cur := GrepLine{Line: n, Text: s}
		if strings.Contains(strings.ToLower(s), needle) {
			cur.Match = true
			first := n
			if len(before) > 0 {
				first = before[0].Line
			}
			if last > 0 && first > last+1 {
				l := last
				if !emit(GrepLine{Text: "--"}) {
					break
				}
				last = l // a separator has no line number
			}
			for _, b := range before {
				if !emit(b) {
					break
				}
			}
			before = before[:0]
			if !full {
				emit(cur)
			}
			after = context
			continue
		}
		if after > 0 {
			emit(cur)
			after--
			continue
		}
		if context > 0 {
			if len(before) == context {
				before = append(before[:0], before[1:]...)
			}
			before = append(before, cur)
		}
	}
	if n := len(out); n > 0 && out[n-1].Line == 0 {
		out = out[:n-1] // a separator with no group after it
	}
	return out, full, nil
}

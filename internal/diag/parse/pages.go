// Package parse reads diag capture files (docs/diag.md 7.4): the pt-stalk layout RainGauge used
// for MySQL and OS files, and the TS + Extended JSON layout for MongoDB. It never runs a shell
// command; every function takes an io.Reader.
package parse

import (
	"bufio"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// MaxLine is the longest line the parsers accept. A MongoDB currentOp page is a single line.
const MaxLine = 64 << 20

// ErrLineTooLong is returned for a line longer than MaxLine.
var ErrLineTooLong = errors.New("diag: line too long")

type lineReader struct{ r *bufio.Reader }

func newLineReader(r io.Reader) *lineReader { return &lineReader{bufio.NewReaderSize(r, 64<<10)} }

// next returns the next line without its line ending, or io.EOF.
func (l *lineReader) next() (string, error) {
	var buf []byte
	for {
		frag, err := l.r.ReadSlice('\n')
		if len(buf)+len(frag) > MaxLine+2 {
			return "", ErrLineTooLong
		}
		buf = append(buf, frag...)
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil && (err != io.EOF || len(buf) == 0) {
			return "", err
		}
		s := strings.TrimSuffix(string(buf), "\n")
		s = strings.TrimSuffix(s, "\r")
		if len(s) > MaxLine {
			return "", ErrLineTooLong
		}
		return s, nil
	}
}

// eachLine calls fn for every line of r.
func eachLine(r io.Reader, fn func(string)) error {
	lr := newLineReader(r)
	for {
		s, err := lr.next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		fn(s)
	}
}

// Page is one sample of a file collected every second: the lines after a TS line.
type Page struct {
	TS    time.Time // zero for lines before the first TS line, or a file without TS lines
	Lines []string
}

var tsRe = regexp.MustCompile(`^\s*TS\s+(\d+)(?:\.(\d+))?`)

// ParseTS reads a pt-stalk page boundary, "TS 1797894239.013615874 2026-12-21 23:03:59".
func ParseTS(line string) (time.Time, bool) {
	m := tsRe.FindStringSubmatch(line)
	if m == nil {
		return time.Time{}, false
	}
	sec, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || sec > 1<<40 {
		return time.Time{}, false
	}
	frac := m[2]
	if len(frac) > 9 {
		frac = frac[:9]
	}
	frac += strings.Repeat("0", 9-len(frac))
	ns, _ := strconv.ParseInt(frac, 10, 64)
	return time.Unix(sec, ns).UTC(), true
}

// SplitPages splits a file at its TS lines (RainGauge get_file_pages, which dropped the last
// page; this keeps it). Lines before the first TS line form a page with a zero TS when any of
// them is not blank. A file without TS lines is one page; an empty file has none.
func SplitPages(r io.Reader) ([]Page, error) {
	var pages []Page
	cur := &Page{}
	started := false
	err := eachLine(r, func(s string) {
		if ts, ok := ParseTS(s); ok {
			if started || !blank(cur.Lines) {
				pages = append(pages, *cur)
			}
			cur = &Page{TS: ts}
			started = true
			return
		}
		cur.Lines = append(cur.Lines, s)
	})
	if err != nil {
		return nil, err
	}
	if started || !blank(cur.Lines) {
		pages = append(pages, *cur)
	}
	return pages, nil
}

func blank(lines []string) bool {
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			return false
		}
	}
	return true
}

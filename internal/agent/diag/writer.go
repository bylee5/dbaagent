// Package diag is the agent side of diagnostic capture (docs/diag.md 5): the trigger loop, the
// collectors and the bundle. Files keep the pt-stalk names and layout RainGauge used, so
// internal/diag/parse reads both.
package diag

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Writer appends capture files in a work directory: <prefix>-<kind>. It is safe for
// concurrent use and stops writing once the capture is over its size limit.
type Writer struct {
	dir    string
	prefix string
	max    int64
	loc    *time.Location

	mu   sync.Mutex
	size int64
	full bool
	errs []string
}

func newWriter(dir, prefix string, max int64, loc *time.Location) *Writer {
	return &Writer{dir: dir, prefix: prefix, max: max, loc: loc}
}

// TSLine is a pt-stalk page boundary: "TS 1797894239.013615874 2026-12-21 23:03:59".
func TSLine(t time.Time, loc *time.Location) string {
	return fmt.Sprintf("TS %d.%09d %s", t.Unix(), t.Nanosecond(), t.In(loc).Format("2006-01-02 15:04:05"))
}

// Append adds b to a file.
func (w *Writer) Append(kind string, b []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.full || len(b) == 0 {
		return
	}
	if w.size+int64(len(b)) > w.max {
		w.full = true
		return
	}
	f, err := os.OpenFile(filepath.Join(w.dir, w.prefix+"-"+kind), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		w.errs = append(w.errs, fmt.Sprintf("%s: %v", kind, err))
		return
	}
	n, err := f.Write(b)
	w.size += int64(n)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		w.errs = append(w.errs, fmt.Sprintf("%s: %v", kind, err))
	}
}

// Page adds a TS line and b to a file collected every second.
func (w *Writer) Page(kind string, at time.Time, b []byte) {
	var buf bytes.Buffer
	buf.WriteString(TSLine(at, w.loc))
	buf.WriteByte('\n')
	buf.Write(b)
	if len(b) > 0 && b[len(b)-1] != '\n' {
		buf.WriteByte('\n')
	}
	w.Append(kind, buf.Bytes())
}

// Fail records a collection error: kept for the report and written to the output file, as
// pt-stalk did. The same message is recorded once.
func (w *Writer) Fail(kind string, err error) {
	msg := fmt.Sprintf("%s: %v", kind, err)
	w.mu.Lock()
	for _, e := range w.errs {
		if e == msg {
			w.mu.Unlock()
			return
		}
	}
	w.errs = append(w.errs, msg)
	w.mu.Unlock()
	w.Append("output", []byte(time.Now().In(w.loc).Format("2006_01_02_15_04_05")+" "+msg+"\n"))
}

// Full reports whether the size limit stopped the writing.
func (w *Writer) Full() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.full
}

// Size is the bytes written so far.
func (w *Writer) Size() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.size
}

// Errors are the recorded collection errors.
func (w *Writer) Errors() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.errs...)
}

// Vertical formats rows like mysql \G: names right-aligned to the longest. nil is NULL.
func Vertical(cols []string, rows [][]*string) []byte {
	width := 0
	for _, c := range cols {
		if len(c) > width {
			width = len(c)
		}
	}
	var b bytes.Buffer
	for i, r := range rows {
		fmt.Fprintf(&b, "*************************** %d. row ***************************\n", i+1)
		for j, c := range cols {
			v := "NULL"
			if j < len(r) && r[j] != nil {
				v = *r[j]
			}
			fmt.Fprintf(&b, "%*s: %s\n", width, c, v)
		}
	}
	return b.Bytes()
}

// Tabbed formats rows like mysql batch output: a header and tab-separated rows.
func Tabbed(cols []string, rows [][]*string) []byte {
	var b bytes.Buffer
	b.WriteString(strings.Join(cols, "\t"))
	b.WriteByte('\n')
	for _, r := range rows {
		for j := range cols {
			if j > 0 {
				b.WriteByte('\t')
			}
			if j < len(r) && r[j] != nil {
				b.WriteString(strings.NewReplacer("\t", " ", "\n", " ").Replace(*r[j]))
			} else {
				b.WriteString("NULL")
			}
		}
		b.WriteByte('\n')
	}
	return b.Bytes()
}

// StatusTable formats status variables like "mysqladmin extended-status". Values with a line
// break (Rsa_public_key) are left out: they break the table rows (docs/diag.md 2).
func StatusTable(names []string, values map[string]string) []byte {
	nw, vw := len("Variable_name"), len("Value")
	var keep []string
	for _, n := range names {
		v := values[n]
		if strings.ContainsAny(v, "\r\n") {
			continue
		}
		keep = append(keep, n)
		nw, vw = max(nw, len(n)), max(vw, len(v))
	}
	line := "+" + strings.Repeat("-", nw+2) + "+" + strings.Repeat("-", vw+2) + "+\n"
	var b bytes.Buffer
	b.WriteString(line)
	fmt.Fprintf(&b, "| %-*s | %-*s |\n", nw, "Variable_name", vw, "Value")
	b.WriteString(line)
	for _, n := range keep {
		fmt.Fprintf(&b, "| %-*s | %-*s |\n", nw, n, vw, values[n])
	}
	b.WriteString(line)
	return b.Bytes()
}

package postgresql

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Separators of DiagRows: psql writes fields and records with them, so values may hold tabs
// and newlines.
const (
	fieldSep  = "\x1f"
	recordSep = "\x1e"
	nullMark  = "\x1dNULL\x1d" // group separators around NULL: not in real values
)

// DiagRows runs one query as dba_agent and returns its columns and rows (NULL is nil), for the
// diag collectors (docs/diag.md, docs/postgresql.md 13).
func (e *Engine) DiagRows(ctx context.Context, sql string) ([]string, [][]*string, error) {
	port, err := e.port()
	if err != nil {
		return nil, nil, err
	}
	cmd := exec.CommandContext(ctx, e.bin("psql"), "-X", "-q", "-A", "-v", "ON_ERROR_STOP=1", "-d", "postgres",
		"-F", fieldSep, "-R", recordSep, "-P", "null="+nullMark, "-P", "footer=off")
	cmd.Env = e.env(port)
	cmd.Stdin = strings.NewReader(sql)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, nil, fmt.Errorf("psql as %s: %v: %s", userAgent, err, strings.TrimSpace(stderr.String()))
	}
	return splitRows(strings.TrimRight(string(out), "\n"+recordSep), nullMark)
}

func splitRows(out, null string) ([]string, [][]*string, error) {
	if out == "" {
		return nil, nil, nil
	}
	recs := strings.Split(out, recordSep)
	cols := strings.Split(recs[0], fieldSep)
	var rows [][]*string
	for _, rec := range recs[1:] {
		f := strings.Split(rec, fieldSep)
		if len(f) != len(cols) {
			return cols, rows, fmt.Errorf("psql row has %d fields, want %d", len(f), len(cols))
		}
		r := make([]*string, len(f))
		for i := range f {
			if f[i] != null {
				v := f[i]
				r[i] = &v
			}
		}
		rows = append(rows, r)
	}
	return cols, rows, nil
}

package parse

import "strings"

// Field is one column of a vertical (\G) row.
type Field struct {
	Name  string `json:"name"`
	Value string `json:"value"` // lines of a multi-line value are joined with "\n"
}

// Row is a vertical (\G) result row.
type Row []Field

// Get returns the value of a column, or "".
func (r Row) Get(name string) string {
	for _, f := range r {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

// Vertical reads mysql \G output (RainGauge parse_rows_to_result_set): processlist, InnoDB
// status, INNODB_TRX, lock waits, replica status. Column names are right-aligned to one width,
// so a column line is one whose name, after the padding, ends with ":" exactly at that width.
// Any other line continues the value above it (Info, InnoDB Status).
//
// Columns must come in order: a name counts as a column only when it comes after the current
// column in the column list, so text such as "Buffer: x" inside the last column's value stays
// in that value. The list is columns when given (use it for a single-row file, such as
// ColumnsInnoDBStatus), otherwise the first row's columns; within the first row of an unknown
// file a name is only taken once.
func Vertical(lines []string, columns ...string) []Row {
	var rows []Row
	var row Row
	width := -1
	order := map[string]int{}
	for i, c := range columns {
		order[c] = i
	}
	known := len(columns) > 0
	inRow := false
	seen := map[string]bool{}
	cur := -1 // order of the current column
	finish := func() {
		if !inRow {
			return
		}
		rows = append(rows, row)
		if !known && len(row) > 0 {
			for i, f := range row {
				order[f.Name] = i
			}
			known = true
		}
	}
	accept := func(name string) bool {
		if !known {
			return !seen[name]
		}
		i, ok := order[name]
		return ok && i > cur
	}
	add := func(line, name string, w int) {
		row = append(row, Field{Name: name, Value: valueAt(line, w)})
		seen[name] = true
		if i, ok := order[name]; ok {
			cur = i
		}
	}
	for _, line := range lines {
		if isRowMarker(line) {
			finish()
			row, inRow, width, seen, cur = nil, true, -1, map[string]bool{}, -1
			continue
		}
		if !inRow {
			continue
		}
		if width < 0 {
			// The line after a row marker cannot continue a value: it is always a column.
			if w, name, ok := firstColumn(line); ok {
				width = w
				add(line, name, w)
				continue
			}
		} else if name, ok := columnAt(line, width); ok && accept(name) {
			add(line, name, width)
			continue
		}
		if len(row) > 0 {
			row[len(row)-1].Value += "\n" + line
		}
	}
	finish()
	return rows
}

// ColumnsInnoDBStatus are the columns of SHOW ENGINE INNODB STATUS.
var ColumnsInnoDBStatus = []string{"Type", "Name", "Status"}

// isRowMarker matches "*************************** 1. row ***************************".
func isRowMarker(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "****") && strings.HasSuffix(t, "****") && strings.Contains(t, ". row ")
}

// firstColumn reads the first column line of a row and the width it sets.
func firstColumn(line string) (int, string, bool) {
	i := strings.IndexByte(line, ':')
	if i <= 0 {
		return 0, "", false
	}
	name, ok := columnAt(line, i)
	return i, name, ok
}

// columnAt reports whether line has a column name ending with ':' at index w.
func columnAt(line string, w int) (string, bool) {
	if len(line) <= w || line[w] != ':' || (len(line) > w+1 && line[w+1] != ' ') {
		return "", false
	}
	name := strings.TrimLeft(line[:w], " ")
	if name == "" || !isIdent(name) {
		return "", false
	}
	return name, true
}

func valueAt(line string, w int) string {
	if len(line) <= w+2 {
		return ""
	}
	return line[w+2:]
}

func isIdent(s string) bool {
	for i, c := range s {
		switch {
		case c == '_' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z':
		case i > 0 && c >= '0' && c <= '9':
		default:
			return false
		}
	}
	return true
}

package postgresql

import "testing"

func TestSplitRows(t *testing.T) {
	out := "pid" + fieldSep + "query" + recordSep + "1" + fieldSep + "select\n\t1" + recordSep + "2" + fieldSep + nullMark
	cols, rows, err := splitRows(out, nullMark)
	if err != nil || len(cols) != 2 || len(rows) != 2 || *rows[0][1] != "select\n\t1" || rows[1][1] != nil {
		t.Fatalf("%v %v %v", cols, rows, err)
	}
	if _, _, err := splitRows("a"+fieldSep+"b"+recordSep+"1", nullMark); err == nil {
		t.Fatal("short row accepted")
	}
	if c, r, err := splitRows("", nullMark); c != nil || r != nil || err != nil {
		t.Fatal("empty output")
	}
}

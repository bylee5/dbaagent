package parse

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// FuzzReadBundle feeds arbitrary bytes as a capture bundle: no panic, and fn only ever sees
// valid names within the limits.
func FuzzReadBundle(f *testing.F) {
	for _, s := range []string{"mysql-9.7.4-ptstalk.tar.gz", "mongodb-9.0.8.tar.gz"} {
		b, err := os.ReadFile(filepath.Join("testdata", s))
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	const n = "2026_12_21_23_03_57-processlist"
	f.Add(tarball(f, file(n, "TS 1.0\nx")))
	f.Add(tarball(f, file("../"+n, "x")))
	f.Add(tarball(f, entry{tar.Header{Name: n, Typeflag: tar.TypeSymlink, Linkname: "/etc/shadow"}, ""}))
	ok := tarball(f, file(n, strings.Repeat("y", 3000)))
	f.Add(ok[:len(ok)/2])
	lim := Limits{MaxFiles: 5, MaxFile: 4096, MaxTotal: 8192}
	f.Fuzz(func(t *testing.T, data []byte) {
		var total int64
		files := 0
		_ = ReadBundle(bytes.NewReader(data), lim, func(name string, size int64, r io.Reader) error {
			if !ValidName(name) {
				t.Fatalf("bad name %q passed", name)
			}
			files++
			if files > lim.MaxFiles || size > lim.MaxFile {
				t.Fatalf("limit passed: %d files, %d bytes", files, size)
			}
			got, _ := io.Copy(io.Discard, r)
			if got > size {
				t.Fatalf("read %d bytes of a %d-byte file", got, size)
			}
			total += got
			if total > lim.MaxTotal {
				t.Fatalf("total %d passed", total)
			}
			return nil
		})
	})
}

func checkSeries(t *testing.T, s *Series) {
	if len(s.Names) != len(s.Values) {
		t.Fatalf("%d names, %d series", len(s.Names), len(s.Values))
	}
	for _, n := range s.Names {
		if len(s.Values[n]) != len(s.Times) {
			t.Fatalf("%q has %d values for %d samples", n, len(s.Values[n]), len(s.Times))
		}
	}
}

// FuzzText runs every text parser on the same input.
func FuzzText(f *testing.F) {
	f.Add("TS 1.0 a\n*************************** 1. row ***************************\n     Id: 1\n   Info: x\ny: z\n")
	f.Add("| Variable_name | Value |\n| Questions | 1 |\n| K | -----BEGIN\nabc\n |\nTS 99999999999999999999.1\n| Questions | 2 |\n")
	f.Add("Type\tName\tStatus\nInnoDB\tx\twaits=1\n")
	f.Add("l 1 -> /a/b (deleted)\nCOMMAND PID TYPE NAME\nm 1 REG /x\n")
	f.Fuzz(func(t *testing.T, in string) {
		pages, err := SplitPages(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pages {
			for _, row := range Vertical(p.Lines) {
				seen := map[string]bool{}
				for _, fl := range row {
					if !isIdent(fl.Name) || seen[fl.Name] {
						t.Fatalf("bad column %q in %v", fl.Name, row)
					}
					seen[fl.Name] = true
				}
			}
			Vertical(p.Lines, ColumnsInnoDBStatus...)
		}
		s, err := Mysqladmin(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		checkSeries(t, s)
		for _, k := range []string{"processlist", "lock-waits", "innodb-trx"} {
			if _, err := Sessions(k, strings.NewReader(in), time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
		for k := range OSKinds {
			if _, err := OSMetrics(k, strings.NewReader(in), time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func FuzzEJSON(f *testing.F) {
	f.Add("TS 1.0\n{\"a\":{\"b\":1,\"c\":{\"$numberLong\":\"2\"},\"d\":{\"$date\":{\"$numberLong\":\"5\"}}}}\n")
	f.Add("TS 1.0\n[{\"desc\":\"conn1\",\"opid\":{\"$numberLong\":\"1\"},\"command\":{\"find\":\"c\",\"lsid\":1}}]\n")
	f.Add("TS 1.0\n" + strings.Repeat("{\"a\":", 100) + "1" + strings.Repeat("}", 100) + "\n")
	f.Fuzz(func(t *testing.T, in string) {
		s, err := ServerStatusSeries(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		checkSeries(t, s)
		ops, err := CurrentOps(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range ops {
			for _, o := range p.Ops {
				if len(o.Command) > MaxCommand+3 {
					t.Fatalf("command of %d bytes", len(o.Command))
				}
			}
		}
	})
}

func FuzzGrep(f *testing.F) {
	f.Add("a\nB\nc\nb\n", "b", 1, 3)
	f.Add("İstanbul\nx\n", "i̇", 0, 10)
	f.Fuzz(func(t *testing.T, in, pattern string, context, limit int) {
		if limit > 1000 {
			limit = 1000
		}
		got, _, err := Grep(strings.NewReader(in), pattern, context, limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) > limit && limit >= 0 {
			t.Fatalf("%d lines for limit %d", len(got), limit)
		}
		last := 0
		for i, g := range got {
			if g.Line == 0 {
				if i == 0 || i == len(got)-1 || got[i-1].Line == 0 {
					t.Fatalf("misplaced separator at %d: %+v", i, got)
				}
				continue
			}
			if g.Line <= last {
				t.Fatalf("lines out of order: %+v", got)
			}
			last = g.Line
			if g.Match && !strings.Contains(strings.ToLower(g.Text), strings.ToLower(pattern)) {
				t.Fatalf("%q marked as a match for %q", g.Text, pattern)
			}
		}
	})
}

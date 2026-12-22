package parse

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite testdata/golden")

// loadSample reads a testdata bundle with ReadBundle, by kind ("processlist").
func loadSample(t *testing.T, name string) map[string][]byte {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	files := map[string][]byte{}
	err = ReadBundle(f, DefaultLimits, func(n string, size int64, r io.Reader) error {
		_, kind, ok := SplitName(n)
		if !ok {
			t.Fatalf("ReadBundle passed a bad name %q", n)
		}
		b, err := io.ReadAll(r)
		if int64(len(b)) != size {
			t.Fatalf("%s: read %d of %d bytes", n, len(b), size)
		}
		files[kind] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// golden compares v, as indented JSON, with testdata/golden/<name>.json.
func golden(t *testing.T, name string, v any) {
	t.Helper()
	got, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", "golden", name+".json")
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -run %s -update)", err, t.Name())
	}
	if !bytes.Equal(bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), got) {
		t.Errorf("%s differs from the golden file; run with -update and review the diff\n%s", name, got)
	}
}

// num turns NaN into nil so a series can go into JSON.
func num(v []float64) []any {
	out := make([]any, len(v))
	for i, f := range v {
		if !math.IsNaN(f) {
			out[i] = f
		}
	}
	return out
}

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339Nano)
}

func kinds(files map[string][]byte) []string {
	var k []string
	for n := range files {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}

func TestMySQLSamples(t *testing.T) {
	for _, sample := range []string{"mysql-9.7.4-ptstalk", "mysql-26.10.0-ptstalk"} {
		t.Run(sample, func(t *testing.T) {
			files := loadSample(t, sample+".tar.gz")
			out := map[string]any{"files": kinds(files)}

			pages, err := SplitPages(bytes.NewReader(files["processlist"]))
			if err != nil {
				t.Fatal(err)
			}
			if len(pages) != 10 {
				t.Errorf("processlist pages = %d, want 10", len(pages))
			}
			var perPage []int
			waiter := 0
			for _, p := range pages {
				rows := Vertical(p.Lines)
				perPage = append(perPage, len(rows))
				for _, r := range rows {
					if len(r) != 8 {
						t.Fatalf("processlist row with %d columns: %v", len(r), r)
					}
					if strings.Contains(r.Get("Info"), "diag_lab waiter") {
						waiter++
					}
				}
			}
			if waiter != len(pages) {
				t.Errorf("the lock waiter shows on %d of %d pages", waiter, len(pages))
			}
			first := Vertical(pages[0].Lines)
			out["processlist"] = map[string]any{"pages": len(pages), "first_ts": ts(pages[0].TS),
				"last_ts": ts(pages[len(pages)-1].TS), "rows_per_page": perPage, "page1_first_rows": first[:3]}

			inno := Vertical(strings.Split(string(files["innodbstatus1"]), "\n"), ColumnsInnoDBStatus...)
			if len(inno) != 1 || inno[0].Get("Type") != "InnoDB" {
				t.Fatalf("innodbstatus1 rows = %v", inno)
			}
			status := inno[0].Get("Status")
			if !strings.Contains(status, "LOCK WAIT") || !strings.Contains(status, "END OF INNODB MONITOR OUTPUT") {
				t.Error("InnoDB Status lost lines")
			}
			out["innodbstatus1"] = map[string]any{"columns": []string{inno[0][0].Name, inno[0][1].Name, inno[0][2].Name},
				"status_lines": strings.Count(status, "\n") + 1, "status_head": strings.SplitN(status, "\n", 4)[:3]}

			st, err := Mysqladmin(bytes.NewReader(files["mysqladmin"]))
			if err != nil {
				t.Fatal(err)
			}
			if len(st.Times) != 10 {
				t.Errorf("mysqladmin samples = %d, want 10", len(st.Times))
			}
			// The multi-line value is skipped as a whole; the row after it still reads.
			if _, ok := st.Values["Rsa_public_key"]; ok {
				t.Error("Rsa_public_key, a multi-line value, was read")
			}
			after := st.Get("Secondary_engine_execution_count")
			if len(after) != 10 || math.IsNaN(after[9]) {
				t.Errorf("the variable after Rsa_public_key = %v", after)
			}
			if _, ok := st.Values["MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEA"]; ok {
				t.Error("a line of a multi-line value was read as a variable")
			}
			missing := map[string][]string{}
			for _, p := range MySQLPresets {
				if _, m := p.Resolve(func(v string) bool { return st.Get(v) != nil }); m != nil {
					missing[p.Name] = m
				}
			}
			out["mysqladmin"] = map[string]any{"samples": len(st.Times), "variables": len(st.Names),
				"Threads_running": num(st.Get("Threads_running")), "Questions_delta": num(Delta(st.Get("Questions"))),
				"preset_vars_missing": missing}

			if files["mutex-status1"] != nil {
				md, err := MutexDeltas(bytes.NewReader(files["mutex-status1"]), bytes.NewReader(files["mutex-status2"]))
				if err != nil {
					t.Fatal(err)
				}
				out["mutex"] = md
			}

			ls, err := Lsof(bytes.NewReader(files["lsof"]))
			if err != nil {
				t.Fatal(err)
			}
			if ls.Total == 0 || ls.Deleted == 0 {
				t.Errorf("lsof = %+v", ls)
			}
			out["lsof"] = ls

			g, full, err := Grep(bytes.NewReader(files["processlist"]), "DIAG_LAB WAITER", 2, 12)
			if err != nil || !full {
				t.Fatalf("grep: full=%v err=%v", full, err)
			}
			out["grep"] = g

			for _, k := range []string{"procstat", "diskstats", "meminfo", "procvmstat", "interrupts", "df"} {
				p, err := SplitPages(bytes.NewReader(files[k]))
				if err != nil {
					t.Fatal(err)
				}
				out[k+"_pages"] = len(p)
			}
			golden(t, sample, out)
		})
	}
}

func TestMongoDBSample(t *testing.T) {
	files := loadSample(t, "mongodb-9.0.8.tar.gz")
	out := map[string]any{"files": kinds(files)}

	ops, err := CurrentOps(bytes.NewReader(files["currentop"]))
	if err != nil {
		t.Fatal(err)
	}
	if len(ops) != 10 {
		t.Fatalf("currentop pages = %d", len(ops))
	}
	var perPage, clientPerPage []int
	for _, p := range ops {
		perPage = append(perPage, len(p.Ops))
		scans, client := 0, 0
		for _, o := range p.Ops {
			if !o.Background {
				client++
			}
			if strings.HasPrefix(o.Command, `{"hello"`) && !o.Background {
				t.Errorf("awaitable hello not marked background: %+v", o)
			}
			if strings.Contains(o.Command, "diag_lab scan") {
				if o.Background {
					t.Errorf("load query marked background: %+v", o)
				}
				scans++
				if strings.Contains(o.Command, "$clusterTime") || strings.Contains(o.Command, "lsid") {
					t.Error("driver fields kept in the command")
				}
			}
		}
		clientPerPage = append(clientPerPage, client)
		if scans == 0 {
			t.Errorf("page %s has no load query", ts(p.TS))
		}
	}
	out["currentop"] = map[string]any{"pages": len(ops), "ops_per_page": perPage, "client_ops_per_page": clientPerPage, "page1_first_ops": ops[0].Ops[:3]}

	ss, err := ServerStatusSeries(bytes.NewReader(files["serverstatus"]))
	if err != nil {
		t.Fatal(err)
	}
	if len(ss.Times) != 10 {
		t.Fatalf("serverstatus samples = %d", len(ss.Times))
	}
	missing := map[string][]string{}
	graphs := map[string]map[string][]any{}
	for _, p := range MongoPresets {
		graphs[p.Name] = map[string][]any{}
		vars, m := p.Resolve(func(v string) bool { return ss.Get(v) != nil })
		if m != nil {
			missing[p.Name] = m
		}
		for _, v := range vars {
			vals := ss.Get(v)
			if MongoCounter(v) {
				vals = Delta(vals)
			}
			graphs[p.Name][v] = num(vals)
		}
	}
	if len(missing["Connections"]) > 0 || len(missing["WiredTiger_cache"]) > 0 {
		t.Errorf("9.0 serverStatus lacks %v", missing)
	}
	out["serverstatus"] = map[string]any{"samples": len(ss.Times), "first_ts": ts(ss.Times[0]), "paths_over_1000": len(ss.Names) > 1000,
		"graphs": graphs, "preset_paths_missing": missing}

	for _, k := range []string{"top", "rs-status", "hostinfo", "buildinfo", "cmdline"} {
		p, err := EJSONPages(bytes.NewReader(files[k]))
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range p {
			if d.Doc == nil {
				t.Errorf("%s: a page did not parse", k)
			}
		}
		out[k+"_pages"] = len(p)
	}
	golden(t, "mongodb-9.0.8", out)
}

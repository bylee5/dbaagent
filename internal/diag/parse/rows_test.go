package parse

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestReadRowsSamples(t *testing.T) {
	start := time.Date(2026, 12, 21, 14, 3, 57, 0, time.UTC)
	for _, c := range []struct {
		file                    string
		sessions, status, osRow bool
		wantStatus, wantOS      string
	}{
		{"mysql-9.7.4-ptstalk.tar.gz", true, true, true, "Threads_running", "cpu.iowait"},
		{"mysql-26.10.0-ptstalk.tar.gz", true, true, true, "Questions", "mem.memavailable"},
		{"mongodb-9.0.8.tar.gz", true, true, false, "opcounters.insert", ""},
	} {
		data, err := os.ReadFile("testdata/" + c.file)
		if err != nil {
			t.Fatal(err)
		}
		r, err := ReadRows(data, DefaultLimits, start)
		if err != nil || len(r.Errs) > 0 {
			t.Fatalf("%s: %v %v", c.file, err, r.Errs)
		}
		if (len(r.Sessions) > 0) != c.sessions || (len(r.Status) > 0) != c.status || (len(r.OS) > 0) != c.osRow {
			t.Fatalf("%s: %d sessions, %d status, %d os", c.file, len(r.Sessions), len(r.Status), len(r.OS))
		}
		has := func(ps []Point, name string) bool {
			for _, p := range ps {
				if p.Name == name && !p.TS.IsZero() {
					return true
				}
			}
			return false
		}
		if !has(r.Status, c.wantStatus) || (c.wantOS != "" && !has(r.OS, c.wantOS)) {
			t.Fatalf("%s: no %s or %s", c.file, c.wantStatus, c.wantOS)
		}
		for _, s := range r.Sessions {
			if s.TS.IsZero() || s.Kind == "" || s.SID == "" && s.Kind != "currentop" {
				t.Fatalf("%s: session %+v", c.file, s)
			}
		}
		t.Logf("%s: %d sessions, %d status, %d os", c.file, len(r.Sessions), len(r.Status), len(r.OS))
	}
}

func TestOSMetrics(t *testing.T) {
	ts := "TS 1797894239.0 2026-12-21 23:03:59\n"
	pts, err := OSMetrics("loadavg", strings.NewReader(ts+"0.52 0.40 0.31 3/412 9981\n"), time.Time{})
	if err != nil || len(pts) != 5 || pts[0].Name != "load.1" || pts[0].Value != 0.52 || pts[4].Value != 412 {
		t.Fatalf("loadavg %+v %v", pts, err)
	}
	pts, _ = OSMetrics("netsnmp", strings.NewReader(ts+"Tcp: RtoAlgorithm ActiveOpens RetransSegs\nTcp: 1 77 5\n"), time.Time{})
	if len(pts) != 2 || pts[0].Name != "snmp.tcp.ActiveOpens" || pts[1].Value != 5 {
		t.Fatalf("snmp %+v", pts)
	}
	pts, _ = OSMetrics("meminfo", strings.NewReader(ts+"MemAvailable:    1000 kB\nVmallocUsed: 5 kB\n"), time.Time{})
	if len(pts) != 1 || pts[0].Value != 1024000 {
		t.Fatalf("meminfo %+v", pts)
	}
	pts, _ = OSMetrics("diskstats", strings.NewReader(ts+"   8       0 sda 10 0 80 5 20 0 160 9 0 12 14 0 0 0 0\n   7 0 loop0 1 0 0 0 0 0 0 0 0 0 0 0 0 0 0\n"), time.Time{})
	if len(pts) != 11 || pts[9].Name != "disk.sda.io_ms" || pts[9].Value != 12 {
		t.Fatalf("diskstats %+v", pts)
	}
	ss, _ := Sessions("lock-waits", strings.NewReader(ts+"*************************** 1. row ***************************\n waiting_thread: 12\n      wait_time: 7\n  waiting_query: UPDATE t SET a=1 WHERE id=3\nblocking_thread: 9\n"), time.Time{})
	if len(ss) != 1 || ss[0].SID != "12" || ss[0].BlockingSID != "9" || !ss[0].Waiting || ss[0].TimeSec != 7 {
		t.Fatalf("lock waits %+v", ss)
	}
}

package logparse

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestFingerprintGolden compares the port with pt-fingerprint 3.7.2 itself: testdata/fingerprint
// cases.fp is `pt-fingerprint cases.sql` (docs/log-collection.md 6.4). The file is split the way
// pt-fingerprint reads files: records end with ";\n", lines starting with # go, records not
// starting with a word character are skipped.
func TestFingerprintGolden(t *testing.T) {
	in, err := os.ReadFile("testdata/fingerprint/cases.sql")
	if err != nil {
		t.Fatal(err)
	}
	out, err := os.ReadFile("testdata/fingerprint/cases.fp")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	comment := regexp.MustCompile(`(?m)^#.+$`)
	var got []string
	for _, q := range strings.SplitAfter(string(in), ";\n") {
		q = strings.TrimSuffix(q, ";\n")
		q = comment.ReplaceAllString(q, "")
		q = strings.TrimLeft(q, " \t\r\n\f")
		if q == "" || !regexp.MustCompile(`^\w`).MatchString(q) {
			continue
		}
		got = append(got, ptFingerprint(q))
	}
	if len(got) != len(want) {
		t.Fatalf("%d fingerprints, pt-fingerprint printed %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("case %d:\n got  %q\n want %q", i+1, got[i], want[i])
		}
	}
}

func TestMessagePrint(t *testing.T) {
	for in, want := range map[string]string{
		"Aborted connection 5602 to db: 'shop' user: 'app' host: '10.0.9.9' (Got timeout reading communication packets)":         "Aborted connection ? to db: ? user: ? host: ? (Got timeout reading communication packets)",
		"[MY-010926] [Server] Access denied for user 'root'@'10.0.5.17' (using password: YES)":                                   "[MY-010926] [Server] Access denied for user ?@? (using password: YES)",
		"InnoDB: page_cleaner: 1000ms intended loop took 4523ms. The settings might not be optimal.":                             "InnoDB: page_cleaner: ? intended loop took ?. The settings might not be optimal.",
		"kernel: Out of memory: Killed process 2211 (mysqld) total-vm:16482304kB":                                                "kernel: Out of memory: Killed process ? (mysqld) total-vm:?",
		"Slave I/O thread: connected to master 'repl@10.0.0.2:3306',replication started in log 'mysql-bin.000123' at position 4": "Slave I/O thread: connected to master ?,replication started in log ? at position ?",
		"GTID 3e11fa47-71ca-11e1-9e33-c80aa9429562:1-5 at 2026-12-24T07:58:39.123+09:00":                                         "GTID ? at ?",
		"Login failed for user 'sa'. Reason: Password did not match. Error: 18456 [CLIENT: 10.1.2.3]":                            "Login failed for user ?. Reason: Password did not match. Error: 18456 [CLIENT: ?]",
		"Dec 24 07:58:39 db1 systemd[1]: Started session 4521 of user root.":                                                     "? db1 systemd[?]: Started session ? of user root.",
		"freed 0x7f3a2c buffer id deadbeef42 and facade":                                                                         "freed ? buffer id ? and facade",
	} {
		if got := MessagePrint(in); got != want {
			t.Errorf("MessagePrint(%q)\n got  %q\n want %q", in, got, want)
		}
	}
	// lines of one kind share a fingerprint, lines of another kind do not
	a := MessagePrint("Aborted connection 1 to db: 'a' user: 'b' host: '10.0.0.1' (Got an error reading communication packets)")
	b := MessagePrint("Aborted connection 99 to db: 'x' user: 'y' host: '10.9.9.9' (Got an error reading communication packets)")
	c := MessagePrint("Aborted connection 99 to db: 'x' user: 'y' host: '10.9.9.9' (Got timeout reading communication packets)")
	if a != b || a == c {
		t.Errorf("same kind %q / %q, other kind %q", a, b, c)
	}
}

func TestNormalize(t *testing.T) {
	s := &SlowRow{Meta: Meta{Engine: "mysql"}, Query: "select a from t where id=5;"}
	Normalize(s)
	if s.Fingerprint != "select a from t where id=?" || s.Digest != "BDE465C77EDED11314F15BCC7A491124" || s.NormVer != 1 {
		t.Errorf("slow %+v", s.Norm)
	}
	q := &QueryRow{Meta: Meta{Engine: "postgresql"}, Op: OpFailedConnect, Query: "password authentication failed"}
	Normalize(q)
	if q.Fingerprint != "" || q.Digest != "" || q.NormVer != 1 {
		t.Errorf("failed connect %+v", q.Norm)
	}
	l := &LogRow{Message: strings.Repeat("x ", 4000)}
	Normalize(l)
	if len(l.Fingerprint) != MaxFingerprint || l.Digest != Digest(l.Fingerprint) {
		t.Errorf("long message fp %d", len(l.Fingerprint))
	}
	c := &ChangeRow{Meta: Meta{Engine: "mysql"}, Kind: "summary"}
	Normalize(c)
	if c.Fingerprint != "" || c.NormVer != 1 {
		t.Errorf("summary %+v", c.Norm)
	}
}

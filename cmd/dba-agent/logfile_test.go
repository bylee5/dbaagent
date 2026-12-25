package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRotating(t *testing.T) {
	p := filepath.Join(t.TempDir(), "logs", "a.log")
	r := newRotating(p, 10, 2)
	for _, s := range []string{"12345\n", "67890\n", "abcde\n", "fghij\n"} {
		if _, err := r.Write([]byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	r.Close()
	read := func(x string) string { b, _ := os.ReadFile(x); return string(b) }
	if got := read(p); got != "fghij\n" {
		t.Fatalf("current %q", got)
	}
	if got := read(p + ".1"); got != "abcde\n" {
		t.Fatalf(".1 %q", got)
	}
	if got := read(p + ".2"); got != "67890\n" {
		t.Fatalf(".2 %q", got)
	}
	if _, err := os.Stat(p + ".3"); !os.IsNotExist(err) || strings.Contains(read(p+".2"), "12345") {
		t.Fatal("kept more than 2 old files")
	}
}

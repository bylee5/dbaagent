package server

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every kind has a unique key such as "agent.offline", a unique title and a severity, and every
// alert the controller sends names one of them.
func TestAlertKinds(t *testing.T) {
	keyRe := regexp.MustCompile(`^[a-z_]+\.[a-z_]+$`)
	keys, titles := map[string]bool{}, map[string]bool{}
	for _, k := range alertKinds {
		if !keyRe.MatchString(k.Key) || keys[k.Key] {
			t.Errorf("kind key %q: bad or repeated", k.Key)
		}
		if k.Title == "" || titles[k.Title] {
			t.Errorf("kind %s: title %q empty or repeated", k.Key, k.Title)
		}
		if k.Sev != "info" && k.Sev != "warning" && k.Sev != "critical" {
			t.Errorf("kind %s: severity %q", k.Key, k.Sev)
		}
		keys[k.Key], titles[k.Title] = true, true
		if got, ok := kindByKey(k.Key); !ok || got != k {
			t.Errorf("kindByKey(%q) = %v %v", k.Key, got, ok)
		}
	}
	if _, ok := kindByKey("nope.nope"); ok {
		t.Error("kindByKey found an unknown key")
	}
	// the sources use every kind (a kind no alert sends would be a dead rule)
	files, _ := filepath.Glob("*.go")
	var src strings.Builder
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "alert_kinds.go" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
	}
	text := src.String()
	used := regexp.MustCompile(`\bk[A-Z][A-Za-z]+\b`).FindAllString(text, -1)
	seen := map[string]bool{}
	for _, u := range used {
		seen[u] = true
	}
	decl, _ := os.ReadFile("alert_kinds.go")
	for _, m := range regexp.MustCompile(`(?m)^\t(k[A-Z][A-Za-z]+)\s+= alertKind`).FindAllStringSubmatch(string(decl), -1) {
		if !seen[m[1]] {
			t.Errorf("kind %s is not used by any alert", m[1])
		}
	}
}

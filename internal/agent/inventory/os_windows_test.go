//go:build windows

package inventory

import (
	"strings"
	"testing"
)

func TestWindowsOS(t *testing.T) {
	if r := osRelease(); !strings.HasPrefix(r, "Windows") {
		t.Fatalf("osRelease %q", r)
	}
	if k := kernel(); !strings.HasPrefix(k, "10.0.") {
		t.Fatalf("kernel %q", k)
	}
	t.Log(osRelease(), kernel())
}

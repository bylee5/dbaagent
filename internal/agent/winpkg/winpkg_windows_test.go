//go:build windows

package winpkg

import (
	"context"
	"strings"
	"testing"
)

// TestWinSysReadOnly reads this host's services and Uninstall keys; it changes nothing.
func TestWinSysReadOnly(t *testing.T) {
	s := winSys{}
	if bin := s.serviceBinary("EventLog"); !strings.Contains(strings.ToLower(bin), "svchost.exe") {
		t.Fatalf("EventLog binary %q", bin)
	}
	if bin := s.serviceBinary("no-such-service-dba"); bin != "" {
		t.Fatalf("unknown service %q", bin)
	}
	if _, _, ok := s.uninstallEntry("no such product dba"); ok {
		t.Fatal("unknown product found")
	}
	active, _ := Services{}.UnitStatus(context.Background(), "EventLog")
	if !active {
		t.Fatal("EventLog not running?")
	}
}

package server

import "testing"

// TestPackageColumnGroups: every header group of the packages tab is one run of columns, so no
// group label shows twice (exporter, 모니터링, exporter before).
func TestPackageColumnGroups(t *testing.T) {
	seen := map[string]bool{}
	last := ""
	for _, c := range packageColumns() {
		if c.Group != last {
			if seen[c.Group] {
				t.Errorf("group %q is split", c.Group)
			}
			seen[c.Group], last = true, c.Group
		}
	}
}

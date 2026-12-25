//go:build windows

package mssql

import "testing"

// TestFindInstances reads this machine's registry; it only logs when no instance is installed.
func TestFindInstances(t *testing.T) {
	fs, err := FindInstances()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		t.Logf("%+v", f)
		if f.Service == "" || f.ID == "" {
			t.Fatalf("incomplete %+v", f)
		}
	}
}

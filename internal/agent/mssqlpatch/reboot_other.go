//go:build !windows

package mssqlpatch

// RebootPending is Windows only.
func RebootPending() (bool, []string) { return false, nil }

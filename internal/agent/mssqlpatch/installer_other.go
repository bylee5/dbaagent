//go:build !windows

package mssqlpatch

// InstallerBusy is Windows only.
func InstallerBusy() bool { return false }

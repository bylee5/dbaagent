//go:build windows

package mssqlpatch

import "golang.org/x/sys/windows"

// InstallerBusy reports another Windows Installer run: it holds Global\_MSIExecute.
func InstallerBusy() bool {
	name, _ := windows.UTF16PtrFromString(`Global\_MSIExecute`)
	h, err := windows.OpenMutex(windows.SYNCHRONIZE, false, name)
	if err != nil {
		return false
	}
	windows.CloseHandle(h)
	return true
}

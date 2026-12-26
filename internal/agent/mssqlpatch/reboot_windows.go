//go:build windows

package mssqlpatch

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

// RebootPending reads the registry places Windows uses to say a restart is needed to finish
// an update (docs/mssql-patch.md 4.1).
func RebootPending() (bool, []string) {
	var why []string
	keyThere := func(path string) bool {
		k, err := registry.OpenKey(registry.LOCAL_MACHINE, path, registry.QUERY_VALUE)
		if err != nil {
			return false
		}
		k.Close()
		return true
	}
	if keyThere(`SOFTWARE\Microsoft\Windows\CurrentVersion\Component Based Servicing\RebootPending`) {
		why = append(why, "Component Based Servicing\\RebootPending")
	}
	if keyThere(`SOFTWARE\Microsoft\Windows\CurrentVersion\WindowsUpdate\Auto Update\RebootRequired`) {
		why = append(why, "WindowsUpdate\\Auto Update\\RebootRequired")
	}
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager`, registry.QUERY_VALUE); err == nil {
		v, _, err := k.GetStringsValue("PendingFileRenameOperations")
		if err == nil && len(v) > 0 {
			why = append(why, "Session Manager\\PendingFileRenameOperations")
		} else if err != nil && !errors.Is(err, registry.ErrNotExist) {
			// a REG_MULTI_SZ that does not read as strings still means a pending rename
			if _, _, err2 := k.GetValue("PendingFileRenameOperations", nil); err2 == nil {
				why = append(why, "Session Manager\\PendingFileRenameOperations")
			}
		}
		k.Close()
	}
	return len(why) > 0, why
}

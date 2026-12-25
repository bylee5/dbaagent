//go:build windows

package logship

import (
	"os"

	"golang.org/x/sys/windows"
)

// share lets the server rename or delete a log the agent holds open: SQL Server renames
// ERRORLOG to ERRORLOG.1 when it cycles the log (docs/windows-mssql.md 7.1), which fails
// against a handle opened without FILE_SHARE_DELETE (os.Open's).
const share = windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE

func openHandle(path string, access uint32) (windows.Handle, error) {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(p, access, share, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

// openLog opens a log file for reading without keeping the server from rotating it.
func openLog(path string) (*os.File, error) {
	h, err := openHandle(path, windows.GENERIC_READ)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(h), path), nil
}

// fileID is the (volume serial, file index) of the file at path: the Windows inode
// (GetFileInformationByHandle), which a rename keeps.
func fileID(path string, _ os.FileInfo) (uint64, uint64) {
	h, err := openHandle(path, windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return 0, 0
	}
	defer windows.CloseHandle(h)
	var fi windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &fi); err != nil {
		return 0, 0
	}
	return uint64(fi.VolumeSerialNumber), uint64(fi.FileIndexHigh)<<32 | uint64(fi.FileIndexLow)
}

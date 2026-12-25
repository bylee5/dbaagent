//go:build unix

package logship

import (
	"os"
	"syscall"
)

// fileID is the (device, inode) of a file: it tells a rotated file from the one now at the path.
func fileID(_ string, fi os.FileInfo) (uint64, uint64) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), uint64(st.Ino) //nolint:unconvert // Dev is int32 on some platforms
	}
	return 0, 0
}

// openLog opens a log file for reading.
func openLog(path string) (*os.File, error) { return os.Open(path) }

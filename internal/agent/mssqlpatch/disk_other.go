//go:build !windows

package mssqlpatch

import "golang.org/x/sys/unix"

// FreeBytes is the space the agent can use on path's file system.
func FreeBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	return st.Bavail * uint64(st.Bsize), nil
}

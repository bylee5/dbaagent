//go:build !linux

package diag

import "errors"

// statfs is Linux only; elsewhere (development builds) the disk check is skipped.
func statfs(string) (size, free, avail uint64, err error) {
	return 0, 0, 0, errors.New("statfs: not supported on this system")
}

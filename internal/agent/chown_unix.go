//go:build unix

package agent

import (
	"io/fs"
	"os"
	"syscall"
)

// chownLike gives name the owner and group of fi.
func chownLike(name string, fi fs.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if err := os.Chown(name, int(st.Uid), int(st.Gid)); err != nil && os.Geteuid() == 0 {
		return err // only root can give a file away; tests run as a user
	}
	return nil
}

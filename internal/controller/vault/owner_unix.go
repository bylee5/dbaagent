//go:build unix

package vault

import (
	"os"
	"path/filepath"
	"syscall"
)

// ownLikeDir gives path the owner of its directory: the controller's rpm creates keys/,
// secrets/ and the state directory for dba-controller, and a restore runs as root.
func ownLikeDir(path string) error {
	fi, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	return os.Chown(path, int(st.Uid), int(st.Gid))
}

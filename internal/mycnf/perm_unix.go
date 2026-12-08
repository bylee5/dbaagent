//go:build !windows

package mycnf

import (
	"fmt"
	"os"
)

// CheckPrivate refuses credential files readable or writable by group or others (DESIGN 3.5.2: 0600).
func CheckPrivate(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if m := fi.Mode().Perm(); m&0o077 != 0 {
		return fmt.Errorf("%s has mode %#o; credentials files must be 0600 (chmod 600 %s)", path, m, path)
	}
	return nil
}

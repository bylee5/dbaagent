//go:build windows

package mycnf

import "os"

// CheckPrivate only checks existence on Windows; ACLs are set by the installer (DESIGN 3.5.2).
func CheckPrivate(path string) error {
	_, err := os.Stat(path)
	return err
}

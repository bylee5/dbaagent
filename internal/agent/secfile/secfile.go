// Package secfile writes files only the agent's account and administrators may read: the DB
// account files (DESIGN 3.5.2). On Linux that is mode 0600 under a 0700 directory; on Windows a
// protected DACL that grants SYSTEM and Administrators only (docs/windows-mssql.md 3.1).
package secfile

import (
	"os"
	"path/filepath"
)

// WriteFile writes data to path atomically: a private temporary file in the same directory,
// renamed over path. The directory is created private if missing.
func WriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := MkdirAll(dir); err != nil {
		return err
	}
	tmp := path + ".tmp"
	_ = os.Remove(tmp)
	f, err := create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return protect(path)
}

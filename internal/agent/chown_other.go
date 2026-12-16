//go:build !unix

package agent

import "io/fs"

// chownLike does nothing where files have no unix owner.
func chownLike(string, fs.FileInfo) error { return nil }

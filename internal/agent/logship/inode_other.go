//go:build !unix && !windows

package logship

import "os"

// fileID has no inode here; rotation is seen only by the size shrinking.
func fileID(string, os.FileInfo) (uint64, uint64) { return 0, 0 }

func openLog(path string) (*os.File, error) { return os.Open(path) }

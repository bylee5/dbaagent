//go:build !unix

package logship

import "os"

// fileID has no inode here (Windows: L6); rotation is seen only by the size shrinking.
func fileID(fi os.FileInfo) (uint64, uint64) { return 0, 0 }

package client

// syncDir is a no-op on Windows: directories cannot be opened for sync there, and
// MoveFileEx (os.Rename) metadata is journaled by NTFS.
func syncDir(string) error { return nil }

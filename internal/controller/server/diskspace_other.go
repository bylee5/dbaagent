//go:build !linux

package server

// diskSpace is not read off Linux (the controller runs on AL2023).
func diskSpace(string) (free, total uint64) { return 0, 0 }

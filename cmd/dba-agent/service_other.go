//go:build !windows

package main

// runService is for Windows; systemd runs the agent as a plain process.
func runService(string) (bool, int) { return false, 0 }

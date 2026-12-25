//go:build !windows

package mssql

// FindInstances finds nothing off Windows: SQL Server is Windows-only here (DESIGN D12); tests
// point the engine at a container with Server.
func FindInstances() ([]Found, error) { return nil, nil }

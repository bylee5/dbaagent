//go:build !windows

package mssql

import "errors"

func setTCPPort(string, int) error { return errors.New("SQL Server is installed on Windows only") }

func physicalMemoryMB() int { return 0 }

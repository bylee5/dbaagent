//go:build !linux

package postgresql

import "math"

// freeBytes is not checked off Linux (development builds).
func freeBytes(string) (int64, error) { return math.MaxInt64, nil }

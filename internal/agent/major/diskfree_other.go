//go:build !linux

package major

import "math"

// FreeBytes is not checked off Linux (development builds).
func FreeBytes(string) (uint64, error) { return math.MaxUint64, nil }

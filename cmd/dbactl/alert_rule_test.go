package main

import "testing"

func TestAlertRepeat(t *testing.T) {
	for in, want := range map[string]int{"0": 0, "30m": 1800, "6h": 21600, "1d": 86400, "1w": 604800, "2d": 172800, "90m": 5400} {
		if got, err := alertRepeat(in); err != nil || got != want {
			t.Errorf("alertRepeat(%q) = %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "x", "-1h", "1.5d", "d"} {
		if _, err := alertRepeat(in); err == nil {
			t.Errorf("alertRepeat(%q) passed", in)
		}
	}
	n := func(v int) *int { return &v }
	for want, r := range map[string]*int{"-": nil, "off": n(0), "1w": n(604800), "2d": n(172800), "6h0m0s": n(21600)} {
		if got := repeatText(r); got != want {
			t.Errorf("repeatText = %q, want %q", got, want)
		}
	}
}

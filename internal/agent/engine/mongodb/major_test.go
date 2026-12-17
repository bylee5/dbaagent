package mongodb

import "testing"

func TestSeries(t *testing.T) {
	for in, want := range map[string]string{"8.3.16": "8.3", "9.0.2": "9.0", "9.0": "9.0", "9": "9"} {
		if got := series(in); got != want {
			t.Errorf("series(%s) = %s, want %s", in, got, want)
		}
	}
}

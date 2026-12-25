package pgwal

import "testing"

func TestSegment(t *testing.T) {
	tl, seq, ok := Segment("0000000200000001000000FF")
	if !ok || tl != 2 || seq != 0x1FF {
		t.Fatal(tl, seq, ok)
	}
	if _, _, ok := Segment("00000002.history"); ok {
		t.Fatal("history is not a segment")
	}
	if !Follows(0x1FF, 0x200) || !Follows(0x13F, 0x200) || !Follows(5, 6) || Follows(5, 7) {
		t.Fatal("Follows")
	}
	for name, want := range map[string]bool{"000000010000000000000001": true, "00000002.history": true,
		"000000010000000000000001.00000028.backup": true, "000000010000000000000001.partial": true,
		"000000010000000000000001.tmp": false, "x": false} {
		if IsName(name) != want {
			t.Errorf("IsName(%q) != %v", name, want)
		}
	}
}

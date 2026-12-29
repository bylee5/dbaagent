package server

import "testing"

// TestMenu: a page lights its group in the top row and itself in the second row.
func TestMenu(t *testing.T) {
	top, sub := menu("/jobs")
	if len(top) != 6 || top[2].Label != "변경" || !top[2].Active || top[2].Href != "/packages" || top[1].Active {
		t.Fatalf("top %+v", top)
	}
	if len(sub) != 3 || sub[2].Href != "/jobs" || !sub[2].Active || sub[0].Active {
		t.Fatalf("sub %+v", sub)
	}
	if _, sub := menu("/servers"); sub != nil {
		t.Fatalf("서버 has no second row: %+v", sub)
	}
	if top, sub := menu("/masks"); !top[5].Active || sub[2].Label != "마스킹" || !sub[2].Active {
		t.Fatalf("masks: %+v %+v", top, sub)
	}
}

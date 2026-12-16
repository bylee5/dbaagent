package api

import "testing"

func TestConfFileRules(t *testing.T) {
	p := ConfPolicy{KeepDays: 400, KeepMin: 10, Notify: ConfNotifyInfo, Files: []ConfFileRule{
		{Path: "/etc/a", Off: true}, {Path: "/etc/b", Notify: ConfNotifyOff, KeepDays: 30}, {Path: "/etc/c", KeepMin: 3}}}
	if !p.FileOff("/etc/a") || p.FileOff("/etc/b") || p.FileOff("/etc/x") {
		t.Fatal("off")
	}
	if p.NotifyOf("/etc/b") != ConfNotifyOff || p.NotifyOf("/etc/c") != ConfNotifyInfo {
		t.Fatal("notify")
	}
	if d, m := p.KeepOf("/etc/b"); d != 30 || m != 10 {
		t.Fatalf("keep b %d %d", d, m)
	}
	if d, m := p.KeepOf("/etc/c"); d != 400 || m != 3 {
		t.Fatalf("keep c %d %d", d, m)
	}
	if r := p.Rule("/etc/x"); r.Path != "/etc/x" || !r.Empty() {
		t.Fatalf("no rule %+v", r)
	}
}

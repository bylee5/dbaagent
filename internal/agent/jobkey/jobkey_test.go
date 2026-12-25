package jobkey

import "testing"

func TestSealOpen(t *testing.T) {
	dir := t.TempDir()
	k, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := Load(dir) // the same key again
	if err != nil || k2.Recipient() != k.Recipient() {
		t.Fatalf("reload: %v %s %s", err, k2.Recipient(), k.Recipient())
	}
	s, err := Seal(k.Recipient(), []byte(`{"user":"sa"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := k2.Open(s)
	if err != nil || string(b) != `{"user":"sa"}` {
		t.Fatalf("open %q %v", b, err)
	}
	other, _ := Load(t.TempDir())
	if _, err := other.Open(s); err == nil {
		t.Fatal("another agent opened it")
	}
}

package webauth

import (
	"strings"
	"testing"
	"time"
)

func TestPasswordHash(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$v=19$m=65536,t=1,p=4$") {
		t.Fatalf("hash %q", h)
	}
	if ok, err := VerifyPassword(h, "correct horse battery"); err != nil || !ok {
		t.Fatalf("verify = %v, %v", ok, err)
	}
	if ok, _ := VerifyPassword(h, "correct horse batterY"); ok {
		t.Fatal("wrong password accepted")
	}
	h2, _ := HashPassword("correct horse battery")
	if h == h2 {
		t.Fatal("same salt twice")
	}
	for _, bad := range []string{"", "$bcrypt$x", "$argon2id$v=19$m=0,t=1,p=4$AA$AA", "$argon2id$v=19$m=65536,t=1,p=4$AA$"} {
		if ok, err := VerifyPassword(bad, "x"); ok || err == nil {
			t.Errorf("%q: ok=%v err=%v", bad, ok, err)
		}
	}
}

func TestCheckPassword(t *testing.T) {
	for _, c := range []struct {
		user, pw string
		ok       bool
	}{
		{"alice", "short", false},
		{"alice", "twelve chars", true},
		{"alice", "my-Alice-password", false},
		{"bob", "비밀번호는열두글자이상입니다", true},
	} {
		if err := CheckPassword(c.user, c.pw); (err == nil) != c.ok {
			t.Errorf("%s/%q: %v", c.user, c.pw, err)
		}
	}
	p, err := RandomPassword()
	if err != nil || len(p) != 16 || strings.ContainsAny(p, "0O1lI") {
		t.Fatalf("random password %q %v", p, err)
	}
}

// RFC 6238 appendix B, SHA1 rows (8 digits).
func TestTOTPVectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for _, v := range []struct {
		unix int64
		want string
	}{
		{59, "94287082"}, {1111111109, "07081804"}, {1111111111, "14050471"},
		{1234567890, "89005924"}, {2000000000, "69279037"}, {20000000000, "65353130"},
	} {
		if got := code(secret, v.unix/Period, 8); got != v.want {
			t.Errorf("T=%d: %s, want %s", v.unix, got, v.want)
		}
	}
	if got := Code(secret, 59/Period); got != "287082" {
		t.Errorf("6 digits: %s", got)
	}
}

func TestTOTPVerify(t *testing.T) {
	secret, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	cur := Step(now)
	if s, ok := Verify(secret, Code(secret, cur), now, 0); !ok || s != cur {
		t.Fatalf("current code: %d %v", s, ok)
	}
	if _, ok := Verify(secret, Code(secret, cur-1), now, 0); !ok {
		t.Fatal("previous step should pass (skew)")
	}
	if _, ok := Verify(secret, Code(secret, cur+1), now, 0); !ok {
		t.Fatal("next step should pass (skew)")
	}
	if _, ok := Verify(secret, Code(secret, cur-2), now, 0); ok {
		t.Fatal("two steps old accepted")
	}
	if _, ok := Verify(secret, Code(secret, cur), now, cur); ok {
		t.Fatal("reused step accepted")
	}
	c := Code(secret, cur)
	if _, ok := Verify(secret, c[:3]+" "+c[3:], now, 0); !ok {
		t.Fatal("spaces should be ignored")
	}
	if _, ok := Verify(secret, "12345", now, 0); ok {
		t.Fatal("short code accepted")
	}
}

func TestURIAndQR(t *testing.T) {
	secret := []byte("12345678901234567890")
	u := URI("dba-agent", "alice", secret)
	if u != "otpauth://totp/dba-agent:alice?algorithm=SHA1&digits=6&issuer=dba-agent&period=30&secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ" {
		t.Fatalf("uri %s", u)
	}
	if got := EncodeSecret(secret); got != "GEZD GNBV GY3T QOJQ GEZD GNBV GY3T QOJQ" {
		t.Fatalf("encoded %q", got)
	}
	svg, err := QRSVG(u)
	if err != nil || !strings.HasPrefix(svg, "<svg") || !strings.Contains(svg, "M4 4h1v1h-1z") {
		t.Fatalf("svg %v %.80s", err, svg)
	}
}

package webauth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// TOTP parameters (RFC 6238 defaults; every authenticator app supports them).
const (
	Period    = 30
	Digits    = 6
	secretLen = 20
	// Skew is how many steps before and after now are accepted (clock drift).
	Skew = 1
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewSecret returns a random 20-byte TOTP secret.
func NewSecret() ([]byte, error) {
	b := make([]byte, secretLen)
	_, err := rand.Read(b)
	return b, err
}

// EncodeSecret is the base32 form users type into an app (groups of 4 for reading).
func EncodeSecret(secret []byte) string {
	s := b32.EncodeToString(secret)
	var parts []string
	for len(s) > 4 {
		parts = append(parts, s[:4])
		s = s[4:]
	}
	return strings.Join(append(parts, s), " ")
}

// Step is the TOTP time step of t.
func Step(t time.Time) int64 { return t.Unix() / Period }

// Code is the Digits-digit code of a step (RFC 4226 HOTP with the step as counter).
func Code(secret []byte, step int64) string { return code(secret, step, Digits) }

func code(secret []byte, step int64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	h := hmac.New(sha1.New, secret)
	h.Write(msg[:])
	sum := h.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, v%mod)
}

// Verify checks a code against the steps now-Skew..now+Skew that are after last (the last
// step accepted for this user), so a code cannot be used twice. It returns the matching step.
func Verify(secret []byte, input string, now time.Time, last int64) (int64, bool) {
	input = strings.ReplaceAll(strings.TrimSpace(input), " ", "")
	if len(input) != Digits {
		return 0, false
	}
	cur := Step(now)
	for s := cur - Skew; s <= cur+Skew; s++ {
		if s <= last {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(Code(secret, s)), []byte(input)) == 1 {
			return s, true
		}
	}
	return 0, false
}

// URI is the otpauth:// URI encoded in the enrollment QR code.
func URI(issuer, account string, secret []byte) string {
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	q := url.Values{}
	q.Set("secret", b32.EncodeToString(secret))
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(Digits))
	q.Set("period", fmt.Sprint(Period))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

package vault

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"filippo.io/age"
	"filippo.io/age/armor"
)

// encryptKey encrypts the master key with a passphrase (age, scrypt) for sealed mode.
func encryptKey(key []byte, passphrase string, workFactor int) ([]byte, error) {
	if len(passphrase) < MinPassphrase {
		return nil, fmt.Errorf("passphrase must be at least %d characters", MinPassphrase)
	}
	r, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return nil, err
	}
	if workFactor > 0 {
		r.SetWorkFactor(workFactor)
	}
	var out bytes.Buffer
	aw := armor.NewWriter(&out)
	w, err := age.Encrypt(aw, r)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(key); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if err := aw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// ErrPassphrase means the passphrase does not open the sealed key.
var ErrPassphrase = errors.New("vault: wrong passphrase")

func decryptKey(b []byte, passphrase string) ([]byte, error) {
	id, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(armor.NewReader(bytes.NewReader(b)), id)
	if err != nil {
		return nil, ErrPassphrase
	}
	key, err := io.ReadAll(r)
	if err != nil {
		return nil, ErrPassphrase
	}
	if len(key) != keyLen {
		return nil, fmt.Errorf("vault: the sealed key holds %d bytes, want %d", len(key), keyLen)
	}
	return key, nil
}

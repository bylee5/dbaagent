// Package vault encrypts escrowed secrets (DESIGN 3.5.5): every secret version gets its own
// random data key (DEK) for AES-256-GCM, and the DEK is wrapped with the master key, which
// lives in a file on the controller (no KMS, D17).
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
)

const keyLen = 32

// ErrWrongKey means the data was not encrypted with this master key, or was altered.
var ErrWrongKey = errors.New("vault: decryption failed (wrong master key or tampered data)")

// Vault holds the master key.
type Vault struct {
	path string
	mu   sync.RWMutex
	key  []byte
	id   string
}

// KeyID identifies a master key without revealing it; it is stored with every secret.
func KeyID(key []byte) string {
	sum := sha256.Sum256(append([]byte("dba-vault key id\x00"), key...))
	return hex.EncodeToString(sum[:8])
}

// Open loads the master key at path. inUse returns the key IDs that stored secrets were
// sealed with; it decides which key is right when a rekey was interrupted, and makes the
// controller refuse to start with a key that cannot open the stored secrets.
//
// A missing key file is created only when no secret exists yet: once secrets exist, a new
// key would silently make them unreadable.
func Open(path string, inUse []string) (*Vault, error) {
	if err := finishRekey(path, inUse); err != nil {
		return nil, err
	}
	key, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist) && len(inUse) == 0:
		if key, err = newKeyFile(path); err != nil {
			return nil, err
		}
	case errors.Is(err, os.ErrNotExist):
		return nil, fmt.Errorf("vault: master key %s is missing but %d secret key id(s) are in use; restore it from the key backup (dba-controller -restore-keys)", path, len(inUse))
	case err != nil:
		return nil, err
	}
	if len(key) != keyLen {
		return nil, fmt.Errorf("vault: %s must hold %d bytes, has %d", path, keyLen, len(key))
	}
	id := KeyID(key)
	for _, u := range inUse {
		if u != id {
			return nil, fmt.Errorf("vault: secrets sealed with key %s cannot be opened with %s (key %s)", u, path, id)
		}
	}
	return &Vault{path: path, key: key, id: id}, nil
}

// finishRekey resolves an interrupted rekey: path.new is the new key, written before the
// secrets were rewrapped in one transaction. If the stored secrets use it, the rewrap
// committed and it becomes the key; otherwise it is discarded.
func finishRekey(path string, inUse []string) error {
	next, err := os.ReadFile(path + ".new")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if len(next) == keyLen && slices.Contains(inUse, KeyID(next)) {
		return replaceFile(path+".new", path)
	}
	return os.Remove(path + ".new")
}

func newKeyFile(path string) ([]byte, error) {
	key := make([]byte, keyLen)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o400)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, err
	}
	return key, f.Close()
}

// ID returns the current master key ID.
func (v *Vault) ID() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.id
}

// Path returns the master key file.
func (v *Vault) Path() string { return v.path }

// Seal encrypts plaintext under a fresh DEK. aad binds the ciphertext to its owner, name and
// version, so a row copied onto another secret does not decrypt.
func (v *Vault) Seal(aad, plaintext []byte) (keyID string, wrapped, ciphertext []byte, err error) {
	dek := make([]byte, keyLen)
	if _, err := rand.Read(dek); err != nil {
		return "", nil, nil, err
	}
	if ciphertext, err = gcmSeal(dek, plaintext, aad); err != nil {
		return "", nil, nil, err
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	if wrapped, err = gcmSeal(v.key, dek, aad); err != nil {
		return "", nil, nil, err
	}
	return v.id, wrapped, ciphertext, nil
}

// Open decrypts what Seal produced.
func (v *Vault) Open(keyID string, aad, wrapped, ciphertext []byte) ([]byte, error) {
	v.mu.RLock()
	key, id := v.key, v.id
	v.mu.RUnlock()
	if keyID != id {
		return nil, fmt.Errorf("%w: sealed with key %s, current key is %s", ErrWrongKey, keyID, id)
	}
	dek, err := gcmOpen(key, wrapped, aad)
	if err != nil {
		return nil, err
	}
	return gcmOpen(dek, ciphertext, aad)
}

// Rekey is a master key replacement in progress, created by BeginRekey.
type Rekey struct {
	v      *Vault
	newKey []byte
	NewID  string
}

// BeginRekey writes a new master key to path.new. Rewrap every secret with Rewrap in one
// transaction, then call Commit. If the process dies before Commit, Open decides from the
// stored key IDs whether the new key was adopted.
func (v *Vault) BeginRekey() (*Rekey, error) {
	_ = os.Remove(v.path + ".new")
	key, err := newKeyFile(v.path + ".new")
	if err != nil {
		return nil, err
	}
	return &Rekey{v: v, newKey: key, NewID: KeyID(key)}, nil
}

// Rewrap re-encrypts one wrapped DEK under the new key. The secret's ciphertext is unchanged.
func (r *Rekey) Rewrap(keyID string, aad, wrapped []byte) ([]byte, error) {
	r.v.mu.RLock()
	old, id := r.v.key, r.v.id
	r.v.mu.RUnlock()
	if keyID != id {
		return nil, fmt.Errorf("%w: sealed with key %s, current key is %s", ErrWrongKey, keyID, id)
	}
	dek, err := gcmOpen(old, wrapped, aad)
	if err != nil {
		return nil, err
	}
	return gcmSeal(r.newKey, dek, aad)
}

// Commit makes the new key current, on disk and in memory.
func (r *Rekey) Commit() error {
	if err := replaceFile(r.v.path+".new", r.v.path); err != nil {
		return err
	}
	r.v.mu.Lock()
	r.v.key, r.v.id = r.newKey, r.NewID
	r.v.mu.Unlock()
	return nil
}

// Abort discards the new key; call it when the rewrap transaction failed.
func (r *Rekey) Abort() { _ = os.Remove(r.v.path + ".new") }

func gcmSeal(key, plaintext, aad []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, g.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return g.Seal(nonce, nonce, plaintext, aad), nil
}

func gcmOpen(key, sealed, aad []byte) ([]byte, error) {
	g, err := newGCM(key)
	if err != nil {
		return nil, err
	}
	if len(sealed) < g.NonceSize() {
		return nil, ErrWrongKey
	}
	out, err := g.Open(nil, sealed[:g.NonceSize()], sealed[g.NonceSize():], aad)
	if err != nil {
		return nil, ErrWrongKey
	}
	return out, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(b)
}

// replaceFile renames src over dst. dst is made writable first: Windows refuses to replace
// a read-only file, and the key file is 0400.
func replaceFile(src, dst string) error {
	_ = os.Chmod(dst, 0o600)
	return os.Rename(src, dst)
}

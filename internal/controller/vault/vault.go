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

// ErrSealed means the controller started in sealed mode and nobody has unsealed it yet
// (docs/credential-reset.md 4).
var ErrSealed = errors.New("vault sealed: run dbactl vault unseal")

// SealedSuffix is appended to the master key path for the passphrase-encrypted key.
const SealedSuffix = ".sealed"

// Vault holds the master key. In sealed mode the key lives only in path.sealed, encrypted
// with an operator passphrase, and key is nil until Unseal.
type Vault struct {
	path   string
	mu     sync.RWMutex
	key    []byte
	id     string
	sealed bool     // the key file on disk is path.sealed (mode), not whether key is loaded
	inUse  []string // key IDs of stored secrets when opened, checked by Unseal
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
//
// With only path.sealed on disk the vault opens sealed: Seal and Open fail with ErrSealed
// until Unseal.
func Open(path string, inUse []string) (*Vault, error) {
	if err := finishRekey(path, inUse); err != nil {
		return nil, err
	}
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if _, serr := os.Stat(path + SealedSuffix); serr == nil {
			return &Vault{path: path, sealed: true, inUse: inUse}, nil
		}
	}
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
	return &Vault{path: path, key: key, id: id, inUse: inUse}, nil
}

// Sealed reports whether the key is not loaded (sealed mode, before Unseal).
func (v *Vault) Sealed() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.key == nil
}

// SealedMode reports whether the key is kept only passphrase-encrypted on disk.
func (v *Vault) SealedMode() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.sealed
}

// Unseal loads the key from path.sealed with the passphrase. The key must open the secrets
// stored when the vault was opened.
func (v *Vault) Unseal(passphrase string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.key != nil {
		return nil
	}
	b, err := os.ReadFile(v.path + SealedSuffix)
	if err != nil {
		return err
	}
	key, err := decryptKey(b, passphrase)
	if err != nil {
		return err
	}
	id := KeyID(key)
	for _, u := range v.inUse {
		if u != id {
			return fmt.Errorf("vault: the sealed key (%s) cannot open secrets sealed with key %s", id, u)
		}
	}
	v.key, v.id = key, id
	return nil
}

// SealWith turns sealed mode on: the key is written to path.sealed encrypted with the
// passphrase and path is removed. The running vault stays unsealed.
func (v *Vault) SealWith(passphrase string, workFactor int) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.key == nil {
		return ErrSealed
	}
	b, err := encryptKey(v.key, passphrase, workFactor)
	if err != nil {
		return err
	}
	if err := writeKey(v.path+SealedSuffix, b); err != nil {
		return err
	}
	if err := os.Remove(v.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	v.sealed = true
	return nil
}

// DisableSeal turns sealed mode off: the key is written to path again (the controller opens
// it by itself on the next start) and path.sealed is removed.
func (v *Vault) DisableSeal() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.key == nil {
		return ErrSealed
	}
	_ = os.Remove(v.path + ".tmp")
	if err := writeKey(v.path+".tmp", v.key); err != nil {
		return err
	}
	if err := replaceFile(v.path+".tmp", v.path); err != nil {
		return err
	}
	if err := os.Remove(v.path + SealedSuffix); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	v.sealed = false
	return nil
}

// Key returns a copy of the master key for a key backup.
func (v *Vault) Key() ([]byte, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	if v.key == nil {
		return nil, ErrSealed
	}
	return slices.Clone(v.key), nil
}

// writeKey writes a new 0400 file (its directory 0700) and syncs it.
func writeKey(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	_ = os.Chmod(path, 0o600)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o400)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, 0o400)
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
	if v.key == nil {
		return "", nil, nil, ErrSealed
	}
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
	if key == nil {
		return nil, ErrSealed
	}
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
//
// Sealed mode refuses it: the new key would be written to disk without the passphrase.
func (v *Vault) BeginRekey() (*Rekey, error) {
	v.mu.RLock()
	sealed, loaded := v.sealed, v.key != nil
	v.mu.RUnlock()
	if !loaded {
		return nil, ErrSealed
	}
	if sealed {
		return nil, errors.New("vault: rekey is refused in sealed mode: run dbactl vault seal --disable, rekey, then seal again")
	}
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

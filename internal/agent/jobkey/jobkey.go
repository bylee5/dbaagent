// Package jobkey keeps the agent's age key for secrets an operator hands to one job, such as
// the administrator login mssql_adopt uses once (docs/windows-mssql.md 5.1). The public half is
// in the inventory; dbactl encrypts to it, so the controller stores only ciphertext and the
// value is never escrowed. The controller also seals its own vault secrets to it for one job,
// such as the replication password (docs/ha.md 6).
package jobkey

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"filippo.io/age"
	"filippo.io/age/armor"

	"github.com/bylee5/dbaagent/internal/agent/secfile"
)

// File is the key's name in the state directory.
const File = "job-key.age"

// Key is the agent's job key.
type Key struct{ id *age.X25519Identity }

// Load reads the key from stateDir, creating it on first use.
func Load(stateDir string) (*Key, error) {
	p := filepath.Join(stateDir, File)
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		id, err := age.GenerateX25519Identity()
		if err != nil {
			return nil, err
		}
		if err := secfile.WriteFile(p, []byte(id.String()+"\n")); err != nil {
			return nil, err
		}
		return &Key{id: id}, nil
	}
	if err != nil {
		return nil, err
	}
	id, err := age.ParseX25519Identity(strings.TrimSpace(string(b)))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return &Key{id: id}, nil
}

// Recipient is the public key (age1…) reported in the inventory.
func (k *Key) Recipient() string { return k.id.Recipient().String() }

// Open decrypts an armored message sealed with Seal.
func (k *Key) Open(armored string) ([]byte, error) {
	r, err := age.Decrypt(armor.NewReader(strings.NewReader(armored)), k.id)
	if err != nil {
		return nil, fmt.Errorf("job secret: %w", err)
	}
	return io.ReadAll(r)
}

// Seal encrypts data to an agent's recipient (dbactl, the controller).
func Seal(recipient string, data []byte) (string, error) {
	rc, err := age.ParseX25519Recipient(recipient)
	if err != nil {
		return "", fmt.Errorf("agent job key: %w", err)
	}
	var buf bytes.Buffer
	a := armor.NewWriter(&buf)
	w, err := age.Encrypt(a, rc)
	if err != nil {
		return "", err
	}
	if _, err := w.Write(data); err != nil {
		return "", err
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	if err := a.Close(); err != nil {
		return "", err
	}
	return buf.String(), nil
}

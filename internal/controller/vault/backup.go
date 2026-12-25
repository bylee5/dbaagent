package vault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"
)

// BackupFile is one file of a key backup.
type BackupFile struct {
	Path string      `json:"path"`
	Mode os.FileMode `json:"mode"`
	Data []byte      `json:"data"`
}

type bundle struct {
	CreatedAt time.Time    `json:"created_at"`
	Files     []BackupFile `json:"files"`
}

// MinPassphrase is the shortest passphrase accepted for a key backup.
const MinPassphrase = 16

// Export reads paths (the master key, the CA key and certificate, the metadata DB
// credentials) and encrypts them with passphrase (age, scrypt). The metadata DB backup
// cannot decrypt the escrow without this bundle (DESIGN 3.5.5).
//
// extra are files given by content (the master key from memory).
func Export(paths []string, passphrase string, workFactor int, extra ...BackupFile) ([]byte, error) {
	if len(passphrase) < MinPassphrase {
		return nil, fmt.Errorf("passphrase must be at least %d characters", MinPassphrase)
	}
	b := bundle{CreatedAt: time.Now().UTC(), Files: extra}
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		b.Files = append(b.Files, BackupFile{Path: p, Mode: st.Mode().Perm(), Data: data})
	}
	plain, err := json.Marshal(b)
	if err != nil {
		return nil, err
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
	if _, err := w.Write(plain); err != nil {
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

// Restore decrypts a key backup and writes its files under root (use "/" for their
// original paths). Existing files are not overwritten unless force is set. Each file gets the
// owner of the directory it is written into (on a rebuilt controller: dba-controller).
func Restore(backup []byte, passphrase, root string, force bool) ([]BackupFile, error) {
	id, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return nil, err
	}
	r, err := age.Decrypt(armor.NewReader(bytes.NewReader(backup)), id)
	if err != nil {
		return nil, fmt.Errorf("decrypting key backup: %w", err)
	}
	plain, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var b bundle
	if err := json.Unmarshal(plain, &b); err != nil {
		return nil, err
	}
	for _, f := range b.Files {
		dst := filepath.Join(root, strings.TrimPrefix(f.Path, filepath.VolumeName(f.Path)))
		if _, err := os.Stat(dst); err == nil && !force {
			return nil, fmt.Errorf("%s exists; move it away or use -force", dst)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	for _, f := range b.Files {
		dst := filepath.Join(root, strings.TrimPrefix(f.Path, filepath.VolumeName(f.Path)))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return nil, err
		}
		_ = os.Chmod(dst, 0o600) // a 0400 file must be writable to be replaced in place
		if err := os.WriteFile(dst, f.Data, f.Mode); err != nil {
			return nil, err
		}
		if err := ownLikeDir(dst); err != nil {
			return nil, err
		}
		if err := os.Chmod(dst, f.Mode); err != nil {
			return nil, err
		}
	}
	return b.Files, nil
}

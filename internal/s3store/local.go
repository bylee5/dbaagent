package s3store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// A local store keeps objects as files under one directory: the key backups/x/y is the file
// <dir>/backups/x/y (docs/backup-redesign.md 8). Only the agent uses it, for backups kept on the
// server itself.

// NewLocal is a store of the files under dir (created when missing).
func NewLocal(dir string) (*Store, error) {
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("local backup path %q must be absolute", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{local: filepath.Clean(dir)}, nil
}

// Local reports whether the store is a local directory.
func (s *Store) Local() bool { return s.local != "" }

// Dir is the directory of a local store.
func (s *Store) Dir() string { return s.local }

// Path is the file of key in a local store (tools that write themselves, like mysqlsh, are
// given it).
func (s *Store) Path(key string) string { return filepath.Join(s.local, filepath.FromSlash(key)) }

func (s *Store) file(key string) (string, error) {
	clean := path.Clean("/" + key)
	if key == "" || strings.Contains(key, "\\") || clean != "/"+strings.TrimSuffix(key, "/") {
		return "", fmt.Errorf("invalid key %q", key)
	}
	return s.Path(key), nil
}

func (s *Store) localPut(key string, r io.Reader) error {
	f, err := s.file(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		return err
	}
	tmp := f + ".part"
	w, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(w, r); err != nil {
		w.Close()
		return fmt.Errorf("write %s: %w", f, err)
	}
	if err := w.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, f)
}

func (s *Store) localOpen(key string) (io.ReadCloser, error) {
	f, err := s.file(key)
	if err != nil {
		return nil, err
	}
	r, err := os.Open(f)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return r, err
}

func (s *Store) localGet(key string) ([]byte, error) {
	r, err := s.localOpen(key)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var b bytes.Buffer
	_, err = io.Copy(&b, r)
	return b.Bytes(), err
}

// localList walks the directory of prefix (keys are compared as strings, like S3).
func (s *Store) localList(prefix string) ([]Object, error) {
	start := s.local
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		start = s.Path(prefix[:i])
	}
	var out []Object
	err := filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() || strings.HasSuffix(p, ".part") {
			return nil
		}
		rel, err := filepath.Rel(s.local, p)
		if err != nil {
			return err
		}
		key := filepath.ToSlash(rel)
		if !strings.HasPrefix(key, prefix) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, Object{Key: key, Size: info.Size(), LastModified: info.ModTime().UTC(),
			ETag: fmt.Sprintf(`"%x-%x"`, info.ModTime().UnixNano(), info.Size())})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, err
}

func (s *Store) localListPage(prefix, startAfter string) ([]Object, string, error) {
	all, err := s.localList(prefix)
	if err != nil {
		return nil, "", err
	}
	i := sort.Search(len(all), func(i int) bool { return all[i].Key > startAfter })
	all = all[i:]
	if len(all) > 1000 {
		return all[:1000], all[999].Key, nil
	}
	return all, "", nil
}

func (s *Store) localPrefixes(prefix string) ([]string, error) {
	all, err := s.localList(prefix)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []string
	for _, o := range all {
		rest := strings.TrimPrefix(o.Key, prefix)
		if i := strings.Index(rest, "/"); i >= 0 {
			p := prefix + rest[:i+1]
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out, nil
}

// localDelete removes the files and the directories left empty up to the store's directory.
func (s *Store) localDelete(keys []string) error {
	for _, k := range keys {
		f, err := s.file(k)
		if err != nil {
			return err
		}
		if err := os.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		for d := filepath.Dir(f); d != s.local && strings.HasPrefix(d, s.local); d = filepath.Dir(d) {
			if os.Remove(d) != nil { // not empty
				break
			}
		}
	}
	return nil
}

// Copy copies the objects under prefix from one store to another (a local backup to S3,
// docs/backup-redesign.md 8.1), manifest.json last so that a half copy is never restored.
func Copy(ctx context.Context, from, to *Store, prefix string) (int64, error) {
	objs, err := from.List(ctx, prefix)
	if err != nil {
		return 0, err
	}
	sort.SliceStable(objs, func(i, j int) bool {
		return path.Base(objs[i].Key) != "manifest.json" && path.Base(objs[j].Key) == "manifest.json"
	})
	var n int64
	for _, o := range objs {
		r, err := from.Open(ctx, o.Key)
		if err != nil {
			return n, err
		}
		err = to.Put(ctx, o.Key, r)
		r.Close()
		if err != nil {
			return n, err
		}
		n += o.Size
	}
	return n, nil
}

// FreeBytes is the free space of the file system of a local store's directory.
func (s *Store) FreeBytes() (int64, error) { return freeBytes(s.local) }

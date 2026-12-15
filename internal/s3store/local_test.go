package s3store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalStore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := NewLocal(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !s.Local() || s.Dir() != filepath.Clean(dir) {
		t.Fatalf("local %v dir %q", s.Local(), s.Dir())
	}
	if _, err := NewLocal("relative/dir"); err == nil {
		t.Fatal("relative dir accepted")
	}
	for _, k := range []string{"backups/a/1/data.zst", "backups/a/1/manifest.json", "backups/a/2/manifest.json", "backups/b/1/manifest.json"} {
		if err := s.PutBytes(ctx, k, []byte(k)); err != nil {
			t.Fatal(err)
		}
	}
	for _, bad := range []string{"../x", "/abs", "a/../../x", "a\\b", ""} {
		if err := s.PutBytes(ctx, bad, nil); err == nil {
			t.Errorf("key %q accepted", bad)
		}
	}
	b, err := s.Get(ctx, "backups/a/1/manifest.json")
	if err != nil || string(b) != "backups/a/1/manifest.json" {
		t.Fatalf("get %q %v", b, err)
	}
	if _, err := s.Get(ctx, "backups/none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	objs, err := s.List(ctx, "backups/a/")
	if err != nil || len(objs) != 3 || objs[0].Key != "backups/a/1/data.zst" {
		t.Fatalf("list %+v %v", objs, err)
	}
	if objs, _ := s.List(ctx, "backups/a/1/man"); len(objs) != 1 {
		t.Fatalf("partial prefix %+v", objs)
	}
	if objs, _ := s.List(ctx, "nothing/"); len(objs) != 0 {
		t.Fatalf("empty %+v", objs)
	}
	p, err := s.Prefixes(ctx, "backups/")
	if err != nil || strings.Join(p, ",") != "backups/a/,backups/b/" {
		t.Fatalf("prefixes %v %v", p, err)
	}
	page, next, err := s.ListPage(ctx, "backups/", "backups/a/1/manifest.json")
	if err != nil || len(page) != 2 || next != "" {
		t.Fatalf("page %+v %q %v", page, next, err)
	}
	var w bytes.Buffer
	if err := s.Download(ctx, "backups/b/1/manifest.json", &w); err != nil || w.String() != "backups/b/1/manifest.json" {
		t.Fatalf("download %q %v", w.String(), err)
	}
	if _, err := s.Presign(ctx, "backups/b/1/manifest.json", 0); err == nil {
		t.Fatal("presign on a local store")
	}

	to, _ := NewLocal(t.TempDir())
	n, err := Copy(ctx, s, to, "backups/a/1/")
	if err != nil || n != int64(len("backups/a/1/data.zst")+len("backups/a/1/manifest.json")) {
		t.Fatalf("copy %d %v", n, err)
	}
	if b, _ := to.Get(ctx, "backups/a/1/data.zst"); string(b) != "backups/a/1/data.zst" {
		t.Fatalf("copied %q", b)
	}

	if err := s.Delete(ctx, []string{"backups/a/1/data.zst", "backups/a/1/manifest.json", "backups/none"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups", "a", "1")); !os.IsNotExist(err) {
		t.Fatalf("empty dir left: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups", "a", "2")); err != nil {
		t.Fatalf("sibling gone: %v", err)
	}
	if free, err := s.FreeBytes(); err != nil || free <= 0 {
		t.Fatalf("free %d %v", free, err)
	}
}

func TestConfigPrefix(t *testing.T) {
	for _, c := range []struct {
		cfg Config
		ok  bool
	}{
		{Config{Bucket: "b", Region: "r"}, true},
		{Config{Bucket: "b", Region: "r", Prefix: "team/"}, true},
		{Config{Bucket: "b", Region: "r", Prefix: "team"}, false},
		{Config{Bucket: "b", Region: "r", Prefix: "/team/"}, false},
		{Config{Bucket: "b", Region: "r", SSE: "aws:kms", KMSKey: "k"}, true},
		{Config{Bucket: "b", Region: "r", KMSKey: "k"}, false},
		{Config{Bucket: "b", Region: "r", SSE: "gzip"}, false},
	} {
		if err := c.cfg.Validate(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.cfg, err)
		}
	}
}

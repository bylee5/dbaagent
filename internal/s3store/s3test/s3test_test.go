package s3test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/s3store"
)

func TestServer(t *testing.T) {
	s := New(t)
	st := s.Store(t, "b")
	ctx := context.Background()
	if err := st.Put(ctx, "a/x.json", strings.NewReader(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if b, err := st.Get(ctx, "a/x.json"); err != nil || string(b) != `{"x":1}` {
		t.Fatalf("%q %v", b, err)
	}
	if _, err := st.Get(ctx, "a/none"); !errors.Is(err, s3store.ErrNotFound) {
		t.Fatal(err)
	}
	for i := range 1200 {
		s.Put("b", fmt.Sprintf("a/d/%04d", i), []byte("v"), s.Now())
	}
	objs, err := st.List(ctx, "a/")
	if err != nil || len(objs) != 1201 {
		t.Fatalf("%d %v", len(objs), err)
	}
	pre, err := st.Prefixes(ctx, "a/")
	if err != nil || len(pre) != 1 || pre[0] != "a/d/" {
		t.Fatalf("%v %v", pre, err)
	}
	if err := st.Delete(ctx, []string{"a/x.json", "a/d/0000"}); err != nil {
		t.Fatal(err)
	}
	if got := s.Keys("b", "a/"); len(got) != 1199 || got[0] != "a/d/0001" {
		t.Fatalf("%d %v", len(got), got[:1])
	}
	var buf bytes.Buffer
	if err := st.Download(ctx, "a/d/0001", &buf); err != nil || buf.String() != "v" {
		t.Fatal(buf.String(), err)
	}
}

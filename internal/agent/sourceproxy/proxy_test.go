package sourceproxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

const allowed = "backups/prod/db1/mysql/"

// fakeUp is the controller: it lists and "presigns" objects of a fake S3 under allowed only,
// pages its listing like the real one and counts the URLs it gave out.
type fakeUp struct {
	s3   string
	objs map[string][]byte
	urls int
}

func (f *fakeUp) check(key string) error {
	if !strings.HasPrefix(key, allowed) {
		return &client.StatusError{Code: http.StatusForbidden, Msg: "job j1 may read " + allowed + " only"}
	}
	return nil
}

func (f *fakeUp) SourceObjects(_ context.Context, jobID, prefix string) ([]api.SourceObject, error) {
	if err := f.check(prefix); err != nil {
		return nil, err
	}
	var out []api.SourceObject
	for k, v := range f.objs {
		if strings.HasPrefix(k, prefix) {
			out = append(out, api.SourceObject{Key: k, Size: int64(len(v)), LastModified: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

func (f *fakeUp) SourceURL(_ context.Context, jobID, key string) (api.SourceURL, error) {
	if err := f.check(key); err != nil {
		return api.SourceURL{}, err
	}
	f.urls++
	return api.SourceURL{URL: f.s3 + "/signed/" + key + "?X-Amz-Signature=x", Expires: time.Now().Add(time.Hour)}, nil
}

func setup(t *testing.T) (*fakeUp, *Proxy) {
	t.Helper()
	up := &fakeUp{objs: map[string][]byte{}}
	for i := range 1500 { // more than one page of 1000
		up.objs[fmt.Sprintf(allowed+"full/B1/data/chunk%05d.zst", i)] = []byte(fmt.Sprint(i))
	}
	up.objs[allowed+"full/B1/manifest.json"] = []byte(`{"backup_id":"B1"}`)
	up.objs[allowed+"full/B2/manifest.json"] = []byte(`{"backup_id":"B2"}`)
	up.objs[allowed+"binlog/u1/mysql-bin.000001"] = bytes.Repeat([]byte("0123456789"), 1000)
	up.objs[allowed+"full/B1/empty"] = nil
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Query().Get("X-Amz-Signature") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		key := strings.TrimPrefix(r.URL.Path, "/signed/")
		b, ok := up.objs[key]
		if !ok {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`)
			return
		}
		w.Header().Set("ETag", `"e"`)
		http.ServeContent(w, r, "", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), bytes.NewReader(b))
	}))
	t.Cleanup(s3.Close)
	up.s3 = s3.URL
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p, err := Start(ctx, up, "dba-backups", "ap-northeast-2")
	if err != nil {
		t.Fatal(err)
	}
	return up, p
}

func TestProxyThroughS3Client(t *testing.T) {
	up, p := setup(t)
	ctx := context.Background()
	acc, release := p.Grant("j1")
	st, err := acc.Store(ctx)
	if err != nil {
		t.Fatal(err)
	}

	b, err := st.Get(ctx, allowed+"full/B1/manifest.json")
	if err != nil || string(b) != `{"backup_id":"B1"}` {
		t.Fatalf("get: %q %v", b, err)
	}
	var buf bytes.Buffer
	if err := st.Download(ctx, allowed+"binlog/u1/mysql-bin.000001", &buf); err != nil || buf.Len() != 10000 {
		t.Fatalf("download: %d %v", buf.Len(), err)
	}
	if _, err := st.Get(ctx, allowed+"full/B9/manifest.json"); !errors.Is(err, s3store.ErrNotFound) {
		t.Fatalf("a missing key must be ErrNotFound: %v", err)
	}
	if b, err := st.Get(ctx, allowed+"full/B1/empty"); err != nil || len(b) != 0 {
		t.Fatalf("empty object: %q %v", b, err)
	}

	objs, err := st.List(ctx, allowed+"full/B1/data/")
	if err != nil || len(objs) != 1500 {
		t.Fatalf("list across pages: %d %v", len(objs), err)
	}
	for i, o := range objs {
		if want := fmt.Sprintf(allowed+"full/B1/data/chunk%05d.zst", i); o.Key != want || o.Size != int64(len(fmt.Sprint(i))) {
			t.Fatalf("object %d: %+v, want %s", i, o, want)
		}
	}
	pre, err := st.Prefixes(ctx, allowed+"full/")
	if err != nil || strings.Join(pre, ",") != allowed+"full/B1/,"+allowed+"full/B2/" {
		t.Fatalf("prefixes: %v %v", pre, err)
	}

	// outside the job's prefix: the controller refuses, the client sees AccessDenied
	if _, err := st.Get(ctx, "backups/prod/db2/mysql/full/B1/manifest.json"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("another host's backup: %v", err)
	}
	if _, err := st.List(ctx, "backups/"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("listing outside the prefix: %v", err)
	}

	n := up.urls
	release()
	if _, err := st.Get(ctx, allowed+"full/B1/manifest.json"); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("after release: %v", err)
	}
	if up.urls != n {
		t.Fatal("a released key must not reach the controller")
	}
}

func TestProxyRaw(t *testing.T) {
	_, p := setup(t)
	acc, release := p.Grant("j1")
	defer release()
	do := func(method, path, rng, ak string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(method, p.Endpoint()+path, nil)
		req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+ak+"/20261201/ap-northeast-2/s3/aws4_request, SignedHeaders=host, Signature=x")
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	body := func(r *http.Response) string { b, _ := io.ReadAll(r.Body); return string(b) }

	key := "/dba-backups/" + allowed + "binlog/u1/mysql-bin.000001"
	if r := do(http.MethodHead, key, "", acc.AccessKey); r.StatusCode != 200 || r.ContentLength != 10000 || r.Header.Get("ETag") != `"e"` {
		t.Fatalf("HEAD: %d %d %v", r.StatusCode, r.ContentLength, r.Header)
	}
	if r := do(http.MethodHead, "/dba-backups/"+allowed+"full/B1/empty", "", acc.AccessKey); r.StatusCode != 200 || r.ContentLength != 0 {
		t.Fatalf("HEAD of an empty object: %d %d", r.StatusCode, r.ContentLength)
	}
	if r := do(http.MethodHead, "/dba-backups/"+allowed+"nope", "", acc.AccessKey); r.StatusCode != 404 {
		t.Fatalf("HEAD of a missing object: %d", r.StatusCode)
	}
	if r := do(http.MethodGet, key, "bytes=10-14", acc.AccessKey); r.StatusCode != 206 || body(r) != "01234" || r.Header.Get("Content-Range") != "bytes 10-14/10000" {
		t.Fatalf("range: %d %v", r.StatusCode, r.Header)
	}
	// ListObjects v1 with a delimiter and a marker in the middle of a rolled-up prefix
	r := do(http.MethodGet, "/dba-backups/?prefix="+allowed+"&delimiter=/&max-keys=1", "", acc.AccessKey)
	if b := body(r); r.StatusCode != 200 || !strings.Contains(b, "<Prefix>"+allowed+"binlog/</Prefix>") || !strings.Contains(b, "<IsTruncated>true</IsTruncated>") {
		t.Fatalf("list v1 page 1: %d %s", r.StatusCode, b)
	}
	r = do(http.MethodGet, "/dba-backups/?prefix="+allowed+"&delimiter=/&marker="+allowed+"binlog/u1/mysql-bin.000001", "", acc.AccessKey)
	if b := body(r); !strings.Contains(b, "<Prefix>"+allowed+"full/</Prefix>") || strings.Contains(b, "binlog/</Prefix>") || !strings.Contains(b, "<IsTruncated>false</IsTruncated>") {
		t.Fatalf("list v1 page 2: %s", b)
	}
	// v2: a rolled-up prefix is not repeated on the next page
	r = do(http.MethodGet, "/dba-backups/?list-type=2&prefix="+allowed+"full/B1/&delimiter=/&max-keys=1", "", acc.AccessKey)
	b := body(r)
	if !strings.Contains(b, "<Prefix>"+allowed+"full/B1/data/</Prefix>") || !strings.Contains(b, "<KeyCount>1</KeyCount>") {
		t.Fatalf("list v2 page 1: %s", b)
	}
	tok := b[strings.Index(b, "<NextContinuationToken>")+len("<NextContinuationToken>"):]
	tok = tok[:strings.Index(tok, "<")]
	r = do(http.MethodGet, "/dba-backups/?list-type=2&prefix="+allowed+"full/B1/&delimiter=/&continuation-token="+tok, "", acc.AccessKey)
	if b := body(r); strings.Contains(b, "data/</Prefix>") || !strings.Contains(b, "<Key>"+allowed+"full/B1/empty</Key>") || !strings.Contains(b, "<Key>"+allowed+"full/B1/manifest.json</Key>") {
		t.Fatalf("list v2 page 2: %s", b)
	}

	for _, c := range []struct{ method, path, ak string }{
		{http.MethodGet, key, "AKIAWRONG"},
		{http.MethodGet, key, ""},
	} {
		if r := do(c.method, c.path, "", c.ak); r.StatusCode != 403 || !strings.Contains(body(r), "AccessDenied") {
			t.Errorf("%s %s with %q: %d", c.method, c.path, c.ak, r.StatusCode)
		}
	}
	if r := do(http.MethodPut, key, "", acc.AccessKey); r.StatusCode != 405 {
		t.Errorf("PUT: %d", r.StatusCode)
	}
	if r := do(http.MethodGet, "/other-bucket/x", "", acc.AccessKey); r.StatusCode != 404 {
		t.Errorf("another bucket: %d", r.StatusCode)
	}
}

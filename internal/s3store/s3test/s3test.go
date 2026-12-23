// Package s3test is an in-memory S3 for tests: path-style PUT, GET (with Range), HEAD, DELETE,
// ListObjectsV2 (prefix, delimiter, start-after, continuation) and DeleteObjects. It checks no
// signatures.
package s3test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/s3store"
)

// Server holds the objects of every bucket.
type Server struct {
	*httptest.Server
	mu   sync.Mutex
	objs map[string]object // "bucket/key"
	Now  func() time.Time
}

type object struct {
	data []byte
	mod  time.Time
}

// New starts a server, closed when the test ends.
func New(t testing.TB) *Server {
	s := &Server{objs: map[string]object{}, Now: time.Now}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

// Store opens bucket on the server with fixed keys.
func (s *Server) Store(t testing.TB, bucket string) *s3store.Store {
	t.Helper()
	st, err := s3store.New(context.Background(), s3store.Config{Bucket: bucket, Region: "us-east-1", Endpoint: s.URL},
		s3store.WithKeys("test", "test"))
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// Keys lists the keys of bucket under prefix, sorted.
func (s *Server) Keys(bucket, prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.objs {
		if b, key, _ := strings.Cut(k, "/"); b == bucket && strings.HasPrefix(key, prefix) {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// Get returns an object's content.
func (s *Server) Get(bucket, key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objs[bucket+"/"+key]
	return o.data, ok
}

// Put stores an object directly, with its LastModified.
func (s *Server) Put(bucket, key string, data []byte, mod time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objs[bucket+"/"+key] = object{data: data, mod: mod}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodPost && q.Has("delete"):
		s.deleteObjects(w, r, bucket)
	case key == "" && r.Method == http.MethodGet:
		s.list(w, q, bucket)
	case r.Method == http.MethodPut && key != "":
		body, err := readBody(r)
		if err != nil {
			s3err(w, http.StatusBadRequest, "InvalidRequest", err.Error())
			return
		}
		s.Put(bucket, key, body, s.Now().UTC())
		w.Header().Set("ETag", `"x"`)
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && key != "":
		s.mu.Lock()
		o, ok := s.objs[bucket+"/"+key]
		s.mu.Unlock()
		if !ok {
			s3err(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist.")
			return
		}
		w.Header().Set("ETag", `"x"`)
		http.ServeContent(w, r, "", o.mod, bytes.NewReader(o.data))
	case r.Method == http.MethodDelete && key != "":
		s.mu.Lock()
		delete(s.objs, bucket+"/"+key)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	default:
		s3err(w, http.StatusNotImplemented, "NotImplemented", r.Method+" "+r.URL.String())
	}
}

// readBody reads a PUT body, decoding aws-chunked (streaming signatures, trailing checksums).
func readBody(r *http.Request) ([]byte, error) {
	chunked := strings.Contains(r.Header.Get("Content-Encoding"), "aws-chunked") ||
		strings.HasPrefix(r.Header.Get("X-Amz-Content-Sha256"), "STREAMING-")
	if !chunked {
		return io.ReadAll(r.Body)
	}
	var out bytes.Buffer
	br := bufio.NewReader(r.Body)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("aws-chunked header: %w", err)
		}
		sizeHex, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		n, err := strconv.ParseInt(sizeHex, 16, 64)
		if err != nil {
			return nil, fmt.Errorf("aws-chunked size %q", line)
		}
		if n == 0 {
			return out.Bytes(), nil // trailers follow; not checked
		}
		if _, err := io.CopyN(&out, br, n); err != nil {
			return nil, err
		}
		if _, err := br.ReadString('\n'); err != nil {
			return nil, err
		}
	}
}

// etag is the quoted MD5 of data, like S3 for a single-part upload.
func etag(data []byte) string {
	sum := md5.Sum(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`
}

type listResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	Name                  string
	Prefix                string
	KeyCount              int
	MaxKeys               int
	IsTruncated           bool
	NextContinuationToken string `xml:",omitempty"`
	Contents              []struct {
		Key          string
		LastModified string
		ETag         string
		Size         int
	}
	CommonPrefixes []struct{ Prefix string }
}

func (s *Server) list(w http.ResponseWriter, q map[string][]string, bucket string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	prefix, delim, after := get("prefix"), get("delimiter"), get("start-after")
	if t := get("continuation-token"); t != "" {
		b, _ := hex.DecodeString(t)
		after = string(b)
	}
	max := 1000
	if v, err := strconv.Atoi(get("max-keys")); err == nil && v > 0 && v < max {
		max = v
	}
	s.mu.Lock()
	type kv struct {
		key string
		o   object
	}
	var all []kv
	for k, o := range s.objs {
		if b, key, _ := strings.Cut(k, "/"); b == bucket && strings.HasPrefix(key, prefix) {
			all = append(all, kv{key, o})
		}
	}
	s.mu.Unlock()
	sort.Slice(all, func(i, j int) bool { return all[i].key < all[j].key })
	res := listResult{Name: bucket, Prefix: prefix, MaxKeys: max}
	seen := map[string]bool{}
	last := ""
	for _, e := range all {
		if e.key <= after {
			continue
		}
		cp := ""
		if delim != "" {
			if i := strings.Index(e.key[len(prefix):], delim); i >= 0 {
				cp = e.key[:len(prefix)+i+len(delim)]
			}
		}
		if cp != "" && (seen[cp] || strings.HasPrefix(after, cp)) {
			last = e.key
			continue
		}
		if res.KeyCount == max {
			res.IsTruncated = true
			res.NextContinuationToken = hex.EncodeToString([]byte(last))
			break
		}
		if cp != "" {
			seen[cp] = true
			res.CommonPrefixes = append(res.CommonPrefixes, struct{ Prefix string }{cp})
		} else {
			res.Contents = append(res.Contents, struct {
				Key          string
				LastModified string
				ETag         string
				Size         int
			}{e.key, e.o.mod.UTC().Format("2006-01-02T15:04:05.000Z"), etag(e.o.data), len(e.o.data)})
		}
		last = e.key
		res.KeyCount++
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(res)
}

func (s *Server) deleteObjects(w http.ResponseWriter, r *http.Request, bucket string) {
	var req struct {
		Objects []struct{ Key string } `xml:"Object"`
	}
	body, err := readBody(r)
	if err == nil {
		err = xml.Unmarshal(body, &req)
	}
	if err != nil {
		s3err(w, http.StatusBadRequest, "MalformedXML", err.Error())
		return
	}
	s.mu.Lock()
	for _, o := range req.Objects {
		delete(s.objs, bucket+"/"+o.Key)
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, xml.Header+`<DeleteResult></DeleteResult>`)
}

func s3err(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "%s<Error><Code>%s</Code><Message>%s</Message></Error>", xml.Header, code, msg)
}

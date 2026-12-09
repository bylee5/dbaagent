// Package sourceproxy lets a restore job read a backup of another env (DESIGN 3.4). The agent's
// role may only read its own env's prefix; the controller lists the source backup and presigns
// each object for an hour. This proxy, on 127.0.0.1, speaks the part of the S3 API that the
// restore tools use (GET and HEAD of an object, ListObjects v1 and v2), so mysqlsh
// (s3EndpointOverride) and the agent's own S3 client read through it unchanged. It asks for a
// fresh URL for every object it opens: a restore of a day never holds an expired URL.
//
// Requests must carry the access key of a job granted with Grant; anything else is refused.
package sourceproxy

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/client"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Upstream is the controller.
type Upstream interface {
	SourceObjects(ctx context.Context, jobID, prefix string) ([]api.SourceObject, error)
	SourceURL(ctx context.Context, jobID, key string) (api.SourceURL, error)
}

// Proxy serves one bucket on a loopback port.
type Proxy struct {
	up     Upstream
	bucket string
	region string
	addr   string
	http   *http.Client

	mu     sync.Mutex
	grants map[string]string // access key -> job id
}

// Start listens on 127.0.0.1 and serves until ctx ends.
func Start(ctx context.Context, up Upstream, bucket, region string) (*Proxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &Proxy{up: up, bucket: bucket, region: region, addr: ln.Addr().String(),
		http:   &http.Client{Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, ResponseHeaderTimeout: time.Minute}},
		grants: map[string]string{}}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	go func() { <-ctx.Done(); _ = srv.Close() }()
	return p, nil
}

// Endpoint is the proxy's URL (s3EndpointOverride, path-style).
func (p *Proxy) Endpoint() string { return "http://" + p.addr }

// Access is what a restore job uses to read its source through the proxy.
type Access struct {
	Config    s3store.Config
	AccessKey string
	SecretKey string
}

// Env is the environment that makes a tool (mysqlsh) sign with the job's key.
func (a Access) Env() []string {
	return []string{"AWS_ACCESS_KEY_ID=" + a.AccessKey, "AWS_SECRET_ACCESS_KEY=" + a.SecretKey, "AWS_SESSION_TOKEN="}
}

// Store opens the agent's S3 client on the proxy.
func (a Access) Store(ctx context.Context) (*s3store.Store, error) {
	return s3store.New(ctx, a.Config, s3store.WithKeys(a.AccessKey, a.SecretKey))
}

// Grant lets requests signed with the returned key read jobID's source until release.
func (p *Proxy) Grant(jobID string) (Access, func()) {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	ak := "DBA" + strings.ToUpper(hex.EncodeToString(b)) // the key is the credential: loopback only
	p.mu.Lock()
	p.grants[ak] = jobID
	p.mu.Unlock()
	acc := Access{Config: s3store.Config{Bucket: p.bucket, Region: p.region, Endpoint: p.Endpoint()},
		AccessKey: ak, SecretKey: "unused-" + hex.EncodeToString(b[:4])}
	return acc, func() {
		p.mu.Lock()
		delete(p.grants, ak)
		p.mu.Unlock()
	}
}

var credRe = regexp.MustCompile(`Credential=([^/,\s]+)/`)

func (p *Proxy) job(r *http.Request) (string, bool) {
	ak := ""
	if m := credRe.FindStringSubmatch(r.Header.Get("Authorization")); m != nil {
		ak = m[1]
	} else if c := r.URL.Query().Get("X-Amz-Credential"); c != "" {
		ak, _, _ = strings.Cut(c, "/")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	j, ok := p.grants[ak]
	return j, ok
}

// split returns the bucket and key of a path-style or virtual-hosted request.
func (p *Proxy) split(r *http.Request) (bucket, key string) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	host, _, _ := strings.Cut(r.Host, ":")
	if strings.HasPrefix(host, p.bucket+".") {
		return p.bucket, path
	}
	bucket, key, _ = strings.Cut(path, "/")
	return bucket, key
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	jobID, ok := p.job(r)
	if !ok {
		s3Err(w, http.StatusForbidden, "AccessDenied", "no restore job holds this key")
		return
	}
	bucket, key := p.split(r)
	if bucket != p.bucket {
		s3Err(w, http.StatusNotFound, "NoSuchBucket", "only "+p.bucket+" is served")
		return
	}
	switch {
	case key == "" && r.Method == http.MethodGet:
		p.list(w, r, jobID)
	case key != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		p.object(w, r, jobID, key)
	default:
		s3Err(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "read-only: "+r.Method)
	}
}

// upstreamErr maps a controller refusal to an S3 error.
func upstreamErr(w http.ResponseWriter, err error) {
	var se *client.StatusError
	if errors.As(err, &se) && se.Code == http.StatusForbidden {
		s3Err(w, http.StatusForbidden, "AccessDenied", err.Error())
		return
	}
	s3Err(w, http.StatusBadGateway, "InternalError", err.Error())
}

func (p *Proxy) object(w http.ResponseWriter, r *http.Request, jobID, key string) {
	u, err := p.up.SourceURL(r.Context(), jobID, key)
	if err != nil {
		upstreamErr(w, err)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, u.URL, nil)
	if err != nil {
		s3Err(w, http.StatusInternalServerError, "InternalError", err.Error())
		return
	}
	head := r.Method == http.MethodHead
	if head {
		// the URL is presigned for GET: one byte tells the size (Content-Range)
		req.Header.Set("Range", "bytes=0-0")
	} else if rg := r.Header.Get("Range"); rg != "" {
		req.Header.Set("Range", rg)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		s3Err(w, http.StatusBadGateway, "InternalError", err.Error())
		return
	}
	defer resp.Body.Close()
	for _, h := range []string{"ETag", "Last-Modified", "Content-Type", "Accept-Ranges"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if head {
		size, ok := totalSize(resp)
		if !ok {
			w.WriteHeader(resp.StatusCode) // 403, 404: HEAD has no body
			return
		}
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		return
	}
	for _, h := range []string{"Content-Length", "Content-Range"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

// totalSize reads an object's size from the answer to a one-byte range GET.
func totalSize(resp *http.Response) (int64, bool) {
	switch resp.StatusCode {
	case http.StatusOK:
		return resp.ContentLength, resp.ContentLength >= 0
	case http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable: // 416: an empty object
		cr := resp.Header.Get("Content-Range")
		if i := strings.LastIndex(cr, "/"); i >= 0 {
			n, err := strconv.ParseInt(cr[i+1:], 10, 64)
			return n, err == nil
		}
	}
	return 0, false
}

// list answers ListObjects (v1) and ListObjectsV2 from the controller's listing.
func (p *Proxy) list(w http.ResponseWriter, r *http.Request, jobID string) {
	q := r.URL.Query()
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	v2 := q.Get("list-type") == "2"
	after := q.Get("marker")
	if v2 {
		after = q.Get("start-after")
		if t := q.Get("continuation-token"); t != "" {
			if b, err := hex.DecodeString(t); err == nil {
				after = string(b)
			}
		}
	}
	max := 1000
	if v := q.Get("max-keys"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < max {
			max = n
		}
	}
	objs, err := p.up.SourceObjects(r.Context(), jobID, prefix)
	if err != nil {
		upstreamErr(w, err)
		return
	}
	sort.Slice(objs, func(i, k int) bool { return objs[i].Key < objs[k].Key })

	res := listResult{Name: p.bucket, Prefix: prefix, Delimiter: delim, MaxKeys: max}
	seen := map[string]bool{}
	last, n := "", 0
	for _, o := range objs {
		if o.Key <= after {
			continue
		}
		cp := ""
		if delim != "" && strings.HasPrefix(o.Key, prefix) {
			if i := strings.Index(o.Key[len(prefix):], delim); i >= 0 {
				cp = o.Key[:len(prefix)+i+len(delim)]
			}
		}
		if cp != "" && (seen[cp] || strings.HasPrefix(after, cp)) {
			last = o.Key // rolled up already, on this page or an earlier one
			continue
		}
		if n == max {
			res.IsTruncated = true
			break
		}
		if cp != "" {
			seen[cp] = true
			res.CommonPrefixes = append(res.CommonPrefixes, commonPrefix{Prefix: cp})
			last = o.Key
			n++
			continue
		}
		res.Contents = append(res.Contents, listEntry{Key: o.Key, Size: o.Size,
			LastModified: o.LastModified.UTC().Format("2006-01-02T15:04:05.000Z"), StorageClass: "STANDARD"})
		last = o.Key
		n++
	}
	if v2 {
		res.KeyCount = n
		res.ContinuationToken = q.Get("continuation-token")
		res.StartAfter = q.Get("start-after")
		if res.IsTruncated {
			res.NextContinuationToken = hex.EncodeToString([]byte(last))
		}
	} else {
		res.Marker = q.Get("marker")
		if res.IsTruncated {
			res.NextMarker = last
		}
	}
	w.Header().Set("Content-Type", "application/xml")
	_, _ = io.WriteString(w, xml.Header)
	_ = xml.NewEncoder(w).Encode(res)
}

type listResult struct {
	XMLName               xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name                  string         `xml:"Name"`
	Prefix                string         `xml:"Prefix"`
	Marker                string         `xml:"Marker,omitempty"`
	NextMarker            string         `xml:"NextMarker,omitempty"`
	StartAfter            string         `xml:"StartAfter,omitempty"`
	ContinuationToken     string         `xml:"ContinuationToken,omitempty"`
	NextContinuationToken string         `xml:"NextContinuationToken,omitempty"`
	KeyCount              int            `xml:"KeyCount,omitempty"`
	MaxKeys               int            `xml:"MaxKeys"`
	Delimiter             string         `xml:"Delimiter,omitempty"`
	IsTruncated           bool           `xml:"IsTruncated"`
	Contents              []listEntry    `xml:"Contents"`
	CommonPrefixes        []commonPrefix `xml:"CommonPrefixes"`
}

type listEntry struct {
	Key          string `xml:"Key"`
	LastModified string `xml:"LastModified"`
	Size         int64  `xml:"Size"`
	StorageClass string `xml:"StorageClass"`
}

type commonPrefix struct {
	Prefix string `xml:"Prefix"`
}

func s3Err(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, "%s<Error><Code>%s</Code><Message>%s</Message></Error>", xml.Header, code, xmlEscape(msg))
}

func xmlEscape(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

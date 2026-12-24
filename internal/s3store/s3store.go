// Package s3store is the small part of S3 that dba-agent and dba-controller use for backups
// (DESIGN 3.4, 8). Credentials come from the default AWS chain: the Instance Role (IMDSv2) on
// EC2, environment variables in tests. No static keys are configured anywhere.
package s3store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// Config locates the backup bucket.
type Config struct {
	Bucket string `yaml:"bucket"`
	Region string `yaml:"region"`
	// Endpoint is an S3-compatible endpoint (MinIO in tests); empty means AWS. Path-style
	// addressing is used with it.
	Endpoint string `yaml:"endpoint"`
	// Prefix is put in front of every key (a named storage that shares a bucket,
	// docs/backup-redesign.md 8.2). Empty or ending in "/".
	Prefix string `yaml:"prefix"`
	// SSE is the server-side encryption: "" (AES256 on AWS, none on an S3-compatible
	// endpoint), "AES256" or "aws:kms" with KMSKey (empty: the bucket's AWS managed key).
	SSE    string `yaml:"sse"`
	KMSKey string `yaml:"kms_key"`
}

// Enabled reports whether a bucket is configured.
func (c Config) Enabled() bool { return c.Bucket != "" }

// Validate checks a configured bucket.
func (c Config) Validate() error {
	if c.Bucket == "" {
		return nil
	}
	if c.Region == "" {
		return errors.New("backup.region is required with backup.bucket")
	}
	if c.Endpoint != "" && !strings.HasPrefix(c.Endpoint, "http://") && !strings.HasPrefix(c.Endpoint, "https://") {
		return fmt.Errorf("backup.endpoint %q must be an http(s) URL", c.Endpoint)
	}
	if c.Prefix != "" && (!strings.HasSuffix(c.Prefix, "/") || strings.HasPrefix(c.Prefix, "/") || strings.Contains(c.Prefix, "..")) {
		return fmt.Errorf("prefix %q must end in / and not start with / or contain ..", c.Prefix)
	}
	switch c.SSE {
	case "", "AES256", "aws:kms":
	default:
		return fmt.Errorf("sse %q: AES256 or aws:kms", c.SSE)
	}
	if c.KMSKey != "" && c.SSE != "aws:kms" {
		return errors.New("kms_key needs sse aws:kms")
	}
	return nil
}

// Store reads and writes objects of one bucket, or of a local directory (NewLocal): the same
// keys, so backups and restores do not care where the objects are.
type Store struct {
	Config
	c     *s3.Client
	local string // the directory of a local store
}

// key is the object key of k (with the store's prefix).
func (s *Store) key(k string) string { return s.Prefix + k }

// unkey is k without the store's prefix.
func (s *Store) unkey(k string) string { return strings.TrimPrefix(k, s.Prefix) }

// FullKey is the object key a tool that writes to the bucket itself (mysqlsh) must use.
func (s *Store) FullKey(k string) string { return s.key(k) }

// String names the store for messages: s3://bucket/prefix or the local directory.
func (s *Store) String() string {
	if s.local != "" {
		return s.local
	}
	return "s3://" + s.Bucket + "/" + s.Prefix
}

// Option changes how New connects.
type Option func(*[]func(*awsconfig.LoadOptions) error)

// WithKeys uses fixed keys instead of the default chain. Only for the agent's local source
// proxy (cross-env restores, DESIGN 3.4), which accepts nothing but its own per-job keys.
func WithKeys(accessKey, secretKey string) Option {
	return func(o *[]func(*awsconfig.LoadOptions) error) {
		*o = append(*o, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(accessKey, secretKey, "")))
	}
}

// New connects to the bucket's region with the default credential chain.
func New(ctx context.Context, cfg Config, opts ...Option) (*Store, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if cfg.Bucket == "" {
		return nil, errors.New("no backup bucket configured")
	}
	lo := []func(*awsconfig.LoadOptions) error{awsconfig.WithRegion(cfg.Region)}
	for _, o := range opts {
		o(&lo)
	}
	ac, err := awsconfig.LoadDefaultConfig(ctx, lo...)
	if err != nil {
		return nil, err
	}
	c := s3.NewFromConfig(ac, func(o *s3.Options) {
		// S3-compatible stores and the source proxy answer without checksums: not worth a log line
		o.DisableLogOutputChecksumValidationSkipped = true
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
			o.UsePathStyle = true
		}
	})
	return &Store{Config: cfg, c: c}, nil
}

// Object is one listed object.
type Object struct {
	Key          string
	Size         int64
	LastModified time.Time
	ETag         string // changes when the object is written again (log objects, docs/log-collection.md 7.1)
}

// ErrNotFound is returned by Get for a missing key.
var ErrNotFound = errors.New("object not found")

// Put uploads r (multipart when large) to key with server-side encryption (SSE-S3, DESIGN 8).
func (s *Store) Put(ctx context.Context, key string, r io.Reader) error {
	if s.local != "" {
		return s.localPut(key, r)
	}
	up := manager.NewUploader(s.c, func(u *manager.Uploader) { u.PartSize = 64 << 20 })
	_, err := up.Upload(ctx, &s3.PutObjectInput{
		Bucket: aws.String(s.Bucket), Key: aws.String(s.key(key)), Body: r,
		ServerSideEncryption: s.sse(), SSEKMSKeyId: s.kmsKey(),
	})
	if err != nil {
		return fmt.Errorf("put s3://%s/%s: %w", s.Bucket, key, err)
	}
	return nil
}

// sse is AES256 on AWS; S3-compatible test servers may not implement it.
func (s *Store) sse() types.ServerSideEncryption {
	switch {
	case s.SSE != "":
		return types.ServerSideEncryption(s.SSE)
	case s.Endpoint != "":
		return ""
	}
	return types.ServerSideEncryptionAes256
}

func (s *Store) kmsKey() *string {
	if s.SSE == "aws:kms" && s.KMSKey != "" {
		return aws.String(s.KMSKey)
	}
	return nil
}

// PutBytes uploads a small object.
func (s *Store) PutBytes(ctx context.Context, key string, b []byte) error {
	return s.Put(ctx, key, bytes.NewReader(b))
}

// Get reads a whole object (manifests, dump metadata).
func (s *Store) Get(ctx context.Context, key string) ([]byte, error) {
	if s.local != "" {
		return s.localGet(key)
	}
	out, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.key(key))})
	if err != nil {
		var nk *types.NoSuchKey
		if errors.As(err, &nk) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get s3://%s/%s: %w", s.Bucket, key, err)
	}
	defer out.Body.Close()
	return io.ReadAll(out.Body)
}

// Download writes an object to w.
func (s *Store) Download(ctx context.Context, key string, w io.Writer) error {
	if s.local != "" {
		r, err := s.localOpen(key)
		if err != nil {
			return err
		}
		defer r.Close()
		_, err = io.Copy(w, r)
		return err
	}
	out, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.key(key))})
	if err != nil {
		return fmt.Errorf("get s3://%s/%s: %w", s.Bucket, key, err)
	}
	defer out.Body.Close()
	_, err = io.Copy(w, out.Body)
	return err
}

// Open streams an object; the caller closes it.
func (s *Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if s.local != "" {
		return s.localOpen(key)
	}
	out, err := s.c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.key(key))})
	if err != nil {
		var nk *types.NoSuchKey
		if errors.As(err, &nk) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get s3://%s/%s: %w", s.Bucket, key, err)
	}
	return out.Body, nil
}

// List returns the objects under prefix.
func (s *Store) List(ctx context.Context, prefix string) ([]Object, error) {
	if s.local != "" {
		return s.localList(prefix)
	}
	var out []Object
	p := s3.NewListObjectsV2Paginator(s.c, &s3.ListObjectsV2Input{Bucket: aws.String(s.Bucket), Prefix: aws.String(s.key(prefix))})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", s.Bucket, prefix, err)
		}
		for _, o := range page.Contents {
			out = append(out, Object{Key: s.unkey(aws.ToString(o.Key)), Size: aws.ToInt64(o.Size), LastModified: aws.ToTime(o.LastModified),
				ETag: aws.ToString(o.ETag)})
		}
	}
	return out, nil
}

// ListPage returns up to 1000 objects under prefix after the key startAfter, and the key to
// continue after ("" at the end).
func (s *Store) ListPage(ctx context.Context, prefix, startAfter string) ([]Object, string, error) {
	if s.local != "" {
		return s.localListPage(prefix, startAfter)
	}
	in := &s3.ListObjectsV2Input{Bucket: aws.String(s.Bucket), Prefix: aws.String(s.key(prefix)), MaxKeys: aws.Int32(1000)}
	if startAfter != "" {
		in.StartAfter = aws.String(s.key(startAfter))
	}
	page, err := s.c.ListObjectsV2(ctx, in)
	if err != nil {
		return nil, "", fmt.Errorf("list s3://%s/%s: %w", s.Bucket, prefix, err)
	}
	out := make([]Object, 0, len(page.Contents))
	for _, o := range page.Contents {
		out = append(out, Object{Key: s.unkey(aws.ToString(o.Key)), Size: aws.ToInt64(o.Size), LastModified: aws.ToTime(o.LastModified),
			ETag: aws.ToString(o.ETag)})
	}
	next := ""
	if aws.ToBool(page.IsTruncated) && len(out) > 0 {
		next = out[len(out)-1].Key
	}
	return out, next, nil
}

// Prefixes returns the "directories" directly under prefix (delimiter /).
func (s *Store) Prefixes(ctx context.Context, prefix string) ([]string, error) {
	if s.local != "" {
		return s.localPrefixes(prefix)
	}
	var out []string
	p := s3.NewListObjectsV2Paginator(s.c, &s3.ListObjectsV2Input{Bucket: aws.String(s.Bucket), Prefix: aws.String(s.key(prefix)), Delimiter: aws.String("/")})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list s3://%s/%s: %w", s.Bucket, prefix, err)
		}
		for _, cp := range page.CommonPrefixes {
			out = append(out, s.unkey(aws.ToString(cp.Prefix)))
		}
	}
	return out, nil
}

// Delete removes keys (controller only: the agent role has no s3:DeleteObject, D9; the agent
// deletes from its local stores only).
func (s *Store) Delete(ctx context.Context, keys []string) error {
	if s.local != "" {
		return s.localDelete(keys)
	}
	for len(keys) > 0 {
		n := min(len(keys), 1000)
		ids := make([]types.ObjectIdentifier, 0, n)
		for _, k := range keys[:n] {
			ids = append(ids, types.ObjectIdentifier{Key: aws.String(s.key(k))})
		}
		out, err := s.c.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(s.Bucket),
			Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)}})
		if err != nil {
			return fmt.Errorf("delete in s3://%s: %w", s.Bucket, err)
		}
		if len(out.Errors) > 0 {
			e := out.Errors[0]
			return fmt.Errorf("delete s3://%s/%s: %s %s (and %d more)", s.Bucket, aws.ToString(e.Key), aws.ToString(e.Code), aws.ToString(e.Message), len(out.Errors)-1)
		}
		keys = keys[n:]
	}
	return nil
}

// Presign returns a GET URL for key valid for ttl (cross-env restores, DESIGN 3.4).
func (s *Store) Presign(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if s.local != "" {
		return "", errors.New("a local store has no URLs")
	}
	r, err := s3.NewPresignClient(s.c).PresignGetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.Bucket), Key: aws.String(s.key(key))},
		s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return r.URL, nil
}

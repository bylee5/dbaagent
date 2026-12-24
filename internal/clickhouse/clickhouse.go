// Package clickhouse is the small ClickHouse HTTP client log analysis needs: inserting gzip
// JSONEachRow batches and running fixed read queries (docs/log-collection.md 4.4, 5.5).
package clickhouse

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Client talks to one ClickHouse endpoint as one user.
type Client struct {
	URL      string // https://host:8443 (http only on loopback, for tests)
	User     string
	Password string
	HTTP     *http.Client
}

// New checks the URL and builds a client with its own transport and a 30 s limit, so a slow
// ClickHouse holds no connection of anything else (5.5). caPEM is a private CA, if any.
func New(rawURL, user, password, caPEM string) (*Client, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("clickhouse url %q: not a URL", rawURL)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, fmt.Errorf("clickhouse url %q: https only (http on loopback)", rawURL)
	}
	tc := &tls.Config{MinVersion: tls.VersionTLS12}
	if caPEM != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(caPEM)) {
			return nil, errors.New("clickhouse ca: no certificate in PEM")
		}
		tc.RootCAs = pool
	}
	tr := &http.Transport{TLSClientConfig: tc, MaxIdleConnsPerHost: 8, IdleConnTimeout: 90 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second}
	return &Client{URL: strings.TrimRight(rawURL, "/"), User: user, Password: password,
		HTTP: &http.Client{Transport: tr, Timeout: 30 * time.Second}}, nil
}

func isLoopback(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Error is a ClickHouse answer other than 200.
type Error struct {
	Status int
	Code   int // ClickHouse error code, 0 if none was given
	Msg    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("clickhouse: HTTP %d code %d: %s", e.Status, e.Code, e.Msg)
}

// Permanent says whether sending the same batch again cannot help: a schema, permission or
// format error (4.4). Overload and server errors are worth retrying.
func (e *Error) Permanent() bool {
	switch e.Code {
	case 202, 241, 242, 252, 159, 209, 210, 425: // too many queries/simultaneous, memory, parts, timeouts, network
		return false
	}
	if e.Code != 0 {
		return e.Status >= 400 && e.Status < 500 || isFormatCode(e.Code)
	}
	return e.Status >= 400 && e.Status < 500 && e.Status != http.StatusTooManyRequests
}

// isFormatCode: errors in the data or the schema, which ClickHouse may answer with 500.
func isFormatCode(c int) bool {
	switch c {
	case 16, 26, 27, 32, 33, 36, 38, 41, 47, 53, 60, 62, 69, 70, 81, 117, 192, 193, 194, 195, 497, 516:
		return true
	}
	return false
}

var reCode = regexp.MustCompile(`Code: (\d+)`)

func newError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	msg := strings.TrimSpace(string(b))
	e := &Error{Status: resp.StatusCode, Msg: msg}
	if c := resp.Header.Get("X-ClickHouse-Exception-Code"); c != "" {
		e.Code, _ = strconv.Atoi(c)
	} else if m := reCode.FindStringSubmatch(msg); m != nil {
		e.Code, _ = strconv.Atoi(m[1])
	}
	return e
}

var reIdent = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)

// Insert sends one gzip JSONEachRow batch to db.table with async_insert and
// wait_for_async_insert, so the answer comes after the rows are written (4.4).
func (c *Client) Insert(ctx context.Context, db, table string, gz []byte) error {
	if !reIdent.MatchString(db) || !reIdent.MatchString(table) {
		return fmt.Errorf("clickhouse: bad name %s.%s", db, table)
	}
	q := url.Values{}
	q.Set("query", "INSERT INTO "+db+"."+table+" FORMAT JSONEachRow")
	q.Set("async_insert", "1")
	q.Set("wait_for_async_insert", "1")
	q.Set("date_time_input_format", "best_effort")
	q.Set("input_format_skip_unknown_fields", "0")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/?"+q.Encode(), bytes.NewReader(gz))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("Content-Type", "application/x-ndjson")
	return c.do(req, io.Discard)
}

// Write runs one writing statement whose data is the body: INSERT … SELECT … FROM input(…)
// FORMAT JSONEachRow, for values JSON cannot carry as they are (a diag bundle goes as base64 and
// is decoded by the statement). Values in params as with Query.
func (c *Client) Write(ctx context.Context, sql string, params map[string]string, body []byte) error {
	q := url.Values{}
	for k, v := range params {
		q.Set("param_"+k, v)
	}
	q.Set("query", sql)
	q.Set("date_time_input_format", "best_effort")
	q.Set("input_format_skip_unknown_fields", "0")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-ndjson")
	return c.do(req, io.Discard)
}

// ExecParams runs a writing statement with {name:Type} values (a lightweight DELETE).
func (c *Client) ExecParams(ctx context.Context, sql string, params map[string]string) error {
	q := url.Values{}
	for k, v := range params {
		q.Set("param_"+k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/?"+q.Encode(), strings.NewReader(sql))
	if err != nil {
		return err
	}
	return c.do(req, io.Discard)
}

// Query runs a read query and returns its body (format chosen in the query). Values go in params
// as {name:Type} placeholders, never into the SQL text.
func (c *Client) Query(ctx context.Context, sql string, params map[string]string) ([]byte, error) {
	q := url.Values{}
	for k, v := range params {
		q.Set("param_"+k, v)
	}
	q.Set("readonly", "2")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/?"+q.Encode(), strings.NewReader(sql))
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := c.do(req, &b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Exec runs a statement that writes or changes the schema (tests and tools; the controller
// reads with Query).
func (c *Client) Exec(ctx context.Context, sql string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+"/", strings.NewReader(sql))
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	err = c.do(req, &b)
	return b.Bytes(), err
}

func (c *Client) do(req *http.Request, out io.Writer) error {
	req.Header.Set("X-ClickHouse-User", c.User)
	req.Header.Set("X-ClickHouse-Key", c.Password)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return newError(resp)
	}
	_, err = io.Copy(out, io.LimitReader(resp.Body, 64<<20))
	return err
}

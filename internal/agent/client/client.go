// Package client talks to dba-controller over mTLS (DESIGN 3.1, 3.2).
package client

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/config"
	"github.com/bylee5/dbaagent/internal/api"
)

const (
	keyFile   = "agent.key"
	certFile  = "agent.crt"
	caFile    = "ca.crt"
	idFile    = "agent_id"
	nextSfx   = ".next" // a renewal in progress: agent.key.next, agent.crt.next
	userAgent = "dba-agent"
)

var (
	// ErrConflict means the controller refused a job state change (e.g. the job was canceled).
	ErrConflict = errors.New("controller rejected the state change")
	// ErrUnauthorized means the certificate is no longer accepted; the agent must re-enroll.
	ErrUnauthorized = errors.New("controller rejected the agent certificate")
	// ErrEnrollRejected means retrying the enrollment cannot succeed (bad or used token,
	// binding mismatch, CA mismatch); a human must issue a new token or fix agent.yaml.
	ErrEnrollRejected = errors.New("enrollment rejected")
	// ErrNoToken means the agent is not enrolled and agent.yaml has no bootstrap_token:
	// waiting cannot help, a human must put a token there.
	ErrNoToken = errors.New("not enrolled and bootstrap_token is empty; create one with `dbactl agent token`")
)

// StatusError is a non-2xx answer from the controller not covered by the sentinel errors.
type StatusError struct {
	Code int
	Msg  string
	// RetryAfter is the controller's Retry-After (log relay 503), 0 if it sent none.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("controller: %d %s", e.Code, e.Msg) }

// newTransport bounds connection setup so an unreachable controller (dropped SYNs, a stalled
// TLS handshake) fails fast instead of holding the request until its context deadline.
func newTransport(tc *tls.Config) *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tc,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   2,
		ForceAttemptHTTP2:     true,
	}
}

// Client is an enrolled agent's connection to the controller.
type Client struct {
	base     string
	stateDir string
	pool     *x509.CertPool
	AgentID  string

	mu   sync.Mutex
	hc   *http.Client // replaced on renewal so that no connection keeps the old certificate
	leaf *x509.Certificate
}

// Enrolled reports whether stateDir already holds an identity.
func Enrolled(stateDir string) bool {
	_, err := os.Stat(filepath.Join(stateDir, certFile))
	return err == nil
}

// Enroll exchanges the bootstrap token for a client certificate and stores the identity
// in cfg.StateDir. The controller is authenticated by the pinned CA fingerprint.
func Enroll(ctx context.Context, cfg config.Config) error {
	if cfg.BootstrapToken == "" {
		return ErrNoToken
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: cfg.Hostname},
	}, key)
	if err != nil {
		return err
	}
	u, err := url.Parse(cfg.ControllerURL)
	if err != nil {
		return err
	}
	hc := &http.Client{
		Timeout: 30 * time.Second,
		Transport: newTransport(&tls.Config{
			MinVersion: tls.VersionTLS13,
			// We have no CA yet: the standard verification is replaced by VerifyConnection,
			// which finds the pinned CA in the presented chain and verifies the leaf against it.
			InsecureSkipVerify: true,
			VerifyConnection:   pinnedVerifier(cfg.CAFingerprint, u.Hostname()),
		}),
	}
	body, _ := json.Marshal(api.EnrollRequest{
		Token: cfg.BootstrapToken, Hostname: cfg.Hostname, Env: cfg.Env,
		CSRPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})),
	})
	var resp api.EnrollResponse
	if err := do(ctx, hc, http.MethodPost, strings.TrimRight(cfg.ControllerURL, "/")+"/v1/agents/enroll", body, &resp); err != nil {
		if isClientError(err) {
			return fmt.Errorf("%w: %w", ErrEnrollRejected, err)
		}
		return fmt.Errorf("enroll: %w", err)
	}
	// the CA we got must be the one we pinned
	if blk, _ := pem.Decode([]byte(resp.CACertPEM)); blk == nil || fingerprint(blk.Bytes) != cfg.CAFingerprint {
		return fmt.Errorf("%w: controller returned a CA that does not match ca_fingerprint", ErrEnrollRejected)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	files := []struct {
		name string
		data []byte
		mode os.FileMode
	}{
		{keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600},
		{caFile, []byte(resp.CACertPEM), 0o644},
		{idFile, []byte(resp.AgentID), 0o644},
		{certFile, []byte(resp.CertPEM), 0o644}, // last: its presence means "enrolled"
	}
	// a renewal left over from a previous identity must not be applied over this one by Load
	for _, n := range []string{keyFile + nextSfx, certFile + nextSfx} {
		if err := os.Remove(filepath.Join(cfg.StateDir, n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	for _, f := range files {
		if err := writeAtomic(filepath.Join(cfg.StateDir, f.name), f.data, f.mode); err != nil {
			return err
		}
	}
	return nil
}

// pinnedVerifier accepts the server only if its chain contains the CA with the pinned
// fingerprint and the leaf is valid for host under that CA.
func pinnedVerifier(fp, host string) func(tls.ConnectionState) error {
	return func(cs tls.ConnectionState) error {
		if len(cs.PeerCertificates) == 0 {
			return errors.New("no server certificate")
		}
		roots := x509.NewCertPool()
		found := false
		for _, c := range cs.PeerCertificates {
			if fingerprint(c.Raw) == fp {
				roots.AddCert(c)
				found = true
			}
		}
		if !found {
			// a wrong pin never fixes itself by retrying; the token was not sent
			return fmt.Errorf("%w: controller CA does not match ca_fingerprint", ErrEnrollRejected)
		}
		_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, DNSName: host})
		return err
	}
}

// Load builds a client from an enrolled state dir.
func Load(cfg config.Config) (*Client, error) {
	if err := finishRenewal(cfg.StateDir); err != nil {
		return nil, err
	}
	cert, err := tls.LoadX509KeyPair(filepath.Join(cfg.StateDir, certFile), filepath.Join(cfg.StateDir, keyFile))
	if err != nil {
		return nil, err
	}
	caPEM, err := os.ReadFile(filepath.Join(cfg.StateDir, caFile))
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("ca.crt: no certificate")
	}
	id, err := os.ReadFile(filepath.Join(cfg.StateDir, idFile))
	if err != nil {
		return nil, err
	}
	c := &Client{
		base:     strings.TrimRight(cfg.ControllerURL, "/"),
		stateDir: cfg.StateDir,
		pool:     pool,
		AgentID:  strings.TrimSpace(string(id)),
	}
	c.use(cert)
	return c, nil
}

// use switches to cert on a fresh transport; requests already in flight finish on the old one.
func (c *Client) use(cert tls.Certificate) {
	hc := &http.Client{Transport: newTransport(&tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
		RootCAs:      c.pool,
	})}
	c.mu.Lock()
	old := c.hc
	c.hc, c.leaf = hc, cert.Leaf
	c.mu.Unlock()
	if old != nil {
		old.CloseIdleConnections()
	}
}

func (c *Client) http() *http.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hc
}

// Certificate returns the client certificate in use.
func (c *Client) Certificate() *x509.Certificate {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.leaf
}

// Renew gets a certificate for a new key and switches to it. Files are replaced so that a
// crash at any point leaves a usable identity (see finishRenewal); the controller keeps the
// old certificate valid until the new one is used.
func (c *Client) Renew(ctx context.Context) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	keyNext := filepath.Join(c.stateDir, keyFile+nextSfx)
	crtNext := filepath.Join(c.stateDir, certFile+nextSfx)
	os.Remove(crtNext) // a leftover would be paired with the new key
	// the key is on disk before the controller knows it, so a certificate is never orphaned
	if err := writeAtomic(keyNext, keyPEM, 0o600); err != nil {
		return err
	}
	csrDER, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{
		Subject: pkix.Name{CommonName: c.AgentID},
	}, key)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(api.RenewCertRequest{
		CSRPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})),
	})
	var resp api.RenewCertResponse
	if err := do(ctx, c.http(), http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/cert/renew", body, &resp); err != nil {
		return fmt.Errorf("renew: %w", err)
	}
	cert, err := tls.X509KeyPair([]byte(resp.CertPEM), keyPEM)
	if err != nil {
		return fmt.Errorf("renew: certificate does not match the new key: %w", err)
	}
	if _, err := cert.Leaf.Verify(x509.VerifyOptions{
		Roots: c.pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return fmt.Errorf("renew: certificate not issued by the pinned CA: %w", err)
	}
	if cert.Leaf.Subject.CommonName != c.AgentID {
		return fmt.Errorf("renew: certificate is for %q, not %q", cert.Leaf.Subject.CommonName, c.AgentID)
	}
	if err := writeAtomic(crtNext, []byte(resp.CertPEM), 0o644); err != nil {
		return err
	}
	if err := finishRenewal(c.stateDir); err != nil {
		return err
	}
	c.use(cert)
	return nil
}

// finishRenewal completes or discards a renewal interrupted by a crash. agent.crt.next is
// written only after agent.key.next is complete and matches it, so: with agent.crt.next present
// the pair is promoted (key first); with only agent.key.next present nothing was obtained and
// the key is dropped. Each step is a rename, so repeating this after another crash is safe.
func finishRenewal(dir string) error {
	keyNext := filepath.Join(dir, keyFile+nextSfx)
	crtNext := filepath.Join(dir, certFile+nextSfx)
	if _, err := os.Stat(crtNext); err == nil {
		if _, err := os.Stat(keyNext); err == nil {
			if err := os.Rename(keyNext, filepath.Join(dir, keyFile)); err != nil {
				return err
			}
		}
		if err := os.Rename(crtNext, filepath.Join(dir, certFile)); err != nil {
			return err
		}
		return syncDir(dir)
	}
	if err := os.Remove(keyNext); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Heartbeat reports liveness.
func (c *Client) Heartbeat(ctx context.Context, hb api.HeartbeatRequest) (api.HeartbeatResponse, error) {
	body, _ := json.Marshal(hb)
	var out api.HeartbeatResponse
	err := do(ctx, c.http(), http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/heartbeat", body, &out)
	return out, err
}

// NextJob long-polls for a job. It returns (nil, nil) when none arrived within wait.
func (c *Client) NextJob(ctx context.Context, wait time.Duration) (*api.Job, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+15*time.Second)
	defer cancel()
	var j api.Job
	err := do(ctx, c.http(), http.MethodGet, fmt.Sprintf("%s/v1/agents/%s/jobs/next?wait=%s", c.base, c.AgentID, wait), nil, &j)
	if errors.Is(err, errNoContent) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &j, nil
}

// Report sends a job event. ErrConflict means the job must be abandoned.
func (c *Client) Report(ctx context.Context, jobID string, ev api.JobEvent) (api.Job, error) {
	body, _ := json.Marshal(ev)
	var j api.Job
	err := do(ctx, c.http(), http.MethodPost, c.base+"/v1/jobs/"+jobID+"/events", body, &j)
	return j, err
}

var errNoContent = errors.New("no content")

func do(ctx context.Context, hc *http.Client, method, url string, body []byte, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == http.StatusNoContent:
		if out == nil {
			return nil // PUT/POST without a response body
		}
		return errNoContent
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("%w: %s", ErrConflict, apiErr(data))
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, apiErr(data))
	case resp.StatusCode/100 != 2:
		return &StatusError{Code: resp.StatusCode, Msg: apiErr(data)}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// isClientError reports a 4xx answer: the controller understood and refused the request.
func isClientError(err error) bool {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code/100 == 4
	}
	return errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrConflict)
}

func apiErr(b []byte) string {
	var e api.ErrorResponse
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(b))
}

func fingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// writeAtomic replaces path with data; the content is synced before the rename so that a
// power loss leaves either the old or the new file, never an empty one.
func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

// PutSecret escrows a secret on the controller and returns its version. Call it before the
// secret is applied to the database (DESIGN 3.5.1).
func (c *Client) PutSecret(ctx context.Context, name, value string) (int, error) {
	body, _ := json.Marshal(api.PutSecretRequest{Value: value})
	var out api.SecretMeta
	err := do(ctx, c.http(), http.MethodPut, c.base+"/v1/agents/"+c.AgentID+"/secrets/"+url.PathEscape(name), body, &out)
	return out.Version, err
}

// GetSecret fetches one of this agent's escrowed secrets; version 0 means the latest.
func (c *Client) GetSecret(ctx context.Context, name string, version int) (api.SecretValue, error) {
	u := c.base + "/v1/agents/" + c.AgentID + "/secrets/" + url.PathEscape(name)
	if version > 0 {
		u += fmt.Sprintf("?version=%d", version)
	}
	var out api.SecretValue
	return out, do(ctx, c.http(), http.MethodGet, u, nil, &out)
}

// SourceObjects lists the objects under prefix of a restore job's source backup in another
// env; the controller lists them with its own role (DESIGN 3.4).
func (c *Client) SourceObjects(ctx context.Context, jobID, prefix string) ([]api.SourceObject, error) {
	var all []api.SourceObject
	after := ""
	for {
		q := url.Values{"prefix": {prefix}}
		if after != "" {
			q.Set("after", after)
		}
		var page api.SourceList
		if err := do(ctx, c.http(), http.MethodGet, c.base+"/v1/agents/"+c.AgentID+"/jobs/"+url.PathEscape(jobID)+"/source/objects?"+q.Encode(), nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Objects...)
		if page.Next == "" {
			return all, nil
		}
		after = page.Next
	}
}

// SourceURL returns a presigned GET of one object of a restore job's source backup.
func (c *Client) SourceURL(ctx context.Context, jobID, key string) (api.SourceURL, error) {
	var out api.SourceURL
	return out, do(ctx, c.http(), http.MethodGet, c.base+"/v1/agents/"+c.AgentID+"/jobs/"+url.PathEscape(jobID)+"/source/url?"+url.Values{"key": {key}}.Encode(), nil, &out)
}

// DatadogConfig fetches datadog.yaml's settings for a running datadog-agent install or
// update job; the controller refuses any other job (docs/package-view.md 2.2).
func (c *Client) DatadogConfig(ctx context.Context, jobID string) (api.DatadogConfig, error) {
	var out api.DatadogConfig
	return out, do(ctx, c.http(), http.MethodGet, c.base+"/v1/agents/"+c.AgentID+"/jobs/"+url.PathEscape(jobID)+"/datadog", nil, &out)
}

// Compat returns the backup tool compatibility rules (DESIGN 6.3, D15).
func (c *Client) Compat(ctx context.Context) ([]api.CompatRule, error) {
	var out []api.CompatRule
	return out, do(ctx, c.http(), http.MethodGet, c.base+"/v1/compat", nil, &out)
}

// PutInventory reports the host inventory.
func (c *Client) PutInventory(ctx context.Context, inv api.Inventory) error {
	b, err := json.Marshal(inv)
	if err != nil {
		return err
	}
	return do(ctx, c.http(), http.MethodPut, c.base+"/v1/agents/"+c.AgentID+"/inventory", b, nil)
}

// PutBackup records a backup attempt on the controller (DESIGN 8).
func (c *Client) PutBackup(ctx context.Context, b api.Backup) error {
	body, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return do(ctx, c.http(), http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/backups", body, nil)
}

// PostConfigChange reports a configuration file change (DESIGN 8.2).
func (c *Client) PostConfigChange(ctx context.Context, ch api.ConfigChange) error {
	body, err := json.Marshal(ch)
	if err != nil {
		return err
	}
	return do(ctx, c.http(), http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/config-changes", body, nil)
}

// ConfPolicy fetches this host's conf backup policy (docs/conf-backup-redesign.md 5.4).
func (c *Client) ConfPolicy(ctx context.Context) (api.ConfPolicy, error) {
	var out api.ConfPolicy
	return out, do(ctx, c.http(), http.MethodGet, c.base+"/v1/agents/"+c.AgentID+"/conf-policy", nil, &out)
}

// DiagPolicy fetches this host's diag capture policy of an engine (docs/diag.md 4.4).
func (c *Client) DiagPolicy(ctx context.Context, engine string) (api.DiagPolicy, error) {
	var out api.DiagPolicy
	return out, do(ctx, c.http(), http.MethodGet, c.base+"/v1/agents/"+c.AgentID+"/diag-policy?engine="+url.QueryEscape(engine), nil, &out)
}

// PostDiagCapture reports a diag capture with its bundle (docs/diag.md 5.5).
func (c *Client) PostDiagCapture(ctx context.Context, d api.DiagCapture) error {
	body, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return do(ctx, c.http(), http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/diag-captures", body, nil)
}

// LogPlan fetches what to collect and where to send it (docs/log-collection.md 4.1).
func (c *Client) LogPlan(ctx context.Context) (api.LogPlan, error) {
	var out api.LogPlan
	return out, do(ctx, c.http(), http.MethodGet, c.base+"/v1/agents/"+c.AgentID+"/log-plan", nil, &out)
}

// PostLogStatus reports the state of every log source (4.7).
func (c *Client) PostLogStatus(ctx context.Context, rep api.LogStatusReport) error {
	body, err := json.Marshal(rep)
	if err != nil {
		return err
	}
	return do(ctx, c.http(), http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/log-status", body, nil)
}

// PostLogs sends one gzip JSONEachRow batch to the controller's log relay (5.5). A refusal is a
// *StatusError carrying the relay's Retry-After.
func (c *Client) PostLogs(ctx context.Context, table string, gz []byte) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/logs/"+url.PathEscape(table), bytes.NewReader(gz))
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Content-Type", "application/x-ndjson")
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	switch {
	case resp.StatusCode == http.StatusOK:
		return nil
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, apiErr(data))
	}
	se := &StatusError{Code: resp.StatusCode, Msg: apiErr(data)}
	if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && n > 0 {
		se.RetryAfter = time.Duration(n) * time.Second
	}
	return se
}

// BackupPolicy fetches the backup policy that applies to this host (D5).
func (c *Client) BackupPolicy(ctx context.Context, engine string) (api.BackupPolicy, error) {
	var out api.BackupPolicy
	return out, do(ctx, c.http(), http.MethodGet, c.base+"/v1/agents/"+c.AgentID+"/backup-policy?engine="+url.QueryEscape(engine), nil, &out)
}

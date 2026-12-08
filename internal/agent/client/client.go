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
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/config"
	"github.com/bylee5/dbaagent/internal/api"
)

const (
	keyFile   = "agent.key"
	certFile  = "agent.crt"
	caFile    = "ca.crt"
	idFile    = "agent_id"
	userAgent = "dba-agent"
)

var (
	// ErrConflict means the controller refused a job state change (e.g. the job was canceled).
	ErrConflict = errors.New("controller rejected the state change")
	// ErrUnauthorized means the certificate is no longer accepted; the agent must re-enroll.
	ErrUnauthorized = errors.New("controller rejected the agent certificate")
)

// Client is an enrolled agent's connection to the controller.
type Client struct {
	base    string
	hc      *http.Client
	AgentID string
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
		return errors.New("not enrolled and bootstrap_token is empty; create one with `dbactl agent token`")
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
		Transport: &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion: tls.VersionTLS13,
			// We have no CA yet: the standard verification is replaced by VerifyConnection,
			// which finds the pinned CA in the presented chain and verifies the leaf against it.
			InsecureSkipVerify: true,
			VerifyConnection:   pinnedVerifier(cfg.CAFingerprint, u.Hostname()),
		}},
	}
	body, _ := json.Marshal(api.EnrollRequest{
		Token: cfg.BootstrapToken, Hostname: cfg.Hostname, Env: cfg.Env,
		CSRPEM: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})),
	})
	var resp api.EnrollResponse
	if err := do(ctx, hc, http.MethodPost, strings.TrimRight(cfg.ControllerURL, "/")+"/v1/agents/enroll", body, &resp); err != nil {
		return fmt.Errorf("enroll: %w", err)
	}
	// the CA we got must be the one we pinned
	if blk, _ := pem.Decode([]byte(resp.CACertPEM)); blk == nil || fingerprint(blk.Bytes) != cfg.CAFingerprint {
		return errors.New("enroll: controller returned a CA that does not match ca_fingerprint")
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
			return errors.New("controller CA does not match ca_fingerprint")
		}
		_, err := cs.PeerCertificates[0].Verify(x509.VerifyOptions{Roots: roots, DNSName: host})
		return err
	}
}

// Load builds a client from an enrolled state dir.
func Load(cfg config.Config) (*Client, error) {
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
	return &Client{
		base:    strings.TrimRight(cfg.ControllerURL, "/"),
		AgentID: strings.TrimSpace(string(id)),
		hc: &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{cert},
			RootCAs:      pool,
		}}},
	}, nil
}

// Heartbeat reports liveness.
func (c *Client) Heartbeat(ctx context.Context, hb api.HeartbeatRequest) (api.HeartbeatResponse, error) {
	body, _ := json.Marshal(hb)
	var out api.HeartbeatResponse
	err := do(ctx, c.hc, http.MethodPost, c.base+"/v1/agents/"+c.AgentID+"/heartbeat", body, &out)
	return out, err
}

// NextJob long-polls for a job. It returns (nil, nil) when none arrived within wait.
func (c *Client) NextJob(ctx context.Context, wait time.Duration) (*api.Job, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+15*time.Second)
	defer cancel()
	var j api.Job
	err := do(ctx, c.hc, http.MethodGet, fmt.Sprintf("%s/v1/agents/%s/jobs/next?wait=%s", c.base, c.AgentID, wait), nil, &j)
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
	err := do(ctx, c.hc, http.MethodPost, c.base+"/v1/jobs/"+jobID+"/events", body, &j)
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
		return errNoContent
	case resp.StatusCode == http.StatusConflict:
		return fmt.Errorf("%w: %s", ErrConflict, apiErr(data))
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, apiErr(data))
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("%s %s: %d %s", method, url, resp.StatusCode, apiErr(data))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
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

func writeAtomic(path string, data []byte, mode os.FileMode) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

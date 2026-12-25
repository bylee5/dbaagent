// Package winupdate is agent_update on Windows (docs/windows-mssql.md 3.3): there is no
// package manager, so the agent downloads the zip from the repository's windows/dba-agent1/,
// checks it against SHA256SUMS, renames the running exe to dba-agent.exe.old (a running exe can
// be renamed, not deleted), puts the new one in its place and exits with code 1; the service's
// recovery actions start the new exe, which resumes the job and reports it. A marker file makes
// the new exe roll back to .old when it cannot report within the deadline or keeps failing.
package winupdate

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// Dir is the repository directory of the Windows agent.
const Dir = "windows/dba-agent1"

// Deadline is how long a new exe has to report the job before it rolls back.
const Deadline = 5 * time.Minute

// maxStarts is how often the new exe may start without reporting before it rolls back.
const maxStarts = 3

var zipRe = regexp.MustCompile(`^dba-agent-([0-9][0-9A-Za-z.\-]*)-x86_64\.zip$`)

// Params are the params of an agent_update job (the Linux ones; AllowDowngrade the same).
type Params struct {
	Version        string `json:"version,omitempty"`
	AllowDowngrade bool   `json:"allow_downgrade,omitempty"`
}

// Result is the result of an agent_update job.
type Result struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Changed bool   `json:"changed"`
}

// state is the job checkpoint.
type state struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// marker is <state>/agent-update.json: the update in flight, read when the agent starts.
type marker struct {
	Job      string    `json:"job"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Exe      string    `json:"exe"`
	Deadline time.Time `json:"deadline"`
	Starts   int       `json:"starts"`
	// RolledBack is set by the rollback, for the old exe's Resume to report.
	RolledBack string `json:"rolled_back,omitempty"`
}

// Update is the agent_update handler on Windows.
type Update struct {
	RepoBaseURL string
	StateDir    string
	Running     string // buildinfo.Version
	// Exe is the running executable (os.Executable when empty).
	Exe string
	// Exit ends the process so that the service manager starts it again (os.Exit(1)).
	Exit   func()
	Client *http.Client
	Now    func() time.Time
}

func (h Update) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h Update) exe() (string, error) {
	if h.Exe != "" {
		return h.Exe, nil
	}
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

func (h Update) client() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

func markerPath(stateDir string) string { return filepath.Join(stateDir, "agent-update.json") }

func (h Update) base() (string, error) {
	u, err := url.Parse(strings.TrimRight(h.RepoBaseURL, "/"))
	if err != nil || u.Host == "" {
		return "", errors.New("repo_base_url is not set: agent_update needs the repository")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return "", errors.New("repo_base_url must be https")
	}
	return u.String() + "/" + Dir + "/", nil
}

func isLoopback(h string) bool { return h == "127.0.0.1" || h == "::1" || h == "localhost" }

func (h Update) get(ctx context.Context, u string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := h.client().Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return resp, nil
}

func (h Update) text(ctx context.Context, u string) (string, error) {
	resp, err := h.get(ctx, u)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(b), err
}

// plan picks the zip and its sha256.
func (h Update) plan(ctx context.Context, j api.Job) (name, version, sum string, err error) {
	var p Params
	if len(j.Params) > 0 {
		if err := json.Unmarshal(j.Params, &p); err != nil {
			return "", "", "", fmt.Errorf("params: %w", err)
		}
	}
	base, err := h.base()
	if err != nil {
		return "", "", "", err
	}
	if p.Version == "" {
		l, err := h.text(ctx, base+"LATEST")
		if err != nil {
			return "", "", "", err
		}
		p.Version = strings.TrimSpace(l) // LATEST holds the version (rpmbuilder msi-lib.ps1)
	}
	name = "dba-agent-" + p.Version + "-x86_64.zip"
	m := zipRe.FindStringSubmatch(name)
	if m == nil {
		return "", "", "", fmt.Errorf("not a dba-agent zip name: %q", name)
	}
	version = m[1]
	sums, err := h.text(ctx, base+"SHA256SUMS")
	if err != nil {
		return "", "", "", err
	}
	sc := bufio.NewScanner(strings.NewReader(sums))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 2 && strings.TrimPrefix(f[1], "*") == name {
			sum = strings.ToLower(f[0])
		}
	}
	if len(sum) != 64 {
		return "", "", "", fmt.Errorf("%s is not in SHA256SUMS", name)
	}
	if !p.AllowDowngrade && pkgmgr.Vercmp(version, h.Running) < 0 {
		return "", "", "", fmt.Errorf("%s is older than the running %s; set allow_downgrade", version, h.Running)
	}
	return name, version, sum, nil
}

func (h Update) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	if _, err := h.exe(); err != nil {
		return err
	}
	_, _, _, err := h.plan(ctx, j)
	return err
}

func (h Update) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	name, version, sum, err := h.plan(ctx, j)
	if err != nil {
		return nil, err
	}
	if version == h.Running {
		return json.Marshal(Result{From: h.Running, To: version})
	}
	exe, err := h.exe()
	if err != nil {
		return nil, err
	}
	base, _ := h.base()
	prog("downloading "+name, 0.1)
	newExe := exe + ".new"
	if err := h.fetch(ctx, base+name, sum, newExe); err != nil {
		os.Remove(newExe)
		return nil, err
	}
	st := state{From: h.Running, To: version}
	if err := jobrunner.Checkpoint(ctx, st); err != nil {
		os.Remove(newExe)
		return nil, err
	}
	mk := marker{Job: j.ID, From: h.Running, To: version, Exe: exe, Deadline: h.now().Add(Deadline)}
	if err := writeMarker(h.StateDir, mk); err != nil {
		os.Remove(newExe)
		return nil, err
	}
	old := exe + ".old"
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		os.Remove(newExe)
		os.Remove(markerPath(h.StateDir))
		return nil, fmt.Errorf("moving the running exe aside: %w", err)
	}
	if err := os.Rename(newExe, exe); err != nil {
		_ = os.Rename(old, exe)
		os.Remove(markerPath(h.StateDir))
		return nil, fmt.Errorf("putting the new exe in place: %w", err)
	}
	prog("restarting the agent to run "+version, -1)
	if h.Exit != nil {
		h.Exit()
	}
	return nil, jobrunner.ErrHandoff
}

// fetch downloads the zip, checks its sha256 and writes its dba-agent.exe to dst.
func (h Update) fetch(ctx context.Context, u, sum, dst string) error {
	resp, err := h.get(ctx, u)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), "dba-agent-update-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(resp.Body, 512<<20))
	if err != nil {
		return err
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != sum {
		return fmt.Errorf("sha256 of %s is %s, SHA256SUMS says %s", u, got, sum)
	}
	zr, err := zip.NewReader(tmp, n)
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		if strings.EqualFold(filepath.Base(f.Name), "dba-agent.exe") {
			rc, err := f.Open()
			if err != nil {
				return err
			}
			defer rc.Close()
			out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, io.LimitReader(rc, 512<<20)); err != nil {
				out.Close()
				return err
			}
			return out.Close()
		}
	}
	return errors.New("the zip has no dba-agent.exe")
}

// Resume runs in the next process: the new exe reports success, the old one (after a
// rollback) the failure.
func (h Update) Resume(_ context.Context, _ api.Job, raw json.RawMessage, prog jobrunner.Progress) (json.RawMessage, error) {
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil, fmt.Errorf("checkpoint: %w", err)
	}
	mk, _ := readMarker(h.StateDir)
	if h.Running == st.To {
		os.Remove(markerPath(h.StateDir))
		if mk != nil && mk.Exe != "" {
			os.Remove(mk.Exe + ".old")
		}
		prog("running "+h.Running, 1)
		return json.Marshal(Result{From: st.From, To: st.To, Changed: st.From != st.To})
	}
	os.Remove(markerPath(h.StateDir))
	why := "the agent did not start the new exe"
	if mk != nil && mk.RolledBack != "" {
		why = mk.RolledBack
	}
	return nil, fmt.Errorf("dba-agent %s: %s; running %s", st.To, why, h.Running)
}

func (Update) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

func writeMarker(dir string, m marker) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := markerPath(dir) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, markerPath(dir))
}

func readMarker(dir string) (*marker, error) {
	b, err := os.ReadFile(markerPath(dir))
	if err != nil {
		return nil, err
	}
	var m marker
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return &m, nil
}

// Guard runs when the agent starts: while an update is in flight and this is the new exe, it
// counts the start and rolls back to dba-agent.exe.old when the new exe started too often or
// the job is not reported by the deadline (Resume removes the marker). exit ends the process
// after a rollback so that the service manager starts the old exe.
func Guard(ctx context.Context, stateDir, running string, now func() time.Time, exit func(), log *slog.Logger) {
	mk, err := readMarker(stateDir)
	if err != nil || mk.RolledBack != "" || running != mk.To {
		return
	}
	mk.Starts++
	_ = writeMarker(stateDir, *mk)
	rollback := func(why string) {
		if cur, err := readMarker(stateDir); err != nil || cur.RolledBack != "" {
			return // reported meanwhile
		}
		log.Error("agent_update: rolling back", "to", mk.From, "why", why)
		bad := mk.Exe + ".bad"
		os.Remove(bad)
		if err := os.Rename(mk.Exe, bad); err != nil {
			log.Error("agent_update: rollback", "err", err)
			return
		}
		if err := os.Rename(mk.Exe+".old", mk.Exe); err != nil {
			_ = os.Rename(bad, mk.Exe)
			log.Error("agent_update: rollback", "err", err)
			return
		}
		mk.RolledBack = why + "; rolled back to " + mk.From
		_ = writeMarker(stateDir, *mk)
		exit()
	}
	if mk.Starts > maxStarts {
		rollback(fmt.Sprintf("the new exe started %d times without reporting", mk.Starts-1))
		return
	}
	wait := mk.Deadline.Sub(now())
	if wait < 0 {
		wait = 0
	}
	go func() {
		select {
		case <-ctx.Done():
		case <-time.After(wait):
			rollback(fmt.Sprintf("the new exe did not report within %s", Deadline))
		}
	}()
}

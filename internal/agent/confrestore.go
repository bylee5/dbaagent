package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/configwatch"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/configfile"
	"gopkg.in/yaml.v3"
)

// unitControl restarts a systemd unit and reads whether it is active (pkgjobs.System).
type unitControl interface {
	Control(ctx context.Context, action, unit string) error
	UnitStatus(ctx context.Context, unit string) (active, enabled bool)
}

// confRestoreJob writes a file back from one of its copies (docs/conf-backup-redesign.md 13): the
// masked values are filled in from the file as it is now, the result is checked, the file as it
// is now is copied into the job's manual file backup, then the file is written (owner and mode
// kept) and, if asked, the package's service restarted. A service that does not come back gets
// the old file back and is restarted again.
type confRestoreJob struct {
	w   *configwatch.Watcher
	sys unitControl // nil: no systemd, restart refused
	// Validate checks the file before it is written; nil means validateConf.
	Validate func(ctx context.Context, f configwatch.File, content string) error
	// Settle is how long a restarted unit must stay active (default 5s).
	Settle time.Duration
	// Locks are the instance locks by engine: an engine restarts while holding its lock, so no
	// backup runs through the restart.
	Locks map[string]*sync.Mutex
}

func (h confRestoreJob) params(j api.Job) (api.ConfRestoreParams, error) {
	var p api.ConfRestoreParams
	if err := json.Unmarshal(j.Params, &p); err != nil {
		return p, fmt.Errorf("conf_restore params: %w", err)
	}
	if p.Key == "" || p.SetID == "" || p.SHA256 == "" {
		return p, errors.New("conf_restore params: key, sha256 and set_id are required")
	}
	if configfile.SHA256(p.Content) != p.SHA256 {
		return p, fmt.Errorf("conf_restore: the content does not match the copy's sha256 %s", p.SHA256)
	}
	return p, nil
}

func (h confRestoreJob) file(ctx context.Context, p api.ConfRestoreParams) (configwatch.File, error) {
	f, ok := h.w.Candidate(ctx, p.Path, p.Engine)
	if !ok {
		name := p.Path
		if name == "" {
			name = p.Engine + " server file"
		}
		return f, fmt.Errorf("%s is not a file this agent backs up on this host (package not installed?)", name)
	}
	if f.Read != nil {
		return f, fmt.Errorf("%s is made from the server's settings, not a file: change the values on the server (sp_configure, ALTER DATABASE)", f.Path)
	}
	return f, nil
}

func (h confRestoreJob) unit(p api.ConfRestoreParams, f configwatch.File) (string, error) {
	if !p.Restart {
		return "", nil
	}
	u := catalog.RestartUnit(f.PackageName())
	if u == "" {
		return "", fmt.Errorf("%s has no service to restart", f.Path)
	}
	if h.sys == nil {
		return "", errors.New("no systemd: cannot restart " + u)
	}
	return u, nil
}

func (h confRestoreJob) Precheck(ctx context.Context, j api.Job, _ jobrunner.Progress) error {
	p, err := h.params(j)
	if err != nil {
		return err
	}
	f, err := h.file(ctx, p)
	if err != nil {
		return err
	}
	_, err = h.unit(p, f)
	return err
}

func (h confRestoreJob) Run(ctx context.Context, j api.Job, prog jobrunner.Progress) (json.RawMessage, error) {
	p, err := h.params(j)
	if err != nil {
		return nil, err
	}
	f, err := h.file(ctx, p)
	if err != nil {
		return nil, err
	}
	unit, err := h.unit(p, f)
	if err != nil {
		return nil, err
	}
	res := api.ConfRestoreResult{Path: f.Path}

	prog("fill in the masked values", 0.1)
	target, raw, exists, err := readTarget(f.Path)
	if err != nil {
		return nil, err
	}
	out, missing, err := configfile.Unmask(f.FileFormat(), f.MaskKeys(), p.Content, raw)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the copy has masked values the file has no value for now: %s (restore by hand)", strings.Join(missing, ", "))
	}
	if exists && out == raw {
		prog("the file is already the copy", 1)
		return json.Marshal(res)
	}

	prog("check the file", 0.2)
	validate := h.Validate
	if validate == nil {
		validate = validateConf
	}
	if err := validate(ctx, f, out); err != nil {
		return nil, fmt.Errorf("the restored file does not pass the check, nothing written: %w", err)
	}

	if exists {
		prog("copy the file as it is now", 0.3)
		ref, ok, err := h.w.SnapshotFile(ctx, f, api.ConfManual, p.SetID)
		if err != nil {
			return nil, fmt.Errorf("copy the file before writing: %w", err)
		}
		if ok {
			res.Before = ref.Key
		}
	}

	prog("write "+f.Path, 0.5)
	if err := writeKeeping(target, out, exists); err != nil {
		return nil, err
	}
	res.Changed = true
	if unit == "" {
		prog("written", 1)
		return json.Marshal(res)
	}

	prog("systemctl restart "+unit, 0.7)
	if l := h.Locks[f.Engine]; l != nil && f.Engine != "" {
		l.Lock()
		defer l.Unlock()
	}
	if err := h.restart(ctx, unit); err != nil {
		// roll back: the old file and the service as it was
		prog("roll back "+f.Path, 0.9)
		var back error
		if exists {
			back = writeKeeping(target, raw, true)
		} else {
			back = os.Remove(target)
		}
		if back != nil {
			return nil, fmt.Errorf("%v; rolling back %s failed too: %v", err, f.Path, back)
		}
		if again := h.restart(context.WithoutCancel(ctx), unit); again != nil {
			return nil, fmt.Errorf("%v; the old file is back but %s did not start with it either: %v", err, unit, again)
		}
		return nil, fmt.Errorf("%v; the old file is back and %s runs with it", err, unit)
	}
	res.Unit, res.Restarted = unit, true
	prog("restarted", 1)
	return json.Marshal(res)
}

func (confRestoreJob) Postcheck(context.Context, api.Job, jobrunner.Progress) error { return nil }

// restart restarts unit and waits until it has stayed active for Settle.
func (h confRestoreJob) restart(ctx context.Context, unit string) error {
	if err := h.sys.Control(ctx, "restart", unit); err != nil {
		return err
	}
	settle := h.Settle
	if settle == 0 {
		settle = 5 * time.Second
	}
	deadline := time.Now().Add(settle)
	for {
		if active, _ := h.sys.UnitStatus(ctx, unit); !active {
			return fmt.Errorf("%s is not active after the restart", unit)
		}
		if !time.Now().Before(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(time.Second, settle)):
		}
	}
}

// readTarget reads the file to write: an engine's file may be a link, written where it points.
func readTarget(path string) (target, raw string, exists bool, err error) {
	target = path
	if t, err := filepath.EvalSymlinks(path); err == nil {
		target = t
	}
	b, err := os.ReadFile(target)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return path, "", false, nil
	case err != nil:
		return "", "", false, err
	}
	return target, string(b), true, nil
}

// writeKeeping writes content to path through a temporary file in the same directory, keeping the
// mode and owner of the file it replaces (a new file: 0640, the directory's owner).
func writeKeeping(path, content string, exists bool) error {
	mode := fs.FileMode(0o640)
	var keep fs.FileInfo
	if exists {
		fi, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode, keep = fi.Mode().Perm(), fi
	} else if fi, err := os.Stat(filepath.Dir(path)); err == nil {
		keep = fi
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".restore-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name) // gone after the rename
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, mode); err != nil {
		return err
	}
	if keep != nil {
		if err := chownLike(name, keep); err != nil {
			return err
		}
	}
	return os.Rename(name, path)
}

// validateConf checks a file before a restore writes it: mysqld --validate-config for my.cnf
// (when mysqld is installed), parsing and the known top-level sections for mongod.conf, parsing
// for the other formats.
func validateConf(ctx context.Context, f configwatch.File, content string) error {
	switch f.Engine {
	case api.EngineMySQL:
		return validateMyCnf(ctx, f.Path, content)
	case api.EngineMongoDB:
		return validateMongodConf(content)
	}
	_, err := configfile.OptionsAs(f.FileFormat(), content)
	return err
}

func validateMyCnf(ctx context.Context, path, content string) error {
	if _, err := configfile.OptionsAs(configfile.INI, content); err != nil {
		return err
	}
	bin, err := exec.LookPath("mysqld")
	if err != nil {
		if _, serr := os.Stat("/usr/sbin/mysqld"); serr != nil {
			return nil // no server binary here: parsing is all that can be checked
		}
		bin = "/usr/sbin/mysqld"
	}
	// next to the file, so relative !include paths resolve the same way
	tmp, err := os.CreateTemp(filepath.Dir(path), ".my.cnf.validate-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(content); err != nil {
		tmp.Close()
		return err
	}
	tmp.Close()
	_ = os.Chmod(tmp.Name(), 0o644) // mysqld reads it as the mysql user
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "--defaults-file="+tmp.Name(), "--validate-config", "--user=mysql").CombinedOutput()
	if err != nil {
		return fmt.Errorf("mysqld --validate-config: %s", validateErrors(string(out)))
	}
	return nil
}

// mongodSections are the top-level sections of mongod.conf (MongoDB 7/8 configuration options).
var mongodSections = map[string]bool{
	"systemLog": true, "processManagement": true, "cloud": true, "net": true, "security": true,
	"setParameter": true, "storage": true, "operationProfiling": true, "replication": true,
	"sharding": true, "auditLog": true, "snmp": true,
}

func validateMongodConf(content string) error {
	var m map[string]any
	if err := yaml.Unmarshal([]byte(content), &m); err != nil {
		return fmt.Errorf("mongod.conf: yaml: %w", err)
	}
	var unknown []string
	for k := range m {
		if !mongodSections[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("mongod.conf: unknown section(s) %s", strings.Join(unknown, ", "))
	}
	return nil
}

// validateErrors keeps the [ERROR] lines of mysqld's output without the "Aborting" one (the
// notes about plugins say nothing about the file), or all of it if there are none.
func validateErrors(out string) string {
	var errs []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "[ERROR]") && !strings.Contains(l, "Aborting") {
			if i := strings.Index(l, "[Server] "); i >= 0 {
				l = l[i+len("[Server] "):]
			}
			errs = append(errs, strings.TrimSpace(l))
		}
	}
	msg := strings.Join(errs, "; ")
	if msg == "" {
		msg = strings.TrimSpace(out)
	}
	if len(msg) > 2000 {
		msg = msg[:2000]
	}
	return msg
}

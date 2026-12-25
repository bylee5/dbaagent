package postgresql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/agent/major"
	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

// MajorUp is the PostgreSQL part of major_upgrade and upgrade_check (docs/postgresql.md 15):
// pg_upgrade --link on the same host. The target build is unpacked (not installed) so its
// pg_upgrade can run while the old package is still there; the packages are swapped after.
type MajorUp struct {
	*Engine
	// Pause stops WAL shipping while the server is down; nil does nothing.
	Pause func() (resume func())
	// Forget makes WAL shipping read the system identifier again: the new cluster has its own.
	Forget func()
	// NewBin gives the bin directory of the target build and a function removing it; nil
	// unpacks the target rpm (pkgmgr.Extractor) under dir.
	NewBin func(ctx context.Context, t major.Target, dir string) (bin string, err error)
	// Analyze runs vacuumdb --analyze-in-stages after the upgrade; nil starts it in the
	// background as the server's user.
	Analyze func(bin, port string)
}

var _ major.Engine = MajorUp{}

// Upgrade ports: pg_upgrade starts both clusters on them, away from the real port.
const (
	upgradeOldPort = "50432"
	upgradeNewPort = "50433"
)

// workDir holds the unpacked build and pg_upgrade's files: beside the data directory (one
// filesystem for --link) and owned by the server's user.
func workDir(datadir string) string { return filepath.Join(filepath.Dir(datadir), ".dba-major") }

// newDataDir is where the new cluster is made before it replaces the data directory.
func newDataDir(datadir string) string { return datadir + ".new" }

// MajorCheck: managed, running, not replicating, only plpgsql, no leftover new cluster.
func (h MajorUp) MajorCheck(ctx context.Context, t major.Target, add major.Add) {
	if !h.Managed() {
		add(api.FindingBlock, "managed", fmt.Sprintf("PostgreSQL is not managed by the agent (%s is missing)", h.Paths.Secrets))
		return
	}
	opts, err := h.Settings()
	if err != nil {
		add(api.FindingBlock, "config", err.Error())
		return
	}
	add(api.FindingOK, "config", h.Paths.Conf+" parses; it is kept and put back after the package swap")
	if active, _ := h.Sys.UnitStatus(ctx, Unit); !active {
		add(api.FindingBlock, "running", Unit+" is not running: start it, the checks need the server")
		return
	}
	version, err := h.Query(ctx, "SHOW server_version")
	if err != nil {
		add(api.FindingBlock, "running", fmt.Sprintf("connecting as %s: %v", userAgent, err))
		return
	}
	add(api.FindingOK, "running", "PostgreSQL "+version+" answers")
	if r := h.Replication(ctx); r != nil && r.Role != api.RoleStandalone {
		add(api.FindingBlock, "replication", fmt.Sprintf("the server is a %s: a replicated server is upgraded through the HA steps (docs/ha.md 7)", r.Role))
	} else {
		add(api.FindingOK, "replication", "standalone")
	}
	exts, err := h.extensions(ctx)
	switch {
	case err != nil:
		add(api.FindingBlock, "extensions", err.Error())
	case len(exts) > 0:
		add(api.FindingBlock, "extensions", "extensions other than plpgsql: "+strings.Join(exts, ", ")+" (the rpmbuilder package ships none; pg_upgrade needs them in the new build)")
	default:
		add(api.FindingOK, "extensions", "only plpgsql")
	}
	datadir := opts["data_directory"]
	if _, err := os.Stat(newDataDir(datadir)); err == nil {
		add(api.FindingBlock, "datadir", newDataDir(datadir)+" exists: a failed upgrade left it; remove it after checking")
	} else {
		add(api.FindingOK, "datadir", datadir+" → pg_upgrade --link into "+newDataDir(datadir))
	}
	if h.NewBin == nil {
		if _, ok := h.Pkg.(pkgmgr.Extractor); !ok {
			add(api.FindingBlock, "unpack", "the package manager cannot unpack the target build")
		}
	}
	add(api.FindingWarn, "backup", "after the new server starts the old cluster is gone: take a physical DB backup before (the change's DB backup step)")
}

// extensions lists the extensions other than plpgsql in every database that allows connections.
func (h MajorUp) extensions(ctx context.Context) ([]string, error) {
	port, err := h.port()
	if err != nil {
		return nil, err
	}
	dbs, err := h.psql(ctx, port, "postgres", "SELECT datname FROM pg_database WHERE datallowconn ORDER BY 1")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, db := range strings.Split(dbs, "\n") {
		if db == "" {
			continue
		}
		names, err := h.psql(ctx, port, db, "SELECT extname FROM pg_extension WHERE extname <> 'plpgsql' ORDER BY 1")
		if err != nil {
			return nil, fmt.Errorf("extensions of %s: %w", db, err)
		}
		for _, n := range strings.Split(names, "\n") {
			if n != "" {
				out = append(out, db+"."+n)
			}
		}
	}
	return out, nil
}

// initOpts are the initdb options matching the old cluster: pg_upgrade wants the same
// encoding, locale, checksums and WAL segment size.
func (h MajorUp) initOpts(ctx context.Context) ([]string, error) {
	row, err := h.Query(ctx, "SELECT to_jsonb(d) || jsonb_build_object('enc', pg_encoding_to_char(d.encoding), "+
		"'checksums', current_setting('data_checksums'), 'walseg', current_setting('wal_segment_size')) "+
		"FROM pg_database d WHERE datname = 'template1'")
	if err != nil {
		return nil, err
	}
	var d map[string]any
	if err := json.Unmarshal([]byte(row), &d); err != nil {
		return nil, fmt.Errorf("template1: %w", err)
	}
	return initArgs(d)
}

// initArgs renders initdb options from template1's row (PostgreSQL 15 to 19 column names).
func initArgs(d map[string]any) ([]string, error) {
	s := func(k string) string { v, _ := d[k].(string); return v }
	args := []string{"--encoding=" + s("enc"), "--lc-collate=" + s("datcollate"), "--lc-ctype=" + s("datctype")}
	if s("enc") == "" || s("datcollate") == "" {
		return nil, errors.New("template1 has no encoding or collation")
	}
	loc := s("datlocale") // 17+
	if loc == "" {
		loc = s("daticulocale") // 15, 16
	}
	switch s("datlocprovider") {
	case "", "c":
		args = append(args, "--locale-provider=libc")
	case "b":
		args = append(args, "--locale-provider=builtin", "--builtin-locale="+loc)
	case "i":
		args = append(args, "--locale-provider=icu", "--icu-locale="+loc)
	default:
		return nil, fmt.Errorf("locale provider %q", s("datlocprovider"))
	}
	if s("checksums") == "on" {
		args = append(args, "--data-checksums")
	} else {
		args = append(args, "--no-data-checksums")
	}
	if ws := s("walseg"); ws != "" {
		mb := strings.TrimSuffix(strings.ToUpper(ws), "MB")
		if _, err := strconv.Atoi(mb); err != nil {
			return nil, fmt.Errorf("wal_segment_size %q", ws)
		}
		args = append(args, "--wal-segsize="+mb)
	}
	return append(args, "--auth-local=peer", "--auth-host=scram-sha-256"), nil
}

// asUser runs argv as the server's user in dir (pg_upgrade writes its scripts there).
func (h MajorUp) asUser(ctx context.Context, dir string, env []string, argv ...string) (string, error) {
	full := append([]string{"env"}, env...)
	full = append(full, argv...)
	sh := []string{"sh", "-c", `cd "$1" && shift && exec "$@"`, "sh", dir}
	return h.runOS(ctx, append(sh, full...))
}

func (h MajorUp) runOS(ctx context.Context, argv []string) (string, error) {
	if h.AsOSUser != nil {
		return h.AsOSUser(ctx, argv, "")
	}
	cmd := exec.CommandContext(ctx, "runuser", append([]string{"-u", h.Paths.OSUser, "--"}, argv...)...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%v: %s", err, tail(string(out), 2000))
	}
	return string(out), nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

// newBin unpacks the target build into dir and returns its bin directory.
func (h MajorUp) newBin(ctx context.Context, t major.Target, dir string) (string, error) {
	if h.NewBin != nil {
		return h.NewBin(ctx, t, dir)
	}
	x, ok := h.Pkg.(pkgmgr.Extractor)
	if !ok {
		return "", errors.New("the package manager cannot unpack the target build")
	}
	root := filepath.Join(dir, "build")
	if err := x.Extract(ctx, t.ToRepo, t.To, root); err != nil {
		return "", err
	}
	bin := filepath.Join(root, strings.TrimPrefix(h.Paths.BinDir, "/"))
	if _, err := os.Stat(filepath.Join(bin, "pg_upgrade")); err != nil {
		return "", fmt.Errorf("the unpacked %s has no pg_upgrade: %w", t.To, err)
	}
	return bin, nil
}

// chownTree gives the unpacked build to the server's user: pg_upgrade and initdb run as it.
func (h MajorUp) chownTree(dir string) error {
	if h.AsOSUser != nil {
		return nil // tests run everything as themselves
	}
	uid, gid, err := h.osUser()
	if err != nil {
		return err
	}
	return filepath.Walk(dir, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}

// libEnv makes the unpacked programs load the unpacked libraries (libpq).
func libEnv(bin string) []string {
	return []string{"LD_LIBRARY_PATH=" + filepath.Join(filepath.Dir(bin), "lib")}
}

// MajorUpgrade runs docs/postgresql.md 15.2.
func (h MajorUp) MajorUpgrade(ctx context.Context, t major.Target, prog jobrunner.Progress) (restore bool, err error) {
	unlock, err := h.lock(ctx)
	if err != nil {
		return false, err
	}
	defer unlock()
	opts, err := h.Settings()
	if err != nil {
		return false, err
	}
	datadir, newdir := opts["data_directory"], newDataDir(opts["data_directory"])
	work := workDir(datadir)
	if err := os.RemoveAll(work); err != nil {
		return false, err
	}
	if err := h.mkdirOwned(work, 0o700); err != nil {
		return false, err
	}
	defer os.RemoveAll(work)
	init, err := h.initOpts(ctx)
	if err != nil {
		return false, err
	}

	// 1: the new build, unpacked, and an empty cluster of it
	prog("unpacking "+t.To.String(), 0.05)
	bin, err := h.newBin(ctx, t, work)
	if err != nil {
		return false, err
	}
	if err := h.chownTree(work); err != nil {
		return false, err
	}
	prog("initdb "+newdir+" ("+strings.Join(init[:3], " ")+")", 0.1)
	env := libEnv(bin)
	if out, err := h.asUser(ctx, work, env, append([]string{filepath.Join(bin, "initdb"), "-D", newdir, "-U", h.Paths.OSUser}, init...)...); err != nil {
		os.RemoveAll(newdir)
		return false, fmt.Errorf("initdb: %w: %s", err, tail(out, 1000))
	}
	dropNew := func() { _ = os.RemoveAll(newdir) }

	// 2: stop the old server
	if h.Pause != nil {
		resume := h.Pause()
		defer resume()
	}
	prog("checkpoint and stop PostgreSQL "+t.From.Version, 0.2)
	if _, err := h.Query(ctx, "CHECKPOINT"); err != nil {
		dropNew()
		return false, err
	}
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		dropNew()
		return false, err
	}
	startOld := func(cause error) error {
		if err := h.Sys.EnableNow(ctx, Unit); err != nil {
			return fmt.Errorf("%w; the old server does not start: %v", cause, err)
		}
		if err := h.waitReady(ctx, opts); err != nil {
			return fmt.Errorf("%w; the old server does not answer: %v", cause, err)
		}
		return fmt.Errorf("%w; the old server runs again", cause)
	}

	// 3: pg_upgrade --check, then --link
	up := []string{filepath.Join(bin, "pg_upgrade"), "-b", h.Paths.BinDir, "-B", bin, "-d", datadir, "-D", newdir,
		"-p", upgradeOldPort, "-P", upgradeNewPort, "-s", work, "-U", h.Paths.OSUser, "--link"}
	prog("pg_upgrade --check", 0.3)
	if out, err := h.asUser(ctx, work, env, append(up, "--check")...); err != nil {
		dropNew()
		return false, startOld(fmt.Errorf("pg_upgrade --check: %w: %s", err, tail(out, 1500)))
	}
	prog("pg_upgrade --link", 0.4)
	if out, err := h.asUser(ctx, work, env, up...); err != nil {
		h.unlink(datadir)
		dropNew()
		return false, startOld(fmt.Errorf("pg_upgrade: %w: %s", err, tail(out, 1500)))
	}

	// 4: the packages (the old cluster is still usable until the new server starts)
	prog("replacing "+t.From.String()+" with "+t.To.String(), 0.55)
	files := []string{h.Paths.Conf, filepath.Join(filepath.Dir(h.Paths.Conf), "pg_hba.conf"),
		filepath.Join(filepath.Dir(h.Paths.Conf), "pg_ident.conf"), filepath.Join(h.Paths.ConfDir, AgentConf),
		filepath.Join(h.Paths.ConfDir, ConfigApplyFile)}
	sw, err := major.Replace(ctx, h.Pkg, t, files, prog)
	if err != nil {
		h.unlink(datadir)
		dropNew()
		return false, startOld(err)
	}

	// 5: the new cluster takes the data directory's place
	old := datadir + ".old-" + time.Now().UTC().Format("20060102T150405")
	prog("moving "+datadir+" to "+old+" and starting PostgreSQL "+t.To.Version, 0.7)
	if err := os.Rename(datadir, old); err != nil {
		h.unlink(datadir)
		dropNew()
		if berr := sw.Back(ctx); berr != nil {
			return false, fmt.Errorf("moving %s: %w; going back to %s failed: %v", datadir, err, t.From.EVR(), berr)
		}
		return false, startOld(fmt.Errorf("moving %s: %w", datadir, err))
	}
	if err := os.Rename(newdir, datadir); err != nil {
		_ = os.Rename(old, datadir)
		h.unlink(datadir)
		dropNew()
		if berr := sw.Back(ctx); berr != nil {
			return false, fmt.Errorf("moving %s: %w; going back to %s failed: %v", newdir, err, t.From.EVR(), berr)
		}
		return false, startOld(fmt.Errorf("moving %s: %w", newdir, err))
	}
	sw.Done()
	if h.Forget != nil {
		h.Forget()
	}
	err = h.Sys.EnableNow(ctx, Unit)
	if err == nil {
		err = h.waitReady(ctx, opts)
	}
	if err == nil {
		var v string
		if v, err = h.Query(ctx, "SHOW server_version"); err == nil && Major(v) != Major(t.To.Version) {
			err = fmt.Errorf("the server reports %s, not %s", v, t.To.Version)
		}
	}
	if err != nil {
		// the new server may have written to the files it shares with the old cluster
		return true, fmt.Errorf("PostgreSQL %s after pg_upgrade: %w (the old cluster is in %s but is not safe to start)", t.To.Version, err, old)
	}

	// 6: statistics (pg_upgrade does not carry them) and the exporter
	prog("vacuumdb --all --analyze-in-stages (in the background)", 0.85)
	if h.Analyze != nil {
		h.Analyze(h.Paths.BinDir, opts["port"])
	} else {
		go h.analyze(opts)
	}
	if active, _ := h.Sys.UnitStatus(ctx, ExporterUnit); active {
		prog("checking postgres_exporter", 0.9)
		_ = h.Sys.Control(ctx, "restart", ExporterUnit)
		if err := h.probeExporter(ctx, time.Minute); err != nil {
			prog("postgres_exporter: "+err.Error(), 0.95)
		}
	}
	prog("the old cluster stays in "+old+" (hard links, little space): remove it once the new major runs well. "+
		"Point-in-time recovery starts again with the next physical DB backup", 1)
	return false, nil
}

// unlink undoes pg_upgrade --link on the old cluster before the new one started: pg_upgrade
// renamed global/pg_control to pg_control.old so the old server would not start by mistake.
func (h MajorUp) unlink(datadir string) {
	ctl := filepath.Join(datadir, "global", "pg_control")
	if _, err := os.Stat(ctl + ".old"); err == nil {
		_ = os.Rename(ctl+".old", ctl)
	}
}

func (h MajorUp) analyze(opts map[string]string) {
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)
	defer cancel()
	sock := opts["unix_socket_directories"]
	if i := strings.IndexByte(sock, ','); i >= 0 {
		sock = sock[:i]
	}
	_, _ = h.runOS(ctx, []string{h.bin("vacuumdb"), "--all", "--analyze-in-stages", "-h", strings.TrimSpace(sock), "-p", opts["port"]})
}

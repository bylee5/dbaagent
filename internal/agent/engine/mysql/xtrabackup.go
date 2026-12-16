package mysql

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/bstore"
	"github.com/bylee5/dbaagent/internal/agent/jobrunner"
	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/catalog"
	"github.com/bylee5/dbaagent/internal/s3store"
)

// Physical backups (docs/backup-redesign.md 4-5): Percona XtraBackup streams the data files as
// xbstream, compressed with zstd, into parts of the target store. An incremental backup copies
// the pages changed since its parent's LSN; a restore prepares the chain and moves it in place
// of the data directory.

const defaultPartSize = 10 << 30

// needXtraBackup fails when Percona XtraBackup is not installed.
func (e *Engine) needXtraBackup(ctx context.Context) error {
	t, _ := catalog.PhysicalTool(api.EngineMySQL)
	inst, err := e.Pkg.Installed(ctx, t.Package)
	if err != nil {
		return err
	}
	if inst == nil {
		return fmt.Errorf("physical backups need %s: install it from the server edit page (tool_install)", t.Package)
	}
	return nil
}

// xbOptions writes a temporary option file: the server's my.cnf (datadir, InnoDB settings) and
// the dba_agent login (never in argv, DESIGN 3.5.1). The caller removes it.
func (e *Engine) xbOptions() (string, error) {
	c, err := loadClient(e.Paths.Secrets)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp(e.TmpDir, "xtrabackup-*.cnf")
	if err != nil {
		return "", err
	}
	login := fmt.Sprintf("user=%s\npassword=%s\nsocket=%s\n", c.User, optionValue(c.Password), c.Socket)
	content := fmt.Sprintf("!include %s\n\n[client]\n%s\n[xtrabackup]\n%s", e.Paths.MyCnf, login, login)
	if _, err := f.WriteString(content); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), f.Close()
}

// chain is the physical backups of a store from the newest full one to the newest, oldest first.
func chainOf(ms []api.Manifest) []api.Manifest {
	var out []api.Manifest
	for _, m := range ms { // newest first
		if m.MethodOf() != api.MethodPhysical {
			continue
		}
		out = append([]api.Manifest{m}, out...)
		if m.LevelOf() == api.LevelFull {
			return out
		}
	}
	return nil
}

// parent picks what an incremental backup applies on: the newest physical backup of this host
// in the store, when its chain is shorter than max. nil: take a full backup.
func (h Backup) parent(ctx context.Context, st *s3store.Store, max int) (*api.Manifest, error) {
	if max <= 0 {
		max = 13
	}
	ms, err := bstore.Manifests(ctx, st, h.Env, h.Host, api.EngineMySQL)
	if err != nil {
		return nil, err
	}
	var auto []api.Manifest
	for _, m := range ms {
		if m.KindOf() == api.BackupAuto {
			auto = append(auto, m)
		}
	}
	c := chainOf(auto)
	if len(c) == 0 || len(c)-1 >= max || auto[0].MethodOf() != api.MethodPhysical || c[len(c)-1].ToLSN == "" {
		return nil, nil
	}
	p := c[len(c)-1]
	return &p, nil
}

// doPhysical takes a physical backup. warn is a backup taken but not copied to S3 (both).
func (h Backup) doPhysical(ctx context.Context, p api.BackupParams, m *api.Manifest, prog jobrunner.Progress) (warn, err error) {
	if err := h.check(p); err != nil {
		return nil, err
	}
	if err := h.needXtraBackup(ctx); err != nil {
		return nil, err
	}
	unlock, err := h.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	primary, mirror, err := h.stores().Targets(ctx, p)
	if err != nil {
		return nil, err
	}
	m.Copies = []api.ManifestCopy{primary.Copy}
	st := primary.Store
	srv, err := h.Pkg.Installed(ctx, ServerPackage)
	if err != nil || srv == nil {
		return nil, fmt.Errorf("mysql package: %v", err)
	}
	t, _ := catalog.PhysicalTool(api.EngineMySQL)
	tool, err := h.Pkg.Installed(ctx, t.Package)
	if err != nil || tool == nil {
		return nil, fmt.Errorf("%s is not installed", t.Package)
	}
	if !sameSeries(srv.Version, tool.Version) {
		return nil, fmt.Errorf("%s %s cannot back up MySQL %s: XtraBackup must match the server's series", t.Package, tool.Version, srv.Version)
	}
	m.Tool, m.EngineVersion, m.ToolVersion, m.Compression = "xtrabackup", srv.EVR(), tool.EVR(), "zstd"
	m.Level = api.LevelFull
	var par *api.Manifest
	if p.Level == api.LevelIncremental {
		if par, err = h.parent(ctx, st, p.IncrMax); err != nil {
			return nil, err
		}
		if par != nil {
			m.Level, m.ParentID, m.FromLSN = api.LevelIncremental, par.BackupID, par.ToLSN
		}
	}

	db, err := h.open()
	if err != nil {
		return nil, err
	}
	err = db.QueryRowContext(ctx, "SELECT VERSION(), @@server_uuid").Scan(&m.ServerVersion, &m.Position.ServerUUID)
	if err == nil {
		err = db.QueryRowContext(ctx, `SELECT COALESCE(SUM(data_length+index_length),0) FROM information_schema.tables
			WHERE table_schema NOT IN ('information_schema','performance_schema','sys')`).Scan(&m.DataBytes)
	}
	db.Close()
	if err != nil {
		return nil, fmt.Errorf("connecting as %s: %w", userAgent, err)
	}

	work, err := os.MkdirTemp(h.TmpDir, "xb-"+m.BackupID+"-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	cnf, err := h.xbOptions()
	if err != nil {
		return nil, err
	}
	defer os.Remove(cnf)
	threads := p.Threads
	if threads == 0 {
		threads = 4
	}
	args := []string{"--defaults-file=" + cnf, "--backup", "--stream=xbstream", "--compress=zstd",
		"--compress-threads=" + strconv.Itoa(threads), "--parallel=" + strconv.Itoa(threads),
		"--target-dir=" + filepath.Join(work, "target"), "--extra-lsndir=" + filepath.Join(work, "lsn")}
	if par != nil {
		args = append(args, "--incremental-lsn="+par.ToLSN)
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(dctx, h.Paths.Xtrabackup, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var stderr tailBuffer
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	what := "full"
	if par != nil {
		what = "incremental on " + par.BackupID
	}
	prog(fmt.Sprintf("xtrabackup (%s) to %s%sdata/ (%d threads)", what, st, m.Prefix, threads), 0.1)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	size := h.PartSize
	if size <= 0 {
		size = defaultPartSize
	}
	parts, upErr := bstore.PutParts(dctx, st, m.Prefix+"data/", ".xbstream", out, size)
	if upErr != nil {
		cancel() // xtrabackup would block on a full pipe
	}
	if err := cmd.Wait(); err != nil {
		return nil, fmt.Errorf("xtrabackup: %v\n%s", err, lastLines(stderr.String(), 20))
	}
	if upErr != nil {
		return nil, upErr
	}
	m.Parts, m.Objects = parts, len(parts)
	for _, pt := range parts {
		m.StoredBytes += pt.Size
	}
	if err := readCheckpoints(filepath.Join(work, "lsn"), m); err != nil {
		return nil, err
	}
	if par != nil && m.FromLSN != par.ToLSN {
		return nil, fmt.Errorf("xtrabackup started at LSN %s, the parent ends at %s", m.FromLSN, par.ToLSN)
	}
	m.Consistent = true
	m.FinishedAt = time.Now().UTC()
	if h.Now != nil {
		m.FinishedAt = h.Now().UTC()
	}
	if h.Config != nil {
		m.ConfigSHA256, m.ConfigKey = h.Config(ctx)
	}
	if h.ConfSet != nil {
		m.ConfSet = h.ConfSet(ctx)
	}
	if mirror != nil {
		prog("copying the backup to "+mirror.Copy.Name(), 0.95)
	}
	if err := bstore.Finish(ctx, m, primary, mirror); err != nil {
		if m.Copies == nil {
			return nil, err
		}
		warn = err
	}
	prog(fmt.Sprintf("backup %s (%s): %d part(s), %s stored, LSN %s..%s", m.BackupID, m.Level, m.Objects, humanBytes(m.StoredBytes), m.FromLSN, m.ToLSN), 1)
	return warn, nil
}

var binlogPosRE = regexp.MustCompile(`filename '([^']+)', position '(\d+)'(?:, GTID of the last change '([^']*)')?`)

// readCheckpoints fills the LSN range and binlog position from --extra-lsndir.
func readCheckpoints(dir string, m *api.Manifest) error {
	kv := func(name string) (map[string]string, error) {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		defer f.Close()
		out := map[string]string{}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if k, v, ok := strings.Cut(sc.Text(), "="); ok {
				out[strings.TrimSpace(k)] = strings.TrimSpace(v)
			}
		}
		return out, sc.Err()
	}
	cp, err := kv("xtrabackup_checkpoints")
	if err != nil {
		return fmt.Errorf("xtrabackup_checkpoints: %w", err)
	}
	m.FromLSN, m.ToLSN = cp["from_lsn"], cp["to_lsn"]
	if m.ToLSN == "" {
		return errors.New("xtrabackup_checkpoints has no to_lsn")
	}
	info, err := kv("xtrabackup_info")
	if err != nil {
		return fmt.Errorf("xtrabackup_info: %w", err)
	}
	if mt := binlogPosRE.FindStringSubmatch(info["binlog_pos"]); mt != nil {
		m.Position.BinlogFile = mt[1]
		m.Position.BinlogPos, _ = strconv.ParseInt(mt[2], 10, 64)
		m.Position.GTIDExecuted = strings.ReplaceAll(mt[3], "\n", "")
	}
	return nil
}

// tailBuffer keeps the last 64 KiB written to it (xtrabackup logs every file it copies).
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > 64<<10 {
		t.b = t.b[len(t.b)-64<<10:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return string(t.b) }

// ---------- physical restore ----------

// physicalChain reads the manifests from the full backup to m, oldest first, and checks that
// their LSN ranges join.
func physicalChain(ctx context.Context, st *s3store.Store, m api.Manifest) ([]api.Manifest, error) {
	chain := []api.Manifest{m}
	for cur := m; cur.LevelOf() == api.LevelIncremental; {
		if cur.ParentID == "" {
			return nil, fmt.Errorf("incremental backup %s has no parent", cur.BackupID)
		}
		var par api.Manifest
		prefix := bstore.Prefix(cur.Env, cur.Hostname, api.EngineMySQL, cur.ParentID)
		if err := getJSON(ctx, st, prefix+"manifest.json", &par); err != nil {
			return nil, fmt.Errorf("parent %s of %s: %w", cur.ParentID, cur.BackupID, err)
		}
		if par.ToLSN != cur.FromLSN {
			return nil, fmt.Errorf("%s ends at LSN %s but %s starts at %s", par.BackupID, par.ToLSN, cur.BackupID, cur.FromLSN)
		}
		chain = append([]api.Manifest{par}, chain...)
		if len(chain) > 100 {
			return nil, errors.New("backup chain longer than 100")
		}
		cur = par
	}
	return chain, nil
}

// restorePhysical prepares the chain in a work directory next to the data directory, stops
// mysqld, moves the data and binlog directories aside and the prepared files in their place,
// and starts mysqld with the agent's accounts reset to this host's passwords (the copied
// mysql.user holds the source's).
func (h Restore) restorePhysical(ctx context.Context, pl restorePlan, opts map[string]string, jobID string, prog jobrunner.Progress) ([]string, error) {
	if err := h.needXtraBackup(ctx); err != nil {
		return nil, err
	}
	pw := map[string]string{}
	for _, u := range []string{userRoot, userAgent, userExporter} {
		v, err := h.Escrow.GetSecret(ctx, SecretName(u), 0)
		if err != nil {
			return nil, fmt.Errorf("escrow %s (nothing was changed): %w", SecretName(u), err)
		}
		pw[u] = v.Value
	}
	datadir, socket, errLog := opts["datadir"], opts["socket"], opts["log_error"]
	work := filepath.Join(filepath.Dir(datadir), ".restore-"+jobID)
	if err := os.MkdirAll(work, 0o700); err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	threads := pl.p.Threads
	if threads == 0 {
		threads = 4
	}
	dirs := make([]string, len(pl.chain))
	for i, m := range pl.chain {
		dirs[i] = filepath.Join(work, strconv.Itoa(i))
		if err := os.MkdirAll(dirs[i], 0o700); err != nil {
			return nil, err
		}
		prog(fmt.Sprintf("extracting %s (%s, %d/%d)", m.BackupID, m.LevelOf(), i+1, len(pl.chain)), 0.05+0.3*float64(i)/float64(len(pl.chain)))
		if err := h.extract(ctx, pl.data, m, dirs[i], threads); err != nil {
			return nil, err
		}
	}
	xb := func(args ...string) error {
		cmd := exec.CommandContext(ctx, h.Paths.Xtrabackup, args...)
		cmd.Env = append(os.Environ(), "LC_ALL=C")
		var out tailBuffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("xtrabackup %s: %v\n%s", args[0], err, lastLines(out.String(), 20))
		}
		return nil
	}
	for i := range pl.chain {
		args := []string{"--prepare", "--target-dir=" + dirs[0]}
		if i > 0 {
			args = append(args, "--incremental-dir="+dirs[i])
		}
		if i < len(pl.chain)-1 {
			args = append(args, "--apply-log-only")
		}
		prog(fmt.Sprintf("preparing %s (%d/%d)", pl.chain[i].BackupID, i+1, len(pl.chain)), 0.4+0.2*float64(i)/float64(len(pl.chain)))
		if err := xb(args...); err != nil {
			return nil, err
		}
	}

	mysqlUser, err := user.Lookup("mysql")
	if err != nil {
		return nil, err
	}
	uid, _ := strconv.Atoi(mysqlUser.Uid)
	gid, _ := strconv.Atoi(mysqlUser.Gid)
	moveDirs := []string{datadir}
	if binlogOn(opts) {
		if b := opts["log_bin"]; filepath.IsAbs(b) && !strings.HasPrefix(b, datadir+"/") {
			moveDirs = append(moveDirs, filepath.Dir(b))
		}
	}
	prog("stopping mysqld and moving the data directory aside", 0.65)
	if err := h.Sys.Control(ctx, "stop", Unit); err != nil {
		return nil, err
	}
	suffix := ".before-restore-" + h.now().UTC().Format("20060102T150405Z")
	var moved []string
	for _, d := range moveDirs {
		switch err := os.Rename(d, d+suffix); {
		case err == nil:
			moved = append(moved, d+suffix)
		case !os.IsNotExist(err):
			return moved, err
		}
		if err := os.Mkdir(d, 0o750); err != nil {
			return moved, err
		}
	}
	aside := ""
	if len(moved) > 0 {
		aside = " (the old data is in " + moved[0] + ")"
	}
	if err := xb("--defaults-file="+h.Paths.MyCnf, "--move-back", "--target-dir="+dirs[0], "--datadir="+datadir); err != nil {
		return moved, fmt.Errorf("%w%s", err, aside)
	}
	for _, d := range moveDirs {
		if err := chownTree(d, uid, gid); err != nil {
			return moved, err
		}
	}

	// the agent's accounts get this host's passwords through init_file, for one start
	initFile := filepath.Join(filepath.Dir(datadir), ".agent-init-"+jobID+".sql")
	if err := os.WriteFile(initFile, []byte(resetAccountsSQL(pw)), 0o600); err != nil {
		return moved, err
	}
	defer os.Remove(initFile)
	if err := os.Chown(initFile, uid, gid); err != nil {
		return moved, err
	}
	orig, err := os.ReadFile(h.Paths.MyCnf)
	if err != nil {
		return moved, err
	}
	withInit, err := EditServer(string(orig), map[string]string{"init_file": initFile}, nil, "dba-agent: physical restore "+jobID+" (removed after the start)")
	if err != nil {
		return moved, err
	}
	if err := writeKeepingOwner(h.Paths.MyCnf, withInit); err != nil {
		return moved, err
	}
	prog("starting mysqld on the restored data", 0.75)
	offset := fileSize(errLog)
	startErr := h.Sys.Control(ctx, "start", Unit)
	if startErr == nil {
		startErr = h.waitAlive(ctx, socket, errLog)
	}
	if err := writeKeepingOwner(h.Paths.MyCnf, string(orig)); err != nil {
		return moved, fmt.Errorf("restoring %s: %w", h.Paths.MyCnf, err)
	}
	if startErr != nil {
		return moved, fmt.Errorf("%w%s: %s", startErr, aside, strings.Join(errorsSince(errLog, offset), "; "))
	}
	return moved, nil
}

// extract streams a backup's parts through xbstream into dir, decompressing.
func (h Restore) extract(ctx context.Context, st *s3store.Store, m api.Manifest, dir string, threads int) error {
	if len(m.Parts) == 0 {
		return fmt.Errorf("backup %s has no parts", m.BackupID)
	}
	cmd := exec.CommandContext(ctx, h.Paths.Xbstream, "-x", "--decompress", "--parallel="+strconv.Itoa(threads), "-C", dir)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	var out tailBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	rerr := bstore.ReadParts(ctx, st, m.Parts, in)
	in.Close()
	werr := cmd.Wait()
	if rerr != nil {
		return rerr
	}
	if werr != nil {
		return fmt.Errorf("xbstream: %v\n%s", werr, lastLines(out.String(), 10))
	}
	return nil
}

// resetAccountsSQL is init_file: one statement a line, no comments.
func resetAccountsSQL(pw map[string]string) string {
	lines := []string{
		fmt.Sprintf("ALTER USER 'root'@'localhost' IDENTIFIED BY '%s';", pw[userRoot]),
		fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'localhost' IDENTIFIED BY '%s';", userAgent, pw[userAgent]),
		fmt.Sprintf("ALTER USER '%s'@'localhost' IDENTIFIED BY '%s';", userAgent, pw[userAgent]),
		fmt.Sprintf("GRANT ALL PRIVILEGES ON *.* TO '%s'@'localhost' WITH GRANT OPTION;", userAgent),
		fmt.Sprintf("CREATE USER IF NOT EXISTS '%s'@'localhost' IDENTIFIED BY '%s' WITH MAX_USER_CONNECTIONS 3;", userExporter, pw[userExporter]),
		fmt.Sprintf("ALTER USER '%s'@'localhost' IDENTIFIED BY '%s';", userExporter, pw[userExporter]),
		fmt.Sprintf("GRANT PROCESS, REPLICATION CLIENT, SELECT ON *.* TO '%s'@'localhost';", userExporter),
	}
	return strings.Join(lines, "\n") + "\n"
}

func chownTree(root string, uid, gid int) error {
	return filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}

package mysql

import (
	"os"
	"path/filepath"
	"strings"
)

// LogFiles are the log files my.cnf names, by log source (docs/log-analysis.md 3.2). Relative
// names are under datadir, and unset ones get mysqld's own defaults, so a file the server does
// not write (general or audit off) is still named: the reader waits for it to appear.
func (e *Engine) LogFiles() (map[string]string, error) {
	opts, err := e.serverOptions()
	if err != nil {
		return nil, err
	}
	host, _ := os.Hostname()
	host, _, _ = strings.Cut(host, ".")
	dd := opts["datadir"]
	abs := func(p, def string) string {
		if p == "" {
			p = def
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(dd, p)
		}
		return filepath.Clean(p)
	}
	return map[string]string{
		"mysql_error":   abs(opts["log_error"], host+".err"),
		"mysql_slow":    abs(opts["slow_query_log_file"], host+"-slow.log"),
		"mysql_general": abs(opts["general_log_file"], host+".log"),
		"mysql_audit":   abs(opts["server_audit_file_path"], "server_audit.log"),
	}, nil
}

// BinlogIndex is the binlog index file my.cnf names (docs/log-analysis.md 3.2), "" when binlog
// is off. A relative log_bin is under datadir, as for PITR shipping.
func (e *Engine) BinlogIndex() (string, error) {
	opts, err := e.serverOptions()
	if err != nil {
		return "", err
	}
	if !binlogOn(opts) {
		return "", nil
	}
	base := opts["log_bin"]
	if base == "" || base == "ON" || base == "1" {
		base = filepath.Join(opts["datadir"], "binlog")
	} else if !filepath.IsAbs(base) {
		base = filepath.Join(opts["datadir"], base)
	}
	if idx := opts["log_bin_index"]; idx != "" {
		if !filepath.IsAbs(idx) {
			idx = filepath.Join(opts["datadir"], idx)
		}
		return filepath.Clean(idx), nil
	}
	return filepath.Clean(base + ".index"), nil
}

// BinlogFiles reads a binlog index: the files in order, relative names next to the index.
func BinlogFiles(index string) ([]string, error) {
	files, err := binlogIndex(index)
	if err != nil {
		return nil, err
	}
	for i, f := range files {
		if !filepath.IsAbs(f) {
			files[i] = filepath.Join(filepath.Dir(index), filepath.Base(f))
		}
	}
	return files, nil
}

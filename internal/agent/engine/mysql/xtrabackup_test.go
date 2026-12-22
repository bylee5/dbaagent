package mysql

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestReadCheckpoints(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "xtrabackup_checkpoints"), []byte("backup_type = incremental\nfrom_lsn = 100\nto_lsn = 250\nlast_lsn = 260\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "xtrabackup_info"), []byte("uuid = x\nbinlog_pos = filename 'binlog.000012', position '1234', GTID of the last change 'a1b2:1-77'\n"), 0o600)
	var m api.Manifest
	if err := readCheckpoints(dir, &m); err != nil {
		t.Fatal(err)
	}
	if m.FromLSN != "100" || m.ToLSN != "250" || m.Position.BinlogFile != "binlog.000012" || m.Position.BinlogPos != 1234 || m.Position.GTIDExecuted != "a1b2:1-77" {
		t.Fatalf("%+v", m)
	}
	os.WriteFile(filepath.Join(dir, "xtrabackup_checkpoints"), []byte("backup_type = full-backuped\n"), 0o600)
	if err := readCheckpoints(dir, &m); err == nil {
		t.Fatal("no to_lsn accepted")
	}
}

func TestChainOf(t *testing.T) {
	ms := []api.Manifest{ // newest first
		{BackupID: "i2", Method: api.MethodPhysical, Level: api.LevelIncremental},
		{BackupID: "i1", Method: api.MethodPhysical, Level: api.LevelIncremental},
		{BackupID: "f1", Method: api.MethodPhysical, Level: api.LevelFull},
		{BackupID: "f0", Method: api.MethodPhysical, Level: api.LevelFull},
	}
	var ids []string
	for _, m := range chainOf(ms) {
		ids = append(ids, m.BackupID)
	}
	if strings.Join(ids, ",") != "f1,i1,i2" {
		t.Fatalf("chain %v", ids)
	}
	if chainOf([]api.Manifest{{BackupID: "l", Method: api.MethodLogical}}) != nil {
		t.Fatal("logical backups make no chain")
	}
}

func TestResetAccountsSQL(t *testing.T) {
	s := resetAccountsSQL(map[string]string{userRoot: "r", userAgent: "a", userExporter: "e"})
	for _, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if !strings.HasSuffix(l, ";") || strings.Contains(l, "--") {
			t.Fatalf("init_file line %q", l)
		}
	}
	if !strings.Contains(s, "IDENTIFIED BY 'a'") || !strings.Contains(s, "'exporter'@'localhost' IDENTIFIED BY 'e'") {
		t.Fatal(s)
	}
}

// TestParseBackupManualFull: a backup job is a manual backup and never incremental, whatever
// an older controller sent.
func TestParseBackupManualFull(t *testing.T) {
	j := api.Job{Params: json.RawMessage(`{"engine":"mysql","method":"physical","level":"incremental","note":"x"}`)}
	if _, err := parseBackup(j); !errors.Is(err, api.ErrManualIncremental) {
		t.Fatalf("incremental job: %v", err)
	}
	j.Params = json.RawMessage(`{"engine":"mysql","method":"physical","level":"full","note":"x"}`)
	if _, err := parseBackup(j); err != nil {
		t.Fatalf("full job: %v", err)
	}
}

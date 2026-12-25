package mysql

import (
	"strings"
	"testing"
)

const rpmbuilderCnf = `# /etc/mysql/my.cnf
[mysqld]
port                                    = 3306                                    #기본:3306
socket                                  = /tmp/mysql.sock                         #기본:/tmp/mysql.sock
datadir                                 = /data/mysql/data
disable_log_bin                                                                   #기본:켜짐
gtid_mode                               = ON
log-error                               = /data/mysql/logs/error.log

[client]
port                                    = 3306
socket                                  = /tmp/mysql.sock
`

func TestServerOptions(t *testing.T) {
	o := ServerOptions(rpmbuilderCnf)
	if o["port"] != "3306" || o["socket"] != "/tmp/mysql.sock" || o["log_error"] != "/data/mysql/logs/error.log" {
		t.Fatalf("options: %v", o)
	}
	if _, ok := o["disable_log_bin"]; !ok || binlogOn(o) {
		t.Fatalf("disable_log_bin: %v", o)
	}
	if binlogOn(map[string]string{}) != true || binlogOn(map[string]string{"log_bin": "OFF"}) {
		t.Fatal("binlogOn defaults")
	}
}

func TestEditServer(t *testing.T) {
	out, err := EditServer(rpmbuilderCnf, map[string]string{"log_bin": "/data/mysql/binlog/mysql-bin", "port": "3307", "lower-case-table-names": "1"},
		[]string{"disable-log-bin"}, "dba-agent")
	if err != nil {
		t.Fatal(err)
	}
	o := ServerOptions(out)
	if !binlogOn(o) || o["log_bin"] != "/data/mysql/binlog/mysql-bin" || o["port"] != "3307" || o["lower_case_table_names"] != "1" {
		t.Fatalf("edited options: %v\n%s", o, out)
	}
	// [client] keeps its port; new options land in [mysqld], before the blank line
	if !strings.Contains(out, "[client]\nport                                    = 3306") {
		t.Fatalf("client section changed:\n%s", out)
	}
	if !strings.Contains(out, "#disable_log_bin") || !strings.Contains(out, "lower_case_table_names                  = 1  # dba-agent\n\n[client]") {
		t.Fatalf("layout:\n%s", out)
	}
	if _, err := EditServer("[client]\nuser=x\n", map[string]string{"a": "b"}, nil, ""); err == nil {
		t.Fatal("no [mysqld] accepted")
	}
	if _, err := EditServer(rpmbuilderCnf, map[string]string{"x": "1\n[client]"}, nil, ""); err == nil {
		t.Fatal("newline in value accepted")
	}
	// idempotent: applying the same edit again changes nothing
	again, _ := EditServer(out, map[string]string{"log_bin": "/data/mysql/binlog/mysql-bin", "port": "3307", "lower-case-table-names": "1"},
		[]string{"disable-log-bin"}, "dba-agent")
	if again != out {
		t.Fatalf("not idempotent:\n%s\n---\n%s", out, again)
	}
}

// TestEditServerTwoSections: a second [mysqld] section (the audit plugin block of the 9.7
// package) is edited where mysqld reads the option last; new options go to the first.
func TestEditServerTwoSections(t *testing.T) {
	in := "[mysqld]\nport = 3306\nserver_id = 1\n\n[client]\nport = 3306\n\n[mysqld]\nplugin-load-add = server_audit.so\nserver_id = 5\nloose-server_audit_logging = OFF\n"
	out, err := EditServer(in, map[string]string{"server_id": "7", "read_only": "ON", "loose_server_audit_logging": "ON"}, []string{"port"}, "")
	if err != nil {
		t.Fatal(err)
	}
	o := ServerOptions(out)
	if o["server_id"] != "7" || o["read_only"] != "ON" || o["loose_server_audit_logging"] != "ON" || o["port"] != "" {
		t.Fatalf("options %v\n%s", o, out)
	}
	if !strings.Contains(out, "server_id = 1\n") || !strings.Contains(out, "read_only                               = ON\n\n[client]\nport = 3306") ||
		!strings.Contains(out, "server_id                               = 7\n") || !strings.Contains(out, "[client]\nport = 3306") {
		t.Fatalf("layout:\n%s", out)
	}
}

func TestTemporaryPassword(t *testing.T) {
	log := "2026-12-09T10:00:00.1+09:00 6 [Note] [MY-010454] [Server] A temporary password is generated for root@localhost: a#B;c\"d\n" +
		"2026-12-09T10:00:01.1+09:00 6 [Note] [MY-010454] [Server] 루트 임시 비밀번호 root@localhost: second=pw\r\n"
	pw, err := TemporaryPassword(log)
	if err != nil || pw != "second=pw" {
		t.Fatalf("%q %v", pw, err)
	}
	if _, err := TemporaryPassword("[Note] nothing"); err == nil {
		t.Fatal("found a password in nothing")
	}
	if got := optionValue(`a#B;c"d\e`); got != `"a#B;c\"d\\e"` {
		t.Fatalf("optionValue: %s", got)
	}
}

func TestPasswordAndVersions(t *testing.T) {
	p, err := password()
	if err != nil || len(p) != 32 || strings.Trim(p, "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789") != "" {
		t.Fatalf("password %q %v", p, err)
	}
	if RepoFor("8.4.13.1") != "mysql84" || RepoFor("26.10.0") != "mysql2610" || RepoFor("9") != "" {
		t.Fatal("RepoFor")
	}
	if !sameSeries("8.4.13", "8.4.13.1") || sameSeries("8.4.13", "9.7.1") || sameSeries("8.4", "8.40.1") {
		t.Fatal("sameSeries")
	}
}

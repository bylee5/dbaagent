package mycnf

import (
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	c, err := Parse(strings.NewReader(`
# comment
[mysqld]
user=mysql
[client]
user = dba_agent
password="p#ss=word"
socket=/data/mysql/tmp/mysql.sock
port = 3307
!includedir /etc/my.cnf.d
[mysqldump]
password=other
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.User != "dba_agent" || c.Password != "p#ss=word" || c.Socket != "/data/mysql/tmp/mysql.sock" || c.Port != 3307 {
		t.Fatalf("%+v", c)
	}
	dsn := c.DSN("dba_controller")
	for _, want := range []string{"dba_agent:p#ss=word@unix(/data/mysql/tmp/mysql.sock)/dba_controller", "parseTime=true", "clientFoundRows=true"} {
		if !strings.Contains(dsn, want) {
			t.Errorf("dsn %q lacks %q", dsn, want)
		}
	}
}

func TestDSNTCPDefaults(t *testing.T) {
	c := Client{User: "u", Password: "p", Host: "db1"}
	if dsn := c.DSN(""); !strings.HasPrefix(dsn, "u:p@tcp(db1:3306)/") {
		t.Fatal(dsn)
	}
}

func TestParseRequiresUser(t *testing.T) {
	if _, err := Parse(strings.NewReader("[client]\npassword=x\n")); err == nil {
		t.Fatal("missing user accepted")
	}
}

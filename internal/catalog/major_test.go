package catalog

import "testing"

func TestRepoForVersion(t *testing.T) {
	for _, c := range []struct{ pkg, ver, want string }{
		{"mysql", "8.4.13", "mysql84"}, {"mysql", "8.4.13.1", "mysql84"}, {"mysql", "26.10.0", "mysql2610"},
		{"mongodb", "8.3.16", "mongodb83"}, {"mongodb", "9.0.1", "mongodb90"},
		{"mongosh", "2.14.0", "mongosh2"}, {"mongodb-tools", "100.12.0", "mongodb-tools100"},
		{"mysqld-exporter", "0.17.2", "mysqld-exporter0"}, {"node-exporter", "1.9.1", "node-exporter1"},
		{"datadog-agent", "7.60.0", "datadog-agent7"},
		{"mysql-shell", "8.4.4", ""}, {"unknown", "1.0", ""}, {"mysql", "x", ""},
	} {
		if got := RepoForVersion(c.pkg, c.ver); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.pkg, c.ver, got, c.want)
		}
	}
}

func TestCheckMajorPath(t *testing.T) {
	for _, c := range []struct {
		pkg, from, to string
		ok            bool
	}{
		{"mysql", "mysql84", "mysql97", true},
		{"mysql", "mysql97", "mysql2610", true},
		{"mysql", "mysql84", "mysql2610", false}, // two steps
		{"mysql", "mysql97", "mysql84", false},
		{"mongodb", "mongodb83", "mongodb90", true},
		{"mongodb", "mongodb90", "mongodb83", false},
		{"mongodb", "mongodb83", "mysql97", false},
		{"mongosh", "mongosh2", "mongosh3", true},
		{"mongosh", "mongosh2", "mongosh4", true},
		{"mongosh", "mongosh2", "mongosh2", false},
		{"mongosh", "mongosh2", "mongosh1", false},
		{"node-exporter", "node-exporter1", "node-exporter2", true},
		{"mysql-shell", "mysqlsh", "mysqlsh1", false},
		{"mongosh", "mongosh2", "node-exporter3", false},
	} {
		err := CheckMajorPath(c.pkg, c.from, c.to)
		if (err == nil) != c.ok {
			t.Errorf("%s %s → %s: %v", c.pkg, c.from, c.to, err)
		}
	}
	if NextMajor("mysql84") != "mysql97" || NextMajor("mongosh2") != "mongosh3" || NextMajor("mongodb-tools100") != "mongodb-tools101" || NextMajor("mysqlsh") != "" {
		t.Fatal("NextMajor")
	}
}

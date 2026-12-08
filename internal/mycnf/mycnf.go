// Package mycnf reads MySQL client option files ([client] section), the format used for
// /etc/dba-controller/secrets/mysql.cnf and /etc/dba-agent/secrets/mysql.cnf (DESIGN 3.5.2).
package mycnf

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

// Client holds the connection options of a [client] section.
type Client struct {
	User     string
	Password string
	Host     string
	Port     int
	Socket   string
	Database string
}

// Load reads the [client] section of path. Permissions are the caller's responsibility to
// check; the file is expected to be 0600.
func Load(path string) (Client, error) {
	f, err := os.Open(path)
	if err != nil {
		return Client{}, err
	}
	defer f.Close()
	c, err := Parse(f)
	if err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse reads the [client] section. Other sections, comments and !include lines are ignored.
func Parse(r io.Reader) (Client, error) {
	var c Client
	in := false
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "" || line[0] == '#' || line[0] == ';' || line[0] == '!':
			continue
		case line[0] == '[':
			in = strings.EqualFold(strings.Trim(line, "[] \t"), "client")
			continue
		case !in:
			continue
		}
		k, v, _ := strings.Cut(line, "=")
		k = strings.ReplaceAll(strings.ToLower(strings.TrimSpace(k)), "-", "_")
		v = unquote(strings.TrimSpace(v))
		switch k {
		case "user":
			c.User = v
		case "password":
			c.Password = v
		case "host":
			c.Host = v
		case "port":
			p, err := strconv.Atoi(v)
			if err != nil {
				return c, fmt.Errorf("line %d: port: %w", n, err)
			}
			c.Port = p
		case "socket":
			c.Socket = v
		case "database":
			c.Database = v
		}
	}
	if err := sc.Err(); err != nil {
		return c, err
	}
	if c.User == "" {
		return c, fmt.Errorf("[client] user is missing")
	}
	return c, nil
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	return v
}

// DSN builds a go-sql-driver DSN. database overrides the file's database if not empty.
// A socket wins over host/port, like the mysql client does for localhost.
func (c Client) DSN(database string) string {
	cfg := mysql.NewConfig()
	cfg.User, cfg.Passwd = c.User, c.Password
	switch {
	case c.Socket != "":
		cfg.Net, cfg.Addr = "unix", c.Socket
	default:
		host, port := c.Host, c.Port
		if host == "" {
			host = "127.0.0.1"
		}
		if port == 0 {
			port = 3306
		}
		cfg.Net, cfg.Addr = "tcp", net.JoinHostPort(host, strconv.Itoa(port))
	}
	cfg.DBName = c.Database
	if database != "" {
		cfg.DBName = database
	}
	cfg.ParseTime = true
	cfg.Loc = time.UTC
	cfg.ClientFoundRows = true // UPDATE reports matched rows, not changed rows
	cfg.Timeout = 10 * time.Second
	cfg.Params = map[string]string{"time_zone": "'+00:00'"}
	return cfg.FormatDSN()
}

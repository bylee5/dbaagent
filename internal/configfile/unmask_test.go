package configfile

import (
	"strings"
	"testing"
)

func TestUnmask(t *testing.T) {
	pw := []string{"password"}
	cases := []struct {
		name, format  string
		secrets       []string
		orig, current string
		want          string // "" = orig
		missing       string // the missing keys, joined
		wantErr       bool
	}{
		{name: "ini", format: INI, secrets: pw,
			orig:    "[mysqld]\nport = 3306\npassword = old  # c\n[client]\npassword=\"x y\"\n",
			current: "[client]\npassword=\"new2\"\n[mysqld]\nport = 3307\npassword = new1  # c\n",
			want:    "[mysqld]\nport = 3306\npassword = new1  # c\n[client]\npassword=\"new2\"\n"},
		{name: "ini repeated key", format: INI, secrets: pw,
			orig:    "[a]\npassword=1\npassword=2\npassword=3\n",
			current: "[a]\npassword=x\npassword=y\n",
			want:    "[a]\npassword=x\npassword=y\npassword=y\n"},
		{name: "ini missing", format: INI, secrets: pw,
			orig: "[mysqld]\npassword=1\n[client]\npassword=2\n", current: "[mysqld]\npassword=9\n", missing: "[client] password"},
		{name: "env", format: Env, secrets: []string{"secret"},
			orig:    "export API_SECRET=\"a\"\nDSN=mysql://u:p1@h/db and mongodb://v:p2@g\nPLAIN=1\n",
			current: "API_SECRET=\"b\"\nDSN=mysql://u:q1@h/db and mongodb://v:q2@g\n",
			want:    "export API_SECRET=\"b\"\nDSN=mysql://u:q1@h/db and mongodb://v:q2@g\nPLAIN=1\n"},
		{name: "env uri short", format: Env, secrets: pw,
			orig: "DSN=mysql://u:p1@h\n", current: "DSN=mysql://h\n", missing: "DSN (URI password)"},
		{name: "yaml", format: YAML, secrets: pw,
			orig:    "net:\n  port: 27017\nsecurity:\n  keyFile: /k\n  ldap:\n    bind:\n      queryPassword: 'it''s'   # c\nlist:\n  - password: a\n  - password: b\n",
			current: "security:\n  ldap:\n    bind:\n      queryPassword: \"now\"\nlist:\n  - password: A\n  - password: B\n",
			want:    "net:\n  port: 27017\nsecurity:\n  keyFile: /k\n  ldap:\n    bind:\n      queryPassword: \"now\"\nlist:\n  - password: \"A\"\n  - password: \"B\"\n"},
		{name: "yaml missing", format: YAML, secrets: pw,
			orig: "a:\n  password: x\n", current: "b: 1\n", missing: "a.password"},
		{name: "text", format: Text, orig: "password=x\n", current: "", want: "password=x\n"},
		{name: "nothing masked", format: INI, secrets: pw, orig: "[a]\nb=1\n", current: "", want: "[a]\nb=1\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			copy := RedactAs(c.format, c.secrets, c.orig)
			got, missing, err := Unmask(c.format, c.secrets, copy, c.current)
			if c.wantErr {
				if err == nil {
					t.Fatalf("want error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unmask: %v (copy %q)", err, copy)
			}
			if c.missing != "" {
				if strings.Join(missing, ", ") != c.missing {
					t.Fatalf("missing = %q, want %q", missing, c.missing)
				}
				return
			}
			if len(missing) > 0 {
				t.Fatalf("missing %v", missing)
			}
			want := c.want
			if want == "" {
				want = c.orig
			}
			if got != want {
				t.Fatalf("got\n%s\nwant\n%s", got, want)
			}
		})
	}
}

func TestUnmaskChangedKeys(t *testing.T) {
	copy := RedactAs(INI, []string{"password"}, "[a]\npassword=1\n")
	// the keys to mask grew since: "pass" also masks "passphrase"... here the check catches
	// a copy that does not mask back
	if _, _, err := Unmask(INI, []string{"password", "port"}, copy+"port=3306\n", "[a]\npassword=2\n"); err == nil {
		t.Fatal("want a mask-back error")
	}
}

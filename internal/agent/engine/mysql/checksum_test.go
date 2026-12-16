package mysql

import (
	"context"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/s3store"
)

// TestDumpChecksum: a dump of a server without tables carries no checksums, and loadDump
// refuses checksum then; dumps without the field (older mysqlsh) keep it on.
func TestDumpChecksum(t *testing.T) {
	ctx := context.Background()
	st, err := s3store.NewLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, meta string
		want       bool
	}{
		{"with", `{"schemas":["app"],"checksum":true}`, true},
		{"without", `{"schemas":[],"checksum":false}`, false},
		{"old", `{"schemas":["app"]}`, true},
	} {
		if err := st.Put(ctx, c.name+"/data/@.json", strings.NewReader(c.meta)); err != nil {
			t.Fatal(err)
		}
		if got := dumpChecksum(ctx, st, c.name+"/data"); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
	if !dumpChecksum(ctx, st, "missing/data") {
		t.Error("a missing @.json must leave checksum on (loadDump reports the real problem)")
	}
}

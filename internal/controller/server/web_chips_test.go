package server

import (
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestVersionChips(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"mysql 8.4.13", `mysql <span class="chip ver">8.4.13</span>`},
		{"mongodb-tools → 100.14.0 1대", `mongodb-tools → <span class="chip ver">100.14.0</span> 1대`},
		{"agent 0.1.1 (최신)", `agent <span class="chip ver">0.1.1</span> (최신)`},
		{"2:8.4.13-1.DBA", `<span class="chip ver">2:8.4.13-1.DBA</span>`},
		{"<b>없음</b>", `&lt;b&gt;없음&lt;/b&gt;`},
	} {
		if got := string(verText(c.in)); got != c.want {
			t.Errorf("verText(%q) = %s, want %s", c.in, got, c.want)
		}
	}
	for _, c := range []struct{ from, to, want string }{
		{"0.17.2", "0.21.0", `<span class="chip ver">0.17.2 → 0.21.0</span>`},
		{"", "0.21.0", `<span class="chip ver">0.21.0</span>`},
		{"0.17.2", "", `<span class="chip ver">0.17.2</span>`},
		{"", "", ``},
	} {
		if got := string(verToChip(c.from, c.to)); got != c.want {
			t.Errorf("verToChip(%q, %q) = %s, want %s", c.from, c.to, got, c.want)
		}
	}
	if jobKo(api.JobRolledBack) != "롤백됨" || jobKo("NEW") != "NEW" || backupKo("failed") != "실패" {
		t.Error("state labels")
	}
}

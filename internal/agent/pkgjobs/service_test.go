package pkgjobs

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/agent/pkgmgr"
	"github.com/bylee5/dbaagent/internal/api"
)

type svcPkg struct{ pkgmgr.Provider }

func (svcPkg) Installed(_ context.Context, name string) (*pkgmgr.NEVRA, error) {
	return &pkgmgr.NEVRA{Name: name, Version: "1"}, nil
}

type svcSys struct{ System }

func (svcSys) UnitStatus(context.Context, string) (bool, bool) { return true, true }

// TestServiceStartWaitsForEngine: a started engine counts once it answers, not when its unit
// is active.
func TestServiceStartWaitsForEngine(t *testing.T) {
	calls := 0
	h := Service{Pkg: svcPkg{}, Sys: svcSys{}, Stopped: NewStopped(t.TempDir()), Wait: 3 * time.Second,
		Alive: map[string]func(context.Context) error{api.EngineMySQL: func(context.Context) error {
			calls++
			if calls < 2 {
				return errors.New("dial unix /tmp/mysql.sock: no such file")
			}
			return nil
		}}}
	p, _ := json.Marshal(api.ServiceParams{Program: api.EngineMySQL, Action: api.ActionStart})
	j := api.Job{ID: "j1", Params: p}
	if err := h.Postcheck(context.Background(), j, func(string, float64) {}); err != nil || calls != 2 {
		t.Fatalf("postcheck: %v after %d calls", err, calls)
	}
	h.Wait = time.Millisecond
	h.Alive[api.EngineMySQL] = func(context.Context) error { return errors.New("refused") }
	if err := h.Postcheck(context.Background(), j, func(string, float64) {}); err == nil || !strings.Contains(err.Error(), "does not answer") {
		t.Fatalf("never answers: %v", err)
	}
}

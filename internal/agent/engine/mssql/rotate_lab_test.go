package mssql

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/agent/credrotate"
	"github.com/bylee5/dbaagent/internal/api"
)

func (m *memEscrow) GetSecret(_ context.Context, name string, version int) (api.SecretValue, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	vs := m.v[name]
	if len(vs) == 0 {
		return api.SecretValue{}, errors.New("no secret " + name)
	}
	if version == 0 {
		version = len(vs)
	}
	return api.SecretValue{Name: name, Version: version, Value: vs[version-1]}, nil
}

// TestLabRotate gives dba_agent and dba_exporter new passwords on the lab server
// (docs/credential-rotate.md 4.3): the new ones log in, the old ones do not, the escrow
// holds the new ones and the files are rewritten.
func TestLabRotate(t *testing.T) {
	e, esc := adoptLab(t)
	ctx := context.Background()
	x := Exporter{Engine: e, Config: filepath.Join(t.TempDir(), "sql_exporter.yml")}
	if err := x.SetupExporter(ctx); err != nil {
		t.Fatal(err)
	}
	r := Rotator{X: x}
	old := map[string]string{}
	for _, a := range r.Accounts() {
		pw, err := r.Current(ctx, a)
		if err != nil || pw == "" {
			t.Fatalf("%s: %v", a, err)
		}
		old[a] = pw
	}
	h := credrotate.Handler{Engines: map[string]credrotate.Rotator{api.EngineMSSQL: r}, Escrow: esc}
	j := api.Job{ID: "j-rot", Type: "credential_rotate", Params: json.RawMessage(`{"engine":"mssql"}`)}
	p := func(string, float64) {}
	if err := h.Precheck(ctx, j, p); err != nil {
		t.Fatal("precheck:", err)
	}
	out, err := h.Run(ctx, j, p)
	if err != nil {
		t.Fatalf("run: %v %s", err, out)
	}
	t.Logf("result %s", out)
	for _, a := range r.Accounts() {
		if strings.Contains(string(out), old[a]) {
			t.Fatal("result holds a password")
		}
		pw, _ := r.Current(ctx, a)
		latest, _ := esc.GetSecret(ctx, SecretName(a), 0)
		if pw == old[a] || pw != latest.Value {
			t.Fatalf("%s: file and escrow differ or unchanged", a)
		}
		if err := r.Check(ctx, a, pw); err != nil {
			t.Fatalf("%s new: %v", a, err)
		}
		if err := r.Check(ctx, a, old[a]); err == nil {
			t.Fatalf("%s: the old password still logs in", a)
		}
	}
	if _, err := e.Open(ctx, ""); err != nil {
		t.Fatal("dba_agent after rotation:", err)
	}
}

package mssql

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestLabInstallConfigure runs the SQL part of mssql_install's CONFIGURE on the lab server as if
// setup had just finished (docs/mssql-install.md 6): the standard settings, dba_agent, sa
// disabled, then POSTCHECK. sa is enabled again at the end for the other lab tests.
func TestLabInstallConfigure(t *testing.T) {
	addr, sa := labServer(t)
	ctx := context.Background()
	esc := &memEscrow{}
	e := &Engine{Server: addr, Secrets: filepath.Join(t.TempDir(), "mssql.cnf"), Escrow: esc, Lock: &sync.Mutex{}}
	h := Install{Engine: e}
	t.Cleanup(func() { // sa back on, through dba_agent
		db, err := e.Open(ctx, "master")
		if err != nil {
			t.Errorf("cleanup: connect as %s: %v (enable sa by hand)", Login, err)
			return
		}
		defer db.Close()
		if _, err := db.ExecContext(ctx, `ALTER LOGIN [sa] ENABLE`); err != nil {
			t.Errorf("cleanup: enable sa: %v", err)
		}
	})

	var res api.MSSQLInstallResult
	if err := h.configure(ctx, addr, sa, &res, func(string, float64) {}); err != nil {
		t.Fatal(err)
	}
	if res.Login != Login || res.SecretVersion != 1 || !res.SADisabled {
		t.Fatalf("%+v", res)
	}
	if a, err := ReadAccount(e.Secrets); err != nil || a.Password != esc.v[SecretName(Login)][0] {
		t.Fatalf("account file does not hold the escrowed password: %v", err)
	}
	if _, err := open(ctx, DSN(addr, "sa", sa, "master")); err == nil {
		t.Fatal("sa still logs in")
	}
	info, saOff, err := h.inspect(ctx)
	if err != nil || !saOff {
		t.Fatalf("inspect: %+v %v %v", info, saOff, err)
	}
	db, err := e.Open(ctx, "master")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for opt, want := range map[string]int{"backup compression default": 1, "backup checksum default": 1,
		"cost threshold for parallelism": 50, "optimize for ad hoc workloads": 1, "remote admin connections": 1} {
		var v int
		if err := db.QueryRowContext(ctx, `SELECT CAST(value_in_use AS int) FROM sys.configurations WHERE name = @p1`, opt).Scan(&v); err != nil || v != want {
			t.Errorf("%s = %d (%v), want %d", opt, v, err, want)
		}
	}
	// POSTCHECK with the edition the lab server has
	p := api.MSSQLInstallParams{Edition: api.EditionDeveloper}
	if err := p.Normalize(); err != nil {
		t.Fatal(err)
	}
	if err := h.check(ctx, p, info.Version, &res); err != nil {
		t.Logf("check (lab edition %q): %v", info.Edition, err)
	}
	t.Logf("configured %s %s, sa disabled, %s escrowed", info.Edition, info.Version, Login)
}

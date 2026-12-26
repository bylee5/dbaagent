package mssqlpatch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

const tsv = "SQLServer2022-KB5000001-x64.exe\tKB5000001\tCU\t16.0.4175.1\tCU19\t16.0.1000.6\t16.0.4174.9\t2026-05-15\n"

func TestRepoAndCache(t *testing.T) {
	asked := 0
	fail := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/windows/mssql2022-patch/PATCHES.tsv":
			asked++
			if fail {
				http.Error(w, "down", http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write([]byte(tsv))
		case "/windows/mssql2022-patch/SHA256SUMS":
			_, _ = w.Write([]byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789ABCDEF  SQLServer2022-KB5000001-x64.exe\n"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	r := Repo{BaseURL: srv.URL}
	ctx := context.Background()
	ps, err := r.List(ctx, 16)
	if err != nil || len(ps) != 1 || ps[0].KB != "KB5000001" {
		t.Fatalf("%+v %v", ps, err)
	}
	if ps, err := r.List(ctx, 15); err != nil || ps != nil {
		t.Fatalf("no 2019 file: %+v %v", ps, err)
	}
	if _, err := r.List(ctx, 14); err == nil {
		t.Fatal("2017 has no repository")
	}
	sums, err := r.Sums(ctx, 16)
	if err != nil || sums["SQLServer2022-KB5000001-x64.exe"] != "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" {
		t.Fatalf("%v %v", sums, err)
	}
	if _, err := (Repo{BaseURL: "http://repo.example.com"}).Base(16); err == nil {
		t.Fatal("http to a non-loopback host")
	}

	now := time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC)
	c := &Cache{Repo: r, Now: func() time.Time { return now }}
	asked = 0
	if ps, at := c.Patches(ctx, 16); len(ps) != 1 || !at.Equal(now) {
		t.Fatalf("%+v %v", ps, at)
	}
	now = now.Add(time.Hour)
	c.Patches(ctx, 16)
	if asked != 1 {
		t.Fatalf("asked %d times within 6h", asked)
	}
	now = now.Add(6 * time.Hour)
	fail = true
	if ps, at := c.Patches(ctx, 16); len(ps) != 1 || !at.Equal(now.Add(-7*time.Hour)) || asked != 2 {
		t.Fatalf("a failed lookup keeps the last answer: %+v %v %d", ps, at, asked)
	}
	now = now.Add(10 * time.Minute)
	c.Patches(ctx, 16)
	if asked != 2 {
		t.Fatalf("asked again before the retry: %d", asked)
	}
}

func TestRebootPendingRuns(t *testing.T) {
	on, why := RebootPending()
	t.Logf("reboot pending %v %v", on, why)
	if on != (len(why) > 0) {
		t.Fatal("pending without a reason")
	}
}

func TestFreeBytes(t *testing.T) {
	n, err := FreeBytes(t.TempDir())
	if err != nil || n == 0 {
		t.Fatalf("%d %v", n, err)
	}
}

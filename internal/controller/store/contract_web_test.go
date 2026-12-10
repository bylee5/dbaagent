package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestContractAuditList(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		for i, e := range []AuditEntry{
			{Actor: "ben", Action: "job.create", Target: "j1", Env: api.EnvDev, Params: json.RawMessage(`{"via":"web"}`)},
			{Actor: "ann", Action: "web.login"},
			{Actor: "ben", Action: "job.cancel", Target: "j1", Env: api.EnvDev},
			{Actor: "ben", Action: "job.create", Target: "j2", Env: api.EnvProd},
		} {
			e.Time = t0.Add(time.Duration(i) * time.Minute)
			if err := s.AppendAudit(ctx, e); err != nil {
				t.Fatal(err)
			}
		}
		all, err := s.ListAudit(ctx, AuditFilter{})
		if err != nil || len(all) != 4 || all[0].Target != "j2" || all[3].Action != "job.create" || all[0].ID <= all[1].ID {
			t.Fatalf("all %+v %v", all, err)
		}
		if string(all[3].Params) != `{"via": "web"}` && string(all[3].Params) != `{"via":"web"}` {
			t.Fatalf("params %s", all[3].Params)
		}
		if !all[3].Time.Equal(t0) {
			t.Fatalf("time %v", all[3].Time)
		}
		check := func(name string, f AuditFilter, want ...string) {
			t.Helper()
			got, err := s.ListAudit(ctx, f)
			if err != nil {
				t.Fatal(err)
			}
			var acts []string
			for _, e := range got {
				acts = append(acts, e.Actor+"/"+e.Action+"/"+e.Target)
			}
			if len(acts) != len(want) {
				t.Fatalf("%s: %v, want %v", name, acts, want)
			}
			for i := range want {
				if acts[i] != want[i] {
					t.Fatalf("%s: %v, want %v", name, acts, want)
				}
			}
		}
		check("actor", AuditFilter{Actor: "ann"}, "ann/web.login/")
		check("action", AuditFilter{Action: "job.create"}, "ben/job.create/j2", "ben/job.create/j1")
		check("target+env", AuditFilter{Target: "j1", Env: api.EnvDev}, "ben/job.cancel/j1", "ben/job.create/j1")
		check("since/until", AuditFilter{Since: t0.Add(time.Minute), Until: t0.Add(3 * time.Minute)}, "ben/job.cancel/j1", "ann/web.login/")
		check("limit", AuditFilter{Limit: 1}, "ben/job.create/j2")
		check("before", AuditFilter{BeforeID: all[1].ID, Limit: 1}, "ann/web.login/")
	})
}

func newWebUser(name string) WebUser {
	return WebUser{User: name, PasswordHash: "h1", MustChangePassword: true, CreatedBy: "root", CreatedAt: t0, UpdatedAt: t0}
}

func TestContractWebUsers(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		if err := s.CreateWebUser(ctx, newWebUser("ann")); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateWebUser(ctx, newWebUser("ann")); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate: %v", err)
		}
		if _, err := s.GetWebUser(ctx, "ghost"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("ghost: %v", err)
		}
		for _, err := range []error{
			s.SetWebPassword(ctx, "ghost", "h", false, t0),
			s.SetWebTOTP(ctx, "ghost", "k", []byte("w"), []byte("c"), t0),
			s.SetWebUserDisabled(ctx, "ghost", true, t0),
			s.WebLoginSucceeded(ctx, "ghost", 0, t0),
		} {
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("update of ghost: %v", err)
			}
		}
		u, err := s.GetWebUser(ctx, "ann")
		if err != nil || u.PasswordHash != "h1" || !u.MustChangePassword || u.Enrolled() || u.Locked(t0) || u.LastLoginAt != nil {
			t.Fatalf("new user %+v %v", u, err)
		}

		// lockout: the 3rd failure in a row locks for 15 minutes and restarts the count
		for i := 1; i <= 3; i++ {
			u, err = s.WebLoginFailed(ctx, "ann", t0, 3, 15*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if i < 3 && (u.FailedCount != i || u.LockedUntil != nil) {
				t.Fatalf("failure %d: %+v", i, u)
			}
		}
		if u.FailedCount != 0 || !u.Locked(t0.Add(14*time.Minute)) || u.Locked(t0.Add(15*time.Minute)) {
			t.Fatalf("locked %+v", u)
		}
		if err := s.SetWebPassword(ctx, "ann", "h2", false, t0.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if u, _ = s.GetWebUser(ctx, "ann"); u.PasswordHash != "h2" || u.MustChangePassword || u.LockedUntil != nil || !u.UpdatedAt.Equal(t0.Add(time.Hour)) {
			t.Fatalf("after password: %+v", u)
		}

		// TOTP: enroll, steps only move forward, clearing resets
		if err := s.SetWebTOTP(ctx, "ann", "k1", []byte("wrapped"), []byte("cipher"), t0); err != nil {
			t.Fatal(err)
		}
		if _, err := s.WebLoginFailed(ctx, "ann", t0, 5, time.Minute); err != nil {
			t.Fatal(err)
		}
		if err := s.WebLoginSucceeded(ctx, "ann", 100, t0); err != nil {
			t.Fatal(err)
		}
		if err := s.WebLoginSucceeded(ctx, "ann", 100, t0); !errors.Is(err, ErrConflict) {
			t.Fatalf("reused step: %v", err)
		}
		if err := s.WebLoginSucceeded(ctx, "ann", 99, t0); !errors.Is(err, ErrConflict) {
			t.Fatalf("older step: %v", err)
		}
		u, _ = s.GetWebUser(ctx, "ann")
		if !u.Enrolled() || u.TOTPKeyID != "k1" || string(u.TOTPWrapped) != "wrapped" || u.TOTPLastStep != 100 || u.FailedCount != 0 || u.LastLoginAt == nil {
			t.Fatalf("enrolled %+v", u)
		}
		if ids, _ := s.SecretKeyIDs(ctx); len(ids) != 1 || ids[0] != "k1" {
			t.Fatalf("key ids %v", ids)
		}
		n, err := s.RewrapSecrets(ctx, func(r SecretRecord) (string, []byte, error) {
			if r.AgentID != "web:ann" || r.Name != "totp" || string(r.WrappedDEK) != "wrapped" {
				t.Errorf("record %+v", r)
			}
			return "k2", []byte("rewrapped"), nil
		})
		if err != nil || n != 1 {
			t.Fatalf("rewrap %d %v", n, err)
		}
		if u, _ = s.GetWebUser(ctx, "ann"); u.TOTPKeyID != "k2" || string(u.TOTPWrapped) != "rewrapped" || string(u.TOTPCipher) != "cipher" {
			t.Fatalf("after rewrap %+v", u)
		}
		if err := s.SetWebTOTP(ctx, "ann", "", nil, nil, t0); err != nil {
			t.Fatal(err)
		}
		if u, _ = s.GetWebUser(ctx, "ann"); u.Enrolled() || u.TOTPKeyID != "" || u.TOTPLastStep != 0 {
			t.Fatalf("cleared %+v", u)
		}
		if ids, _ := s.SecretKeyIDs(ctx); len(ids) != 0 {
			t.Fatalf("key ids after clear %v", ids)
		}

		if err := s.SetWebUserDisabled(ctx, "ann", true, t0); err != nil {
			t.Fatal(err)
		}
		if err := s.CreateWebUser(ctx, newWebUser("ben")); err != nil {
			t.Fatal(err)
		}
		list, err := s.ListWebUsers(ctx)
		if err != nil || len(list) != 2 || list[0].User != "ann" || !list[0].Disabled || list[1].Disabled {
			t.Fatalf("list %+v %v", list, err)
		}
	})
}

func TestContractWebSessions(t *testing.T) {
	forEach(t, func(t *testing.T, s Store) {
		mk := func(id, user, stage string, created time.Time) WebSession {
			return WebSession{IDHash: id, User: user, Stage: stage, CSRF: "c-" + id, CreatedAt: created, LastSeen: created,
				ExpiresAt: created.Add(12 * time.Hour), IP: "10.0.0.1", UserAgent: "test"}
		}
		for _, x := range []WebSession{
			mk("s1", "ann", SessionFull, t0),
			mk("s2", "ann", SessionFull, t0),
			mk("s3", "ann", SessionPartial, t0),
			mk("s4", "ben", SessionFull, t0.Add(-13*time.Hour)), // past its absolute limit
		} {
			if err := s.CreateWebSession(ctx, x); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.CreateWebSession(ctx, mk("s1", "x", SessionFull, t0)); !errors.Is(err, ErrConflict) {
			t.Fatalf("duplicate id: %v", err)
		}
		got, err := s.GetWebSession(ctx, "s1")
		if err != nil || got.User != "ann" || got.CSRF != "c-s1" || !got.ExpiresAt.Equal(t0.Add(12*time.Hour)) || got.UserAgent != "test" {
			t.Fatalf("get %+v %v", got, err)
		}
		if _, err := s.GetWebSession(ctx, "nope"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing: %v", err)
		}
		if err := s.TouchWebSession(ctx, "s1", t0.Add(20*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if err := s.TouchWebSession(ctx, "nope", t0); !errors.Is(err, ErrNotFound) {
			t.Fatalf("touch missing: %v", err)
		}
		counts, err := s.CountWebSessions(ctx, t0)
		if err != nil || counts["ann"] != 2 || counts["ben"] != 0 {
			t.Fatalf("counts %v %v", counts, err)
		}
		// at t0+31m: s2 and s3 idle since t0 (cutoff t0+1m), s4 expired, s1 touched at t0+20m
		n, err := s.DeleteExpiredWebSessions(ctx, t0.Add(31*time.Minute), t0.Add(time.Minute))
		if err != nil || n != 3 {
			t.Fatalf("expired %d %v", n, err)
		}
		if _, err := s.GetWebSession(ctx, "s1"); err != nil {
			t.Fatalf("s1 should stay: %v", err)
		}
		if err := s.CreateWebSession(ctx, mk("s5", "ann", SessionFull, t0)); err != nil {
			t.Fatal(err)
		}
		if n, err := s.DeleteWebSessions(ctx, "ann"); err != nil || n != 2 {
			t.Fatalf("delete user sessions %d %v", n, err)
		}
		if err := s.DeleteWebSession(ctx, "s1"); err != nil {
			t.Fatalf("deleting a deleted session: %v", err)
		}
	})
}

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// TestPGStandbyCredentials: a standby refuses credential_rotate, and a rotation that ends on
// the source copies its escrow values to the standby's vault with a secret_restore there
// (docs/credential-rotate.md 7).
func TestPGStandbyCredentials(t *testing.T) {
	f := newPGFixture(t)
	f.agent("a1", "db-stg-01", "19.0-3.DBA", &api.Replication{Role: api.RolePrimary, Replicas: []string{"10.0.0.2 db-stg-02 streaming"}})
	f.agent("a2", "db-stg-02", "19.0-3.DBA", &api.Replication{Role: api.RoleReplica, Source: "db-stg-01:5432", IO: "Yes", SQL: "Yes"})
	f.agent("a3", "db-stg-03", "19.0-3.DBA", &api.Replication{Role: api.RoleStandalone})

	create := func(host, typ string) (int, string) {
		t.Helper()
		params, _ := json.Marshal(api.CredentialRotateParams{Engine: api.EnginePostgreSQL})
		b, _ := json.Marshal(api.CreateJobRequest{Hostname: host, Type: typ, Params: params})
		r := httptest.NewRequest(http.MethodPost, "/v1/jobs", bytes.NewReader(b))
		r = r.WithContext(context.WithValue(r.Context(), opCtxKey{}, operator{User: "op", Roles: mustRoles(t, f.st, "op")}))
		w := httptest.NewRecorder()
		f.s.handleCreateJob(w, r)
		return w.Code, w.Body.String()
	}
	if code, body := create("db-stg-02", policy.JobCredentialRotate); code != http.StatusBadRequest || !strings.Contains(body, "standby of db-stg-01") {
		t.Fatalf("rotate on the standby: %d %s", code, body)
	}
	if code, body := create("db-stg-01", policy.JobCredentialRotate); code != http.StatusCreated {
		t.Fatalf("rotate on the source: %d %s", code, body)
	}
	if code, body := create("db-stg-02", policy.JobSecretRestore); code != http.StatusCreated {
		t.Fatalf("secret_restore on the standby: %d %s", code, body)
	}

	for _, a := range []string{"dba_agent", "dba_exporter"} {
		name := api.CredentialSecret(api.EnginePostgreSQL, a)
		_, _ = f.s.putSecret(f.ctx, "a1", name, "op", "new-"+a)
		_, _ = f.s.putSecret(f.ctx, "a2", name, "op", "old-"+a)
	}
	_, _ = f.s.putSecret(f.ctx, "a2", "postgresql.dba_exporter", "op", "new-dba_exporter") // already the same
	params, _ := json.Marshal(api.CredentialRotateParams{Engine: api.EnginePostgreSQL})
	rot := api.Job{ID: "j-rot", Type: policy.JobCredentialRotate, AgentID: "a1", Hostname: "db-stg-01", Env: api.EnvStg, Params: params, State: api.JobSucceeded}
	restores := func() []api.Job {
		all, _ := f.st.ListJobs(f.ctx, store.JobFilter{AgentID: "a2"})
		var out []api.Job
		for _, j := range all {
			if j.Type == policy.JobSecretRestore && j.CreatedBy == "controller" {
				out = append(out, j)
			}
		}
		return out
	}
	f.s.pgCredentialsEnded(f.ctx, rot)
	rs := restores()
	if len(rs) != 1 {
		t.Fatalf("restores: %+v", rs)
	}
	var rp api.CredentialRotateParams
	_ = json.Unmarshal(rs[0].Params, &rp)
	if rp.Engine != api.EnginePostgreSQL || len(rp.Accounts) != 1 || rp.Accounts[0] != "dba_agent" {
		t.Fatalf("restore params: %+v", rp)
	}
	if sv, err := f.s.openSecret(f.ctx, "a2", "postgresql.dba_agent", 0); err != nil || sv.Value != "new-dba_agent" {
		t.Fatalf("standby vault: %+v %v", sv, err)
	}
	// again: nothing new to pass on
	f.s.pgCredentialsEnded(f.ctx, rot)
	if n := len(restores()); n != 1 {
		t.Fatalf("a second restore: %d", n)
	}
	// a standalone server and another engine: nothing
	rot.AgentID, rot.Hostname = "a3", "db-stg-03"
	f.s.pgCredentialsEnded(f.ctx, rot)
	if n := len(restores()); n != 1 {
		t.Fatalf("restores after a standalone rotation: %d", n)
	}
}

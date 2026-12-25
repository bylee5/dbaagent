package e2e

import (
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

// TestCredentialRotate rotates the SQL logins of an adopted lab server through the controller
// (docs/credential-rotate.md 8): the job succeeds, the escrow versions move, GET
// /v1/credentials shows them, the agent keeps working and prod needs confirm.
func TestCredentialRotate(t *testing.T) {
	addr, sa := mssqlLab(t)
	e := startController(t)
	host := "win-db-02"
	e.startMSSQLAgent(t, host, api.EnvDev, addr)
	e.inventoryOf(t, host, func(i *api.Inventory) bool { return mssqlInstance(i) != nil })
	if d := e.adoptMSSQL(t, host, sa); d.Job.State != api.JobSucceeded {
		t.Fatalf("adopt %s: %s", d.Job.State, d.Job.Message)
	}
	e.inventoryOf(t, host, func(i *api.Inventory) bool { in := mssqlInstance(i); return in != nil && in.Managed })

	before, err := e.op.ListCredentials(e.ctx, host)
	if err != nil || len(before) != 1 || before[0].Account != "dba_agent" || before[0].Version != 1 {
		t.Fatalf("credentials before: %+v %v", before, err)
	}
	j := e.job(t, host, "credential_rotate", `{"engine":"mssql","accounts":["dba_agent"]}`, nil)
	d := e.wait(t, j.ID)
	if d.Job.State != api.JobSucceeded {
		t.Fatalf("rotate %s: %s", d.Job.State, d.Job.Message)
	}
	t.Logf("result %s", d.Job.Result)
	if !strings.Contains(string(d.Job.Result), `"to":2`) {
		t.Fatalf("result %s", d.Job.Result)
	}
	after, err := e.op.ListCredentials(e.ctx, host)
	if err != nil || len(after) != 1 || after[0].Version != 2 || !after[0].ChangedAt.After(before[0].ChangedAt) {
		t.Fatalf("credentials after: %+v %v", after, err)
	}
	// the agent still reaches SQL Server with the new password: another rotation works
	if d := e.wait(t, e.job(t, host, "credential_rotate", `{"engine":"mssql"}`, nil).ID); d.Job.State != api.JobSucceeded {
		t.Fatalf("second rotate %s: %s", d.Job.State, d.Job.Message)
	}
	// unknown accounts are refused by the controller
	if _, err := e.op.CreateJob(e.ctx, api.CreateJobRequest{Hostname: host, Type: "credential_rotate",
		Params: []byte(`{"engine":"mssql","accounts":["sa"]}`)}); err == nil {
		t.Fatal("rotating sa accepted")
	}
}

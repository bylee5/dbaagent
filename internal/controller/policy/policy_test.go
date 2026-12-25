package policy

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestForJob(t *testing.T) {
	cases := []struct {
		name        string
		typ         string
		env         api.Env
		params      string
		wantRole    api.Role
		wantConfirm bool
		wantErr     error
	}{
		{"dev install", JobInstall, api.EnvDev, ``, api.RoleOperator, false, nil},
		{"prod install needs confirm", JobInstall, api.EnvProd, ``, api.RoleOperator, true, nil},
		{"prod update needs confirm", JobUpdate, api.EnvProd, ``, api.RoleOperator, true, nil},
		{"backup anywhere", JobBackup, api.EnvProd, ``, api.RoleOperator, false, nil},
		{"pkg_versions is read-only", JobPkgVersions, api.EnvProd, ``, api.RoleViewer, false, nil},
		{"dev in-place restore", JobRestore, api.EnvDev, `{"mode":"in-place"}`, api.RoleOperator, true, nil},
		{"prod in-place restore is admin", JobRestore, api.EnvProd, `{"mode":"in-place"}`, api.RoleAdmin, true, nil},
		{"prod new-host restore", JobRestore, api.EnvProd, `{"mode":"new-host"}`, api.RoleOperator, false, nil},
		{"prod data into stg is admin", JobRestore, api.EnvStg, `{"mode":"new-host","source_env":"prod"}`, api.RoleAdmin, false, nil},
		{"prod data into dev restore_test is admin", JobRestoreTest, api.EnvDev, `{"source_env":"prod"}`, api.RoleAdmin, false, nil},
		{"dev data into prod forbidden", JobRestore, api.EnvProd, `{"mode":"new-host","source_env":"dev"}`, "", false, ErrForbidden},
		{"stg data into prod forbidden", JobRestore, api.EnvProd, `{"source_env":"stg"}`, "", false, ErrForbidden},
		{"prod major upgrade is admin", JobMajorUpgrade, api.EnvProd, ``, api.RoleAdmin, true, nil},
		{"dev major upgrade", JobMajorUpgrade, api.EnvDev, ``, api.RoleOperator, true, nil},
		{"prod upgrade check", JobUpgradeCheck, api.EnvProd, ``, api.RoleOperator, false, nil},
		{"prod fcv is admin", JobMongoFCV, api.EnvProd, ``, api.RoleAdmin, true, nil},
		{"stg fcv", JobMongoFCV, api.EnvStg, ``, api.RoleOperator, true, nil},
		{"prod mssql adopt is admin with confirm", JobMSSQLAdopt, api.EnvProd, ``, api.RoleAdmin, true, nil},
		{"dev mssql adopt is admin", JobMSSQLAdopt, api.EnvDev, ``, api.RoleAdmin, false, nil},
		{"prod rotate is admin with confirm", JobCredentialRotate, api.EnvProd, `{"engine":"mysql"}`, api.RoleAdmin, true, nil},
		{"stg rotate", JobCredentialRotate, api.EnvStg, `{"engine":"mongodb","accounts":["dba_backup"]}`, api.RoleOperator, false, nil},
		{"dev restore secrets", JobSecretRestore, api.EnvDev, `{"engine":"mysql"}`, api.RoleOperator, false, nil},
		{"prod restore secrets is admin with confirm", JobSecretRestore, api.EnvProd, `{"engine":"mysql"}`, api.RoleAdmin, true, nil},
		{"dev reset is admin with confirm", JobCredentialReset, api.EnvDev, `{"engine":"postgresql"}`, api.RoleAdmin, true, nil},
		{"mssql reset is refused", JobCredentialReset, api.EnvDev, `{"engine":"mssql"}`, "", false, ErrForbidden},
		{"dev config apply", JobConfigApply, api.EnvDev, `{"engine":"mysql","set":{"long_query_time":"2"}}`, api.RoleOperator, false, nil},
		{"dev config apply with restart needs confirm", JobConfigApply, api.EnvDev, `{"engine":"mysql","set":{"x":"1"},"restart":true}`, api.RoleOperator, true, nil},
		{"prod config apply is admin with confirm", JobConfigApply, api.EnvProd, `{"engine":"mysql","set":{"x":"1"}}`, api.RoleAdmin, true, nil},
		{"dev config apply postgresql", JobConfigApply, api.EnvDev, `{"engine":"postgresql","set":{"work_mem":"8MB"}}`, api.RoleOperator, false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, err := ForJob(c.typ, c.env, json.RawMessage(c.params))
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.MinRole != c.wantRole || r.NeedConfirm != c.wantConfirm {
				t.Fatalf("got role=%s confirm=%v, want role=%s confirm=%v", r.MinRole, r.NeedConfirm, c.wantRole, c.wantConfirm)
			}
		})
	}
}

func TestForJobRejectsUnknown(t *testing.T) {
	for _, p := range []string{`{"engine":"oracle"}`, `{"engine":"mysql","accounts":["app"]}`, ``} {
		if _, err := ForJob(JobCredentialRotate, api.EnvDev, json.RawMessage(p)); err == nil {
			t.Fatalf("credential_rotate %s accepted", p)
		}
	}
	if _, err := ForJob("rm-rf", api.EnvDev, nil); err == nil {
		t.Fatal("unknown job type accepted")
	}
	if _, err := ForJob(JobBackup, "qa", nil); err == nil {
		t.Fatal("unknown env accepted")
	}
}

func TestAllows(t *testing.T) {
	if !Allows(api.RoleAdmin, api.RoleOperator) || Allows(api.RoleViewer, api.RoleOperator) || Allows("", api.RoleViewer) {
		t.Fatal("role ranking wrong")
	}
}

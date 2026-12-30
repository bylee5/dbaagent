package api

import "testing"

// TestLogSourceHostBy: host_by group is for cloudwatch only (docs/log-collection.md 3.6).
func TestLogSourceHostBy(t *testing.T) {
	cw := LogSource{Name: "dms-prod", Env: EnvProd, Kind: LogKindCloudWatch, Format: "dms_task", HostFrom: `^(?P<host>.+)$`,
		HostBy: LogHostByGroup, Location: LogLocation{Region: "ap-northeast-2", Groups: []string{"dms-prod-01"}}}
	if err := cw.Validate(); err != nil {
		t.Fatalf("cloudwatch by group: %v", err)
	}
	bad := cw
	bad.HostBy = "stream"
	if bad.Validate() == nil {
		t.Error("an unknown host_by passed")
	}
	s3 := cw
	s3.Kind, s3.Location = LogKindS3, LogLocation{Region: "r", Bucket: "b"}
	if s3.Validate() == nil {
		t.Error("s3 by group passed")
	}
	up := LogSource{Name: "up", Env: EnvProd, Kind: LogKindUpload, HostBy: LogHostByGroup}
	if up.Validate() == nil {
		t.Error("upload with host_by passed")
	}
}

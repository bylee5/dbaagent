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

func TestLogBrowsePattern(t *testing.T) {
	ok := LogBrowseRequest{Env: EnvProd, Kind: LogKindCloudWatch, Pattern: "dms", Location: LogLocation{Region: "r"}}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	both := ok
	both.Location.GroupPrefix = "/aws/"
	s3 := LogBrowseRequest{Env: EnvProd, Kind: LogKindS3, Pattern: "x", Location: LogLocation{Region: "r", Bucket: "b"}}
	streams := ok
	streams.Group = "g"
	for name, b := range map[string]LogBrowseRequest{"prefix and pattern": both, "s3": s3, "streams": streams} {
		if b.Validate() == nil {
			t.Errorf("%s passed", name)
		}
	}
}

func TestLogReadInterval(t *testing.T) {
	for _, c := range []struct {
		kind     string
		sec, out int
		def      bool
	}{
		{LogKindCloudWatch, 0, 30, true}, {LogKindRDS, 0, 30, true}, {LogKindEC2, 0, 30, true},
		{LogKindS3, 0, 60, true}, {LogKindUpload, 0, 60, true}, {LogKindS3, 300, 300, false},
	} {
		if n, def := LogReadInterval(c.kind, c.sec); n != c.out || def != c.def {
			t.Errorf("%s %d: %d %v", c.kind, c.sec, n, def)
		}
	}
}

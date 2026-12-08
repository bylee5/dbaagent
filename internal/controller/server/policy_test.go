package server

import (
	"strings"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

func TestValidPolicy(t *testing.T) {
	ok := api.DefaultBackupPolicy(api.EnvProd, api.EngineMySQL)
	if err := validPolicy(ok); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		mod  func(*api.BackupPolicy)
		want string
	}{
		{func(p *api.BackupPolicy) { p.Env = "qa" }, "env"},
		{func(p *api.BackupPolicy) { p.Engine = "pg" }, "engine"},
		{func(p *api.BackupPolicy) { p.Hostname = "a b" }, "hostname"},
		{func(p *api.BackupPolicy) { p.Threads = 0 }, "threads"},
		{func(p *api.BackupPolicy) { p.Retention.Daily = 0 }, "retention"},
		{func(p *api.BackupPolicy) { p.Retention.Weekly = -1 }, "retention"},
		{func(p *api.BackupPolicy) { p.BinlogDays = 0 }, "binlog_days"},
		{func(p *api.BackupPolicy) { p.TZ = "Mars/Base" }, "tz"},
		{func(p *api.BackupPolicy) { p.TZ = "" }, "tz"},
		{func(p *api.BackupPolicy) { p.Cron = "every day" }, "cron"},
	} {
		p := ok
		c.mod(&p)
		if err := validPolicy(p); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", p, err, c.want)
		}
	}
}

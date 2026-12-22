package parse

import (
	"bytes"
	"testing"

	"github.com/bylee5/dbaagent/internal/api"
)

// The variables the policy page offers exist in the measured samples, and the offered triggers
// compare counters per second and gauges as they are.
func TestDiagPresetVars(t *testing.T) {
	my, err := Mysqladmin(bytes.NewReader(loadSample(t, "mysql-9.7.4-ptstalk.tar.gz")["mysqladmin"]))
	if err != nil {
		t.Fatal(err)
	}
	mg, err := ServerStatusSeries(bytes.NewReader(loadSample(t, "mongodb-9.0.8.tar.gz")["serverstatus"]))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		engine string
		s      *Series
	}{{api.EngineMySQL, my}, {api.EngineMongoDB, mg}} {
		for _, v := range api.DiagVars(c.engine) {
			if c.s.Get(v) == nil {
				t.Errorf("%s: no %q in the sample", c.engine, v)
			}
		}
		for _, tr := range api.DiagTriggerPresets(c.engine) {
			if tr.Var == "" {
				continue
			}
			if c.s.Get(tr.Var) == nil {
				t.Errorf("%s %s: no %q in the sample", c.engine, tr.Name, tr.Var)
			}
			if c.engine == api.EngineMySQL && tr.Delta == MySQLGauge(tr.Var) {
				t.Errorf("%s: delta %v on %s", tr.Name, tr.Delta, tr.Var)
			}
		}
	}
}

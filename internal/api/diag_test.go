package api

import "testing"

// The offered triggers are valid policies, named once, and start with the defaults.
func TestDiagTriggerPresets(t *testing.T) {
	for _, eng := range []string{EngineMySQL, EngineMongoDB, EnginePostgreSQL} {
		p := DefaultDiagPolicy(EnvDev, "h", eng)
		pre := DiagTriggerPresets(eng)
		for i, d := range p.Triggers {
			if pre[i] != d {
				t.Errorf("%s: preset %d %+v, default %+v", eng, i, pre[i], d)
			}
		}
		seen := map[string]bool{}
		for _, tr := range pre {
			if seen[tr.Name] {
				t.Errorf("%s: %s twice", eng, tr.Name)
			}
			seen[tr.Name] = true
			p.Triggers = []DiagTrigger{tr}
			if err := p.Validate(); err != nil {
				t.Errorf("%s %s: %v", eng, tr.Name, err)
			}
		}
		if len(DiagVars(eng)) == 0 {
			t.Errorf("%s: no variables", eng)
		}
	}
}

func TestDiagPGStat(t *testing.T) {
	p := DefaultDiagPolicy(EnvDev, "h", EnginePostgreSQL)
	p.Enabled = true
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		eng string
		tr  DiagTrigger
	}{
		{EnginePostgreSQL, DiagTrigger{Name: "x", Source: DiagSourcePGStat, Var: "nope", Op: ">", Cycles: 1}},
		{EngineMySQL, DiagTrigger{Name: "x", Source: DiagSourcePGStat, Var: "active", Op: ">", Cycles: 1}},
		{EnginePostgreSQL, DiagTrigger{Name: "x", Source: DiagSourceStatus, Var: "Threads_running", Op: ">", Cycles: 1}},
		{EngineMongoDB, DiagTrigger{Name: "x", Source: DiagSourceReplicaLag, Op: ">", Cycles: 1}},
	} {
		q := DefaultDiagPolicy(EnvDev, "h", c.eng)
		q.Triggers = []DiagTrigger{c.tr}
		if q.Validate() == nil {
			t.Errorf("%s %+v accepted", c.eng, c.tr)
		}
	}
}

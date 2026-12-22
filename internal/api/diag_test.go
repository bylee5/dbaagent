package api

import "testing"

// The offered triggers are valid policies, named once, and start with the defaults.
func TestDiagTriggerPresets(t *testing.T) {
	for _, eng := range []string{EngineMySQL, EngineMongoDB} {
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

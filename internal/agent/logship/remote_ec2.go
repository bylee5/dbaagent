package logship

import (
	"context"
	"fmt"
	"strings"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/logparse"
)

// ec2GroupPrefix is the one CloudWatch group rule of EC2 servers: /aws/ec2/instance/{host}/{type}
// (3.5.1, LA34).
const ec2GroupPrefix = "/aws/ec2/instance/"

// ec2Host is what a {host} maps to (3.5.1 order).
type ec2Host struct {
	env      api.Env
	engine   string
	managed  bool
	sources  []string // local sources its dba-agent reads
	pgPrefix string
	how      string // agent, upload, map
}

// mapEC2Host finds the env and engine of host: a registered server, an upload key, the host
// map; ok false means unmapped (not read, 3.5.1 step 4).
func (r *sourceRunner) mapEC2Host(plan api.LogRemotePlan, host string) (ec2Host, bool) {
	if m, ok := managedHost(plan, host); ok {
		h := ec2Host{env: m.Env, managed: true, sources: m.Sources, how: "agent"}
		if len(m.Engines) > 0 {
			h.engine = m.Engines[0]
		}
		return h, true
	}
	r.rm.mu.Lock()
	u, ok := r.rm.uploads[host]
	r.rm.mu.Unlock()
	if ok {
		h := ec2Host{env: u.env, engine: u.engine, how: "upload"}
		if hm, ok := hostMapOf(plan, host); ok {
			h.pgPrefix = hm.PGPrefix
		}
		return h, true
	}
	if hm, ok := hostMapOf(plan, host); ok {
		return ec2Host{env: hm.Env, engine: hm.Engine, pgPrefix: hm.PGPrefix, how: "map"}, true
	}
	return ec2Host{}, false
}

// ec2Format is the format of a {type} for an engine: the source's own aliases first (3.5.1).
func (r *sourceRunner) ec2Format(typ, engine string) string {
	if f, ok := r.src.Location.Types[typ]; ok {
		return f
	}
	f := engineFormat(typ, engine)
	if typ == "audit" && engine == api.EngineMSSQL {
		f = logparse.FormatText // SQL Server audit is binary; what a server uploads as text stays text
	}
	return f
}

// discoverEC2 lists the groups under /aws/ec2/instance/ and makes a stream per {host}/{type}.
func (r *sourceRunner) discoverEC2(ctx context.Context) (map[string]*stream, error) {
	c, err := r.cwClient(ctx)
	if err != nil {
		return nil, err
	}
	prefix := ec2GroupPrefix
	if r.src.Location.GroupPrefix != "" {
		prefix = r.src.Location.GroupPrefix
	}
	groups, err := r.listGroups(ctx, c, prefix)
	if err != nil {
		return nil, err
	}
	plan := r.rm.remotePlan()
	out := map[string]*stream{}
	for _, g := range groups {
		rest := strings.TrimPrefix(g, prefix)
		host, typ, ok := strings.Cut(rest, "/")
		if !ok || host == "" || typ == "" || strings.Contains(typ, "/") {
			continue
		}
		key := api.LogSourceKey(api.LogKindEC2, r.src.Name, host, typ)
		if host != strings.ToLower(host) {
			out[key] = r.reportOnly(key, r.src.Env, api.LogStateUnmapped, "the {host} of "+g+" is not lower case (3.5.1)")
			continue
		}
		h, ok := r.mapEC2Host(plan, host)
		if !ok {
			out[key] = r.reportOnly(key, r.src.Env, api.LogStateUnmapped,
				"env and engine unknown: dbactl log ec2 map "+host+" --env <env> --engine <engine>")
			continue
		}
		format := r.ec2Format(typ, h.engine)
		if h.managed && r.src.SkipManaged {
			if ls := localSourceOf(format, h.engine); ls != "" && contains(h.sources, ls) {
				out[key] = r.reportOnly(key, h.env, api.LogStateSkipped, "read locally by its dba-agent ("+ls+")")
				continue
			}
		}
		name := api.LogSourceKey(api.LogKindEC2, r.src.Name, typ)
		p, err := parserFor(h.env, host, h.engine, name, format, h.pgPrefix, h.managed, nil)
		if err != nil {
			out[key] = r.reportOnly(key, h.env, api.LogStateStopped, err.Error())
			continue
		}
		cr := newCWReader(r, c, g, "", format, func(string) logparse.Parser { return p })
		st := r.newStream(key, h.env, cr.parser, r.interval(cwDefaultEvery), cr.round)
		st.idleMax = cwIdleMax
		st.sig = fmt.Sprint(h.env, h.engine, format, h.pgPrefix, h.managed)
		out[key] = st
	}
	return out, nil
}

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/policy"
	"github.com/bylee5/dbaagent/internal/controller/store"
)

// credentialUser creates the periodic credential_rotate jobs (docs/credential-rotate.md 5).
const credentialUser = "scheduler"

// managedEngines are the engines the agent manages on a host that have accounts to rotate.
func managedEngines(a api.Agent) []string {
	var out []string
	if a.Inventory == nil {
		return nil
	}
	for _, in := range a.Inventory.Instances {
		if _, ok := api.CredentialAccounts[in.Engine]; ok && in.Managed && !slices.Contains(out, in.Engine) {
			out = append(out, in.Engine)
		}
	}
	sort.Strings(out)
	return out
}

// credentials lists the accounts of the managed engines on the given agents with their latest
// escrow version (no values).
func (s *Server) credentials(ctx context.Context, agents []api.Agent) ([]api.CredentialStatus, error) {
	out := []api.CredentialStatus{}
	days := s.cfg.Credential.RotateDays
	for _, a := range agents {
		engines := managedEngines(a)
		if len(engines) == 0 {
			continue
		}
		recs, err := s.store.ListSecrets(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		latest := map[string]store.SecretRecord{}
		for _, r := range recs {
			if r.Version > latest[r.Name].Version {
				latest[r.Name] = r
			}
		}
		for _, e := range engines {
			for _, acct := range api.CredentialAccounts[e] {
				name := api.CredentialSecret(e, acct)
				r, ok := latest[name]
				if !ok {
					continue // e.g. the exporter account before exporter_install
				}
				st := api.CredentialStatus{Hostname: a.Hostname, Env: a.Env, Engine: e, Account: acct, Secret: name,
					Version: r.Version, ChangedAt: r.CreatedAt, ChangedBy: r.CreatedBy}
				if days > 0 {
					due := r.CreatedAt.Add(time.Duration(days) * 24 * time.Hour)
					st.DueAt = &due
				}
				out = append(out, st)
			}
		}
	}
	return out, nil
}

// handleListCredentials is GET /v1/credentials[?host=]: viewer of the host's env.
func (s *Server) handleListCredentials(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	host := r.URL.Query().Get("host")
	var vis []api.Agent
	for _, a := range agents {
		if o.can(a.Env, api.RoleViewer) && (host == "" || a.Hostname == host) {
			vis = append(vis, a)
		}
	}
	out, err := s.credentials(ctx, vis)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// credTick remembers the hosts checked today so the periodic rotation looks once a day.
type credTick struct {
	mu   sync.Mutex
	day  string
	seen map[string]bool
}

func (c *credTick) first(day, key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.day != day {
		c.day, c.seen = day, map[string]bool{}
	}
	if c.seen[key] {
		return false
	}
	c.seen[key] = true
	return true
}

// credentialTick creates a credential_rotate job in the next maintenance window for each
// managed engine whose oldest account password is older than credential.rotate_days
// (docs/credential-rotate.md 5). It runs from the monitor loop.
func (s *Server) credentialTick(ctx context.Context, now time.Time) {
	days := s.cfg.Credential.RotateDays
	if days <= 0 {
		return
	}
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.log.Error("credential rotation: listing agents", "err", err)
		return
	}
	day := now.In(kstZone).Format("2006-01-02")
	for _, a := range agents {
		if a.OfflineSince != nil || len(managedEngines(a)) == 0 || !s.credSeen.first(day, a.ID) {
			continue
		}
		sts, err := s.credentials(ctx, []api.Agent{a})
		if err != nil {
			s.log.Error("credential rotation: secrets", "host", a.Hostname, "err", err)
			continue
		}
		due := map[string]bool{}
		for _, st := range sts {
			if st.DueAt != nil && !now.Before(*st.DueAt) {
				due[st.Engine] = true
			}
		}
		if pgStandbyOf(a) != "" {
			delete(due, api.EnginePostgreSQL) // the source's rotation reaches it (credentials_pg.go)
		}
		if len(due) == 0 {
			continue
		}
		jobs, err := s.store.ListJobs(ctx, store.JobFilter{AgentID: a.ID, Limit: 200})
		if err != nil {
			s.log.Error("credential rotation: jobs", "host", a.Hostname, "err", err)
			continue
		}
		for _, j := range jobs {
			if j.Type != policy.JobCredentialRotate || j.State.Terminal() {
				continue
			}
			var p api.CredentialRotateParams
			_ = json.Unmarshal(j.Params, &p)
			delete(due, p.Engine) // one is waiting or running already
		}
		slot := s.maintWindow(a).Next(now, kstZone)
		start := slot.Start
		if slot.Now {
			start = now
		}
		for _, e := range sortedKeys(due) {
			params, _ := json.Marshal(api.CredentialRotateParams{Engine: e})
			nb := start
			na := slot.End
			j := api.Job{ID: newID("j-", now), Type: policy.JobCredentialRotate, AgentID: a.ID, Hostname: a.Hostname,
				Env: a.Env, Params: params, State: api.JobPending, CreatedBy: credentialUser, CreatedAt: now,
				NotBefore: &nb, NotAfter: &na}
			if err := s.store.CreateJob(ctx, j); err != nil {
				s.log.Error("credential rotation: creating job", "host", a.Hostname, "engine", e, "err", err)
				continue
			}
			s.notify.notify(a.ID)
			s.audit(ctx, credentialUser, "job.create", j.ID, a.Env, map[string]any{"host": a.Hostname, "type": j.Type,
				"params": json.RawMessage(params), "reason": fmt.Sprintf("credential.rotate_days %d", days)})
			s.log.Info("credential rotation scheduled", "host", a.Hostname, "engine", e, "job", j.ID, "not_before", nb)
		}
	}
}

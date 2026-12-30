package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/policy"
)

// A PostgreSQL standby is a physical copy of its source: the roles and their passwords are
// the source's, and it cannot change them (read only). So credential_rotate and
// credential_reset run on the source only, and when one ends there the controller copies the
// source's escrow values to each standby's vault and makes secret_restore on it, which writes
// them to the standby's local files once they log in (docs/credential-rotate.md 7,
// docs/ha.md 6.4).

// pgStandbyOf is the source host of a when a is a PostgreSQL standby, or "".
func pgStandbyOf(a api.Agent) string {
	in := instanceOf(a, api.EnginePostgreSQL)
	if in == nil || in.Replication == nil || in.Replication.Role != api.RoleReplica {
		return ""
	}
	host, _, err := net.SplitHostPort(in.Replication.Source)
	if err != nil {
		return in.Replication.Source
	}
	return host
}

// pgStandbys are the agents whose PostgreSQL streams from src.
func (s *Server) pgStandbys(ctx context.Context, src api.Agent) ([]api.Agent, error) {
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		return nil, err
	}
	var out []api.Agent
	for _, a := range agents {
		if a.ID != src.ID && pgStandbyOf(a) == src.Hostname {
			out = append(out, a)
		}
	}
	return out, nil
}

// pgCredentialRefusal says why a credential job cannot run on a, or "".
func pgCredentialRefusal(jobType string, a api.Agent, params json.RawMessage) string {
	if jobType != policy.JobCredentialRotate && jobType != policy.JobCredentialReset {
		return ""
	}
	var p api.CredentialRotateParams
	_ = json.Unmarshal(params, &p)
	src := pgStandbyOf(a)
	if p.Engine != api.EnginePostgreSQL || src == "" {
		return ""
	}
	return fmt.Sprintf("%s is a PostgreSQL standby of %s: its roles are the source's and read only. Run %s on %s; the controller then writes the new passwords on the standby (secret_restore)",
		a.Hostname, src, jobType, src)
}

// pgCredentialsEnded follows a credential_rotate or credential_reset that ended on a
// PostgreSQL source: whatever passwords it changed are in the source's escrow, and each
// standby gets them.
func (s *Server) pgCredentialsEnded(ctx context.Context, j api.Job) {
	if j.Type != policy.JobCredentialRotate && j.Type != policy.JobCredentialReset {
		return
	}
	if j.State != api.JobSucceeded && j.State != api.JobFailed {
		return
	}
	var p api.CredentialRotateParams
	_ = json.Unmarshal(j.Params, &p)
	if p.Engine != api.EnginePostgreSQL {
		return
	}
	src, err := s.store.GetAgent(ctx, j.AgentID)
	if err != nil {
		s.log.Error("credentials to standbys: source", "job", j.ID, "err", err)
		return
	}
	standbys, err := s.pgStandbys(ctx, src)
	if err != nil || len(standbys) == 0 {
		if err != nil {
			s.log.Error("credentials to standbys: agents", "job", j.ID, "err", err)
		}
		return
	}
	accts := p.Accounts
	if len(accts) == 0 {
		accts = api.CredentialAccounts[api.EnginePostgreSQL]
	}
	for _, sb := range standbys {
		if err := s.pgCopyCredentials(ctx, j, src, sb, accts); err != nil {
			s.log.Error("credentials to standby", "job", j.ID, "standby", sb.Hostname, "err", err)
			s.alertHost(sb.Env, sb.Hostname, notify.Warning, "standby에 비밀번호 전달 실패", "credentials: %s changed PostgreSQL passwords on %s (job %s) and they could not be passed to its standby %s (%v): its agent and exporter cannot log in until %s runs with the new values",
				j.Type, src.Hostname, j.ID, sb.Hostname, err, "dbactl secret restore "+sb.Hostname+" --engine postgresql")
		}
	}
}

func (s *Server) pgCopyCredentials(ctx context.Context, j api.Job, src, sb api.Agent, accts []string) error {
	var copied []string
	for _, a := range accts {
		name := api.CredentialSecret(api.EnginePostgreSQL, a)
		sv, err := s.openSecret(ctx, src.ID, name, 0)
		if err != nil {
			return fmt.Errorf("%s of %s: %w", name, src.Hostname, err)
		}
		if cur, err := s.openSecret(ctx, sb.ID, name, 0); err == nil && cur.Value == sv.Value {
			continue
		}
		v, err := s.putSecret(ctx, sb.ID, name, "controller", sv.Value)
		if err != nil {
			return fmt.Errorf("%s to %s: %w", name, sb.Hostname, err)
		}
		s.audit(ctx, "controller", "secret.create", sb.Hostname+"/"+name, sb.Env, map[string]any{"version": v, "from": src.Hostname + " (job " + j.ID + ")"})
		copied = append(copied, a)
	}
	if len(copied) == 0 {
		return nil
	}
	params, _ := json.Marshal(api.CredentialRotateParams{Engine: api.EnginePostgreSQL, Accounts: copied})
	now := s.now()
	r := api.Job{ID: newID("j-", now), Type: policy.JobSecretRestore, AgentID: sb.ID, Hostname: sb.Hostname, Env: sb.Env,
		Params: params, State: api.JobPending, CreatedBy: "controller", CreatedAt: now}
	if err := s.store.CreateJob(ctx, r); err != nil {
		return err
	}
	s.notify.notify(sb.ID)
	s.audit(ctx, "controller", "job.create", r.ID, sb.Env, map[string]any{"host": sb.Hostname, "type": r.Type,
		"params": json.RawMessage(params), "reason": fmt.Sprintf("%s %s on the source %s", j.Type, j.ID, src.Hostname)})
	return nil
}

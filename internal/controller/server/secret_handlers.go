package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/config"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/pki"
	"github.com/bylee5/dbaagent/internal/controller/store"
	"github.com/bylee5/dbaagent/internal/controller/vault"
)

var secretName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

const maxSecretLen = 64 << 10

var allEnvs = []api.Env{api.EnvProd, api.EnvStg, api.EnvDev}

// OpenVault opens the master key, checking it against the key IDs of stored secrets.
func OpenVault(ctx context.Context, cfg config.Config, st store.Store) (*vault.Vault, error) {
	ids, err := st.SecretKeyIDs(ctx)
	if err != nil {
		return nil, err
	}
	return vault.Open(cfg.MasterKeyFile, ids)
}

// secretAAD binds a sealed value to its owner, name and version.
func secretAAD(agentID, name string, version int) []byte {
	return []byte(agentID + "\x00" + name + "\x00" + strconv.Itoa(version))
}

func (s *Server) putSecret(ctx context.Context, agentID, name, by, value string) (int, error) {
	return s.store.PutSecret(ctx, agentID, name, by, s.now(), func(v int) (string, []byte, []byte, error) {
		return s.vault.Seal(secretAAD(agentID, name, v), []byte(value))
	})
}

func (s *Server) openSecret(ctx context.Context, agentID, name string, version int) (api.SecretValue, error) {
	r, err := s.store.GetSecret(ctx, agentID, name, version)
	if err != nil {
		return api.SecretValue{}, err
	}
	plain, err := s.vault.Open(r.KeyID, secretAAD(r.AgentID, r.Name, r.Version), r.WrappedDEK, r.Ciphertext)
	if err != nil {
		return api.SecretValue{}, err
	}
	return api.SecretValue{Name: r.Name, Version: r.Version, Value: string(plain)}, nil
}

func versionParam(r *http.Request) (int, error) {
	q := r.URL.Query().Get("version")
	if q == "" {
		return 0, nil
	}
	v, err := strconv.Atoi(q)
	if err != nil || v < 1 {
		return 0, errors.New("version must be a positive integer")
	}
	return v, nil
}

// handleAgentPutSecret escrows a secret of the calling agent. requireAgent has matched
// {id} to the certificate, so an agent can only write its own secrets.
func (s *Server) handleAgentPutSecret(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	name := r.PathValue("name")
	var req api.PutSecretRequest
	if !readJSON(w, r, &req) {
		return
	}
	if !secretName.MatchString(name) {
		writeErr(w, http.StatusBadRequest, "secret name: 1-64 of a-z 0-9 . _ -")
		return
	}
	if req.Value == "" || len(req.Value) > maxSecretLen {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("value must be 1..%d bytes", maxSecretLen))
		return
	}
	v, err := s.putSecret(r.Context(), a.ID, name, "agent", req.Value)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	s.audit(r.Context(), "agent:"+a.Hostname, "secret.escrow", a.Hostname+"/"+name, a.Env, map[string]int{"version": v})
	writeJSON(w, http.StatusOK, api.SecretMeta{Name: name, Version: v, CreatedBy: "agent", CreatedAt: s.now()})
}

// handleAgentGetSecret returns a secret of the calling agent (e.g. to rebuild a lost local
// file, DESIGN 3.5.3). Other hosts' secrets need a job grant (M3).
func (s *Server) handleAgentGetSecret(w http.ResponseWriter, r *http.Request) {
	a := agentFrom(r)
	v, err := versionParam(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	sv, err := s.openSecret(r.Context(), a.ID, r.PathValue("name"), v)
	if err != nil {
		s.secretErr(w, err)
		return
	}
	s.audit(r.Context(), "agent:"+a.Hostname, "secret.fetch", a.Hostname+"/"+sv.Name, a.Env, map[string]int{"version": sv.Version})
	writeJSON(w, http.StatusOK, sv)
}

func (s *Server) secretErr(w http.ResponseWriter, err error) {
	if errors.Is(err, vault.ErrWrongKey) {
		s.log.Error("vault: cannot open secret", "err", err)
		writeErr(w, http.StatusInternalServerError, "secret cannot be decrypted with the current master key")
		return
	}
	s.storeErr(w, err)
}

func (s *Server) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	agents, err := s.store.ListAgents(ctx)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	byID := map[string]api.Agent{}
	for _, a := range agents {
		byID[a.ID] = a
	}
	filter := ""
	if h := r.URL.Query().Get("host"); h != "" {
		a, err := s.store.GetAgentByHostname(ctx, h)
		if err != nil {
			s.storeErr(w, err)
			return
		}
		filter = a.ID
	}
	recs, err := s.store.ListSecrets(ctx, filter)
	if err != nil {
		s.storeErr(w, err)
		return
	}
	out := []api.SecretMeta{}
	for _, rec := range recs {
		a := byID[rec.AgentID]
		if !o.can(a.Env, api.RoleViewer) {
			continue
		}
		out = append(out, api.SecretMeta{Hostname: a.Hostname, Env: a.Env, Name: rec.Name, Version: rec.Version,
			KeyID: rec.KeyID, CreatedBy: rec.CreatedBy, CreatedAt: rec.CreatedAt})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleReadSecret shows a secret to an admin of the host's env, e.g. MySQL root for an
// emergency login. Every read is audited (and notified, DESIGN 3.3).
func (s *Server) handleReadSecret(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	ctx := r.Context()
	a, err := s.store.GetAgentByHostname(ctx, r.PathValue("host"))
	if err != nil {
		s.storeErr(w, err)
		return
	}
	if !o.can(a.Env, api.RoleAdmin) {
		writeErr(w, http.StatusForbidden, "admin role required in "+string(a.Env)+" to read secrets")
		return
	}
	v, err := versionParam(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	sv, err := s.openSecret(ctx, a.ID, r.PathValue("name"), v)
	if err != nil {
		s.secretErr(w, err)
		return
	}
	s.audit(ctx, o.User, "secret.read", a.Hostname+"/"+sv.Name, a.Env, map[string]int{"version": sv.Version})
	s.log.Warn("secret read by operator", "user", o.User, "host", a.Hostname, "name", sv.Name, "version", sv.Version)
	s.alertAbout(a.Env, o.User+" "+a.Hostname+"/"+sv.Name, notify.Warning, kSecretRead, "비밀을 조회했습니다.\n사용자: %s\n비밀: %s/%s (버전 %d)", o.User, a.Hostname, sv.Name, sv.Version)
	writeJSON(w, http.StatusOK, sv)
}

func (o operator) adminEverywhere() bool {
	for _, e := range allEnvs {
		if !o.can(e, api.RoleAdmin) {
			return false
		}
	}
	return true
}

// handleRekey replaces the master key: a new key file is written, every data key is
// rewrapped in one transaction, then the new key replaces the old file (vault.Rekey).
func (s *Server) handleRekey(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	s.rekeyMu.Lock()
	defer s.rekeyMu.Unlock()
	rk, err := s.vault.BeginRekey()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	n, err := s.store.RewrapSecrets(r.Context(), func(rec store.SecretRecord) (string, []byte, error) {
		wrapped, err := rk.Rewrap(rec.KeyID, secretAAD(rec.AgentID, rec.Name, rec.Version), rec.WrappedDEK)
		return rk.NewID, wrapped, err
	})
	if err != nil {
		rk.Abort()
		s.secretErr(w, err)
		return
	}
	if err := rk.Commit(); err != nil {
		// the secrets already use the new key; the next start adopts master.key.new
		s.log.Error("vault: rekey committed in the store but the key file was not replaced", "err", err)
		writeErr(w, http.StatusInternalServerError, "rewrapped, but replacing the key file failed: "+err.Error()+"; restart the controller")
		return
	}
	s.audit(r.Context(), o.User, "vault.rekey", rk.NewID, "", map[string]int{"rewrapped": n})
	s.alert("", notify.Warning, kVaultRekey, "vault 마스터 키를 바꿨습니다.\n사용자: %s\n새 키: %s (비밀 %d개)\n조치: 새 키 백업을 받으세요", o.User, rk.NewID, n)
	s.log.Warn("vault master key replaced; take a new key backup (dbactl vault export)", "user", o.User, "key_id", rk.NewID)
	writeJSON(w, http.StatusOK, api.RekeyResponse{KeyID: rk.NewID, Rewrapped: n})
}

// handleExportKeys returns the master key, the CA and the metadata DB credentials encrypted
// with the operator's passphrase, for offline storage (DESIGN 3.5.5).
func (s *Server) handleExportKeys(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	var req api.ExportKeysRequest
	if !readJSON(w, r, &req) {
		return
	}
	// the master key comes from memory: in sealed mode there is no plain file to read, and a
	// restored controller starts in file mode (docs/credential-reset.md 4.2)
	key, err := s.vault.Key()
	if err != nil {
		s.secretErr(w, err)
		return
	}
	files := pki.Files(s.cfg.StateDir)
	if s.cfg.Store.Type == "mysql" {
		files = append(files, s.cfg.Store.MySQLCnf)
	}
	s.rekeyMu.Lock() // not in the middle of a key change
	b, err := vault.Export(files, req.Passphrase, 0, vault.BackupFile{Path: s.vault.Path(), Mode: 0o400, Data: key})
	s.rekeyMu.Unlock()
	files = append([]string{s.vault.Path()}, files...)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit(r.Context(), o.User, "vault.export", "", "", map[string]any{"files": files})
	s.alert("", notify.Info, kVaultExport, "controller 키 백업을 내보냈습니다.\n사용자: %s", o.User)
	writeJSON(w, http.StatusOK, api.ExportKeysResponse{Backup: string(b), Files: files})
}

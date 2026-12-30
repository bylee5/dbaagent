package server

import (
	"errors"
	"net/http"

	"github.com/bylee5/dbaagent/internal/api"
	"github.com/bylee5/dbaagent/internal/controller/notify"
	"github.com/bylee5/dbaagent/internal/controller/vault"
)

// Vault sealed mode (docs/credential-reset.md 4): the master key on disk only encrypted with
// an operator passphrase, and the controller starting sealed.

func (s *Server) vaultStatus() api.VaultStatus {
	st := api.VaultStatus{Sealed: s.vault.Sealed(), Mode: "file"}
	if s.vault.SealedMode() {
		st.Mode = "sealed"
	}
	if !st.Sealed {
		st.KeyID = s.vault.ID()
	}
	return st
}

// handleVaultStatus: GET /v1/vault, any operator.
func (s *Server) handleVaultStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.vaultStatus())
}

// handleVaultSeal: POST /v1/vault/seal turns sealed mode on (passphrase) or off (disable).
func (s *Server) handleVaultSeal(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	var req api.VaultSealRequest
	if !readJSON(w, r, &req) {
		return
	}
	s.rekeyMu.Lock()
	defer s.rekeyMu.Unlock()
	var err error
	action := "vault.seal"
	if req.Disable {
		action = "vault.seal_disable"
		err = s.vault.DisableSeal()
	} else {
		err = s.vault.SealWith(req.Passphrase, 0)
	}
	if errors.Is(err, vault.ErrSealed) {
		writeErr(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit(r.Context(), o.User, action, s.vault.ID(), "", nil)
	if req.Disable {
		s.alert("", notify.Warning, "vault 봉인 모드 끔", "%s turned vault sealed mode off: the master key is in a file again", o.User)
	} else {
		s.alert("", notify.Warning, "vault 봉인 모드 켬", "%s turned vault sealed mode on: after a restart the controller waits for %s", o.User, "dbactl vault unseal")
	}
	writeJSON(w, http.StatusOK, s.vaultStatus())
}

// handleVaultUnseal: POST /v1/vault/unseal loads the key with the passphrase.
func (s *Server) handleVaultUnseal(w http.ResponseWriter, r *http.Request) {
	o := opFrom(r)
	if !o.adminEverywhere() {
		writeErr(w, http.StatusForbidden, "admin role in every env required")
		return
	}
	var req api.VaultSealRequest
	if !readJSON(w, r, &req) {
		return
	}
	if err := s.vault.Unseal(req.Passphrase); err != nil {
		s.audit(r.Context(), o.User, "vault.unseal_failed", "", "", nil)
		code := http.StatusBadRequest
		if errors.Is(err, vault.ErrPassphrase) {
			code = http.StatusForbidden
		}
		writeErr(w, code, err.Error())
		return
	}
	s.audit(r.Context(), o.User, "vault.unseal", s.vault.ID(), "", nil)
	s.alert("", notify.Info, "vault 봉인 해제", "%s unsealed the controller vault", o.User)
	writeJSON(w, http.StatusOK, s.vaultStatus())
}

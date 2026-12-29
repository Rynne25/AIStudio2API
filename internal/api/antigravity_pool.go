package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
)

// AntigravityPoolAdmin exposes 9router-backed Antigravity native account pool controls.
type AntigravityPoolAdmin interface {
	PoolStatus(ctx context.Context) (mitm.PoolStatus, error)
	UpdatePoolConfig(ctx context.Context, cfg mitm.PoolConfig, resync bool) (mitm.PoolStatus, error)
	SyncPool(ctx context.Context) (mitm.PoolStatus, error)
	ResetPoolAccount(ctx context.Context, id string) (mitm.PoolStatus, error)
	SetPoolAccountDisabled(ctx context.Context, id string, disabled bool) (mitm.PoolStatus, error)
}

func (s *server) registerAntigravityPool(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/antigravity/pool", s.handleAntigravityPoolStatus)
	mux.HandleFunc("PUT /api/antigravity/pool", s.handleAntigravityPoolUpdate)
	mux.HandleFunc("POST /api/antigravity/pool/sync", s.handleAntigravityPoolSync)
	mux.HandleFunc("POST /api/antigravity/pool/reset", s.handleAntigravityPoolReset)
	mux.HandleFunc("POST /api/antigravity/pool/accounts/{id}/disabled", s.handleAntigravityPoolAccountDisabled)
}

func (s *server) antigravityPoolAdmin(w http.ResponseWriter) AntigravityPoolAdmin {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return nil
	}
	pa, ok := ag.(AntigravityPoolAdmin)
	if !ok {
		writeAdminError(w, http.StatusNotImplemented, "antigravity_pool_unavailable", "Antigravity account pool controller is not configured")
		return nil
	}
	return pa
}

func (s *server) handleAntigravityPoolStatus(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	st, err := pa.PoolStatus(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "pool_status_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolUpdate(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var body struct {
		mitm.PoolConfig
		Resync bool `json:"resync"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	st, err := pa.UpdatePoolConfig(r.Context(), body.PoolConfig, body.Resync)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "pool_update_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolSync(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	st, err := pa.SyncPool(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "pool_sync_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolReset(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	st, err := pa.ResetPoolAccount(r.Context(), strings.TrimSpace(body.ID))
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "pool_reset_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolAccountDisabled(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "account id is required")
		return
	}
	var body struct {
		Disabled bool `json:"disabled"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	st, err := pa.SetPoolAccountDisabled(r.Context(), id, body.Disabled)
	if err != nil {
		code := http.StatusNotFound
		errKey := "pool_account_not_found"
		if strings.Contains(err.Error(), "not initialized") {
			code = http.StatusServiceUnavailable
			errKey = "pool_unavailable"
		}
		writeAdminError(w, code, errKey, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

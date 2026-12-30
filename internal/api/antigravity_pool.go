package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
)

// AntigravityPoolAdmin exposes standalone native Antigravity account pool controls.
type AntigravityPoolAdmin interface {
	PoolStatus(ctx context.Context) (mitm.PoolStatus, error)
	UpdatePoolConfig(ctx context.Context, cfg mitm.PoolConfig) (mitm.PoolStatus, error)
	AddPoolAccountsJSON(ctx context.Context, raw []byte) (mitm.PoolImportResult, mitm.PoolStatus, error)
	ImportPoolSQLite(ctx context.Context, dbPath string) (mitm.PoolImportResult, mitm.PoolStatus, error)
	RemovePoolAccount(ctx context.Context, id string) (mitm.PoolStatus, error)
	StartPoolOAuth(ctx context.Context) (mitm.OAuthStartResult, error)
	CancelPoolOAuth(ctx context.Context) mitm.PoolStatus
	ResetPoolAccount(ctx context.Context, id string) (mitm.PoolStatus, error)
	SetPoolAccountDisabled(ctx context.Context, id string, disabled bool) (mitm.PoolStatus, error)
	SetPoolAccountPriority(ctx context.Context, id string, priority int) (mitm.PoolStatus, error)
	CheckPoolAccounts(ctx context.Context, id string) (mitm.PoolCheckResult, mitm.PoolStatus, error)
	WarmupPoolAccounts(ctx context.Context, id, model string) (mitm.PoolWarmupResult, mitm.PoolStatus, error)
	ExportPoolAccounts(ctx context.Context) ([]mitm.PoolExportAccount, error)
	PoolAutoPingStatus(ctx context.Context) (mitm.PoolAutoPingView, error)
	UpdatePoolAutoPing(ctx context.Context, cfg mitm.PoolAutoPingConfig) (mitm.PoolAutoPingView, error)
	PoolActiveClients(ctx context.Context) (mitm.ActiveClientsStatus, error)
	SwitchPoolLocalAccount(ctx context.Context, id, target string) (mitm.SwitchAccountResult, error)
}

func (s *server) registerAntigravityPool(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/antigravity/pool", s.handleAntigravityPoolStatus)
	mux.HandleFunc("PUT /api/antigravity/pool", s.handleAntigravityPoolUpdate)
	mux.HandleFunc("POST /api/antigravity/pool/accounts", s.handleAntigravityPoolAddAccounts)
	mux.HandleFunc("DELETE /api/antigravity/pool/accounts/{id}", s.handleAntigravityPoolDeleteAccount)
	mux.HandleFunc("POST /api/antigravity/pool/import-sqlite", s.handleAntigravityPoolImportSQLite)
	mux.HandleFunc("POST /api/antigravity/pool/oauth/start", s.handleAntigravityPoolOAuthStart)
	mux.HandleFunc("POST /api/antigravity/pool/oauth/cancel", s.handleAntigravityPoolOAuthCancel)
	mux.HandleFunc("POST /api/antigravity/pool/reset", s.handleAntigravityPoolReset)
	mux.HandleFunc("POST /api/antigravity/pool/check", s.handleAntigravityPoolCheck)
	mux.HandleFunc("POST /api/antigravity/pool/warmup", s.handleAntigravityPoolWarmup)
	mux.HandleFunc("GET /api/antigravity/pool/export", s.handleAntigravityPoolExport)
	mux.HandleFunc("POST /api/antigravity/pool/export", s.handleAntigravityPoolExport)
	mux.HandleFunc("POST /api/antigravity/pool/accounts/{id}/disabled", s.handleAntigravityPoolAccountDisabled)
	mux.HandleFunc("POST /api/antigravity/pool/accounts/{id}/priority", s.handleAntigravityPoolAccountPriority)
	mux.HandleFunc("GET /api/antigravity/pool/autoping", s.handleAntigravityPoolAutoPingGet)
	mux.HandleFunc("PUT /api/antigravity/pool/autoping", s.handleAntigravityPoolAutoPingPut)
	mux.HandleFunc("GET /api/antigravity/pool/active-clients", s.handleAntigravityPoolActiveClients)
	mux.HandleFunc("POST /api/antigravity/pool/switch", s.handleAntigravityPoolSwitch)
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
	var cfg mitm.PoolConfig
	if err := decodeJSON(r, &cfg); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	st, err := pa.UpdatePoolConfig(r.Context(), cfg)
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_update_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolAddAccounts(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	const maxBodyBytes = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if len(raw) > maxBodyBytes {
		writeAdminError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "JSON payload exceeds 1 MiB limit")
		return
	}
	res, st, err := pa.AddPoolAccountsJSON(r.Context(), raw)
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_import_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res, "status": st})
}

func (s *server) handleAntigravityPoolImportSQLite(w http.ResponseWriter, r *http.Request) {
	if remoteRequest(r) {
		writeAdminError(w, http.StatusForbidden, "local_only", "SQLite path import is only available from localhost")
		return
	}
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var body struct {
		Path string `json:"path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if strings.TrimSpace(body.Path) == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "path is required")
		return
	}
	res, st, err := pa.ImportPoolSQLite(r.Context(), body.Path)
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_sqlite_import_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res, "status": st})
}

func (s *server) handleAntigravityPoolDeleteAccount(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "account id is required")
		return
	}
	st, err := pa.RemovePoolAccount(r.Context(), id)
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

func (s *server) handleAntigravityPoolOAuthStart(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	res, err := pa.StartPoolOAuth(r.Context())
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_oauth_start_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleAntigravityPoolOAuthCancel(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	writeJSON(w, http.StatusOK, pa.CancelPoolOAuth(r.Context()))
}

func (s *server) handleAntigravityPoolReset(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	st, err := pa.ResetPoolAccount(r.Context(), strings.TrimSpace(body.ID))
	if err != nil {
		writePoolError(w, http.StatusInternalServerError, "pool_reset_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolCheck(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	res, st, err := pa.CheckPoolAccounts(r.Context(), strings.TrimSpace(body.ID))
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_check_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res, "status": st})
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

func (s *server) handleAntigravityPoolWarmup(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var body struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil && !errors.Is(err, io.EOF) {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	res, st, err := pa.WarmupPoolAccounts(r.Context(), strings.TrimSpace(body.ID), strings.TrimSpace(body.Model))
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_warmup_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"result": res, "status": st})
}

func (s *server) handleAntigravityPoolExport(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && remoteRequest(r) {
		writeAdminError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use POST with {\"confirm\":true} for remote export")
		return
	}
	if r.Method == http.MethodPost {
		var body struct {
			Confirm bool `json:"confirm"`
		}
		if err := decodeJSON(r, &body); err != nil || !body.Confirm {
			writeAdminError(w, http.StatusBadRequest, "confirm_required", "Export confirmation is required")
			return
		}
	}
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	items, err := pa.ExportPoolAccounts(r.Context())
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_export_failed", err)
		return
	}
	if r.URL.Query().Get("download") == "true" {
		w.Header().Set("Content-Disposition", `attachment; filename="antigravity-accounts.json"`)
		w.Header().Set("X-Content-Type-Options", "nosniff")
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *server) handleAntigravityPoolAccountPriority(w http.ResponseWriter, r *http.Request) {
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
		Priority int `json:"priority"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	st, err := pa.SetPoolAccountPriority(r.Context(), id, body.Priority)
	if err != nil {
		writePoolError(w, http.StatusNotFound, "pool_account_not_found", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolAutoPingGet(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	v, err := pa.PoolAutoPingStatus(r.Context())
	if err != nil {
		writePoolError(w, http.StatusServiceUnavailable, "pool_unavailable", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) handleAntigravityPoolAutoPingPut(w http.ResponseWriter, r *http.Request) {
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var cfg mitm.PoolAutoPingConfig
	if err := decodeJSON(r, &cfg); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	v, err := pa.UpdatePoolAutoPing(r.Context(), cfg)
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_autoping_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (s *server) handleAntigravityPoolActiveClients(w http.ResponseWriter, r *http.Request) {
	if remoteRequest(r) {
		writeAdminError(w, http.StatusForbidden, "local_only", "Local client inspection is only available from localhost")
		return
	}
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	st, err := pa.PoolActiveClients(r.Context())
	if err != nil {
		writePoolError(w, http.StatusServiceUnavailable, "pool_unavailable", err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityPoolSwitch(w http.ResponseWriter, r *http.Request) {
	if remoteRequest(r) {
		writeAdminError(w, http.StatusForbidden, "local_only", "Local client switching is only available from localhost")
		return
	}
	pa := s.antigravityPoolAdmin(w)
	if pa == nil {
		return
	}
	var body struct {
		ID     string `json:"id"`
		Target string `json:"target"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	res, err := pa.SwitchPoolLocalAccount(r.Context(), strings.TrimSpace(body.ID), strings.TrimSpace(body.Target))
	if err != nil {
		writePoolError(w, http.StatusBadRequest, "pool_switch_failed", err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func writePoolError(w http.ResponseWriter, fallbackCode int, errKey string, err error) {
	code := fallbackCode
	if strings.Contains(err.Error(), "not initialized") {
		code = http.StatusServiceUnavailable
		errKey = "pool_unavailable"
	}
	writeAdminError(w, code, errKey, err.Error())
}

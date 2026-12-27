package api

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
	"github.com/Mag1cFall/AIStudio2API/internal/tokensaver"
)

// TokenSaverSimulateRequest defines the dry-run payload and optional config override.
type TokenSaverSimulateRequest struct {
	Body   json.RawMessage    `json:"body"`
	Config *tokensaver.Config `json:"config,omitempty"`
	Format string             `json:"format,omitempty"`
	Model  string             `json:"model,omitempty"`
}

// AntigravityDiagnosticsAdmin exposes MITM Doctor, TokenSaver presets/simulation, and public API toggle.
type AntigravityDiagnosticsAdmin interface {
	RunMITMDoctor(ctx context.Context) (mitm.DoctorReport, error)
	TokenSaverPresets() []tokensaver.PresetInfo
	SimulateTokenSaver(req TokenSaverSimulateRequest) (tokensaver.SimulateResult, error)
	UpdateTokenSaverPublicAPI(ctx context.Context, enabled bool) (bool, error)
}

func (s *server) registerAntigravityDiagnostics(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/antigravity/mitm/doctor", s.handleAntigravityMITMDoctor)
	mux.HandleFunc("GET /api/antigravity/tokensaver/presets", s.handleAntigravityTokenSaverPresets)
	mux.HandleFunc("POST /api/antigravity/tokensaver/simulate", s.handleAntigravityTokenSaverSimulate)
	mux.HandleFunc("PUT /api/antigravity/tokensaver/public-api", s.handleAntigravityTokenSaverPublicAPI)
}

func (s *server) antigravityDiagnosticsAdmin(w http.ResponseWriter) AntigravityDiagnosticsAdmin {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return nil
	}
	diag, ok := ag.(AntigravityDiagnosticsAdmin)
	if !ok {
		writeAdminError(w, http.StatusNotImplemented, "antigravity_diagnostics_unavailable", "Antigravity diagnostics are not supported")
		return nil
	}
	return diag
}

func (s *server) handleAntigravityMITMDoctor(w http.ResponseWriter, r *http.Request) {
	diag := s.antigravityDiagnosticsAdmin(w)
	if diag == nil {
		return
	}
	report, err := diag.RunMITMDoctor(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "mitm_doctor_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *server) handleAntigravityTokenSaverPresets(w http.ResponseWriter, _ *http.Request) {
	diag := s.antigravityDiagnosticsAdmin(w)
	if diag == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"presets": diag.TokenSaverPresets(),
	})
}

func (s *server) handleAntigravityTokenSaverSimulate(w http.ResponseWriter, r *http.Request) {
	diag := s.antigravityDiagnosticsAdmin(w)
	if diag == nil {
		return
	}
	var req TokenSaverSimulateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	result, err := diag.SimulateTokenSaver(req)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "simulate_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *server) handleAntigravityTokenSaverPublicAPI(w http.ResponseWriter, r *http.Request) {
	diag := s.antigravityDiagnosticsAdmin(w)
	if diag == nil {
		return
	}
	var payload struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(r, &payload); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	enabled, err := diag.UpdateTokenSaverPublicAPI(r.Context(), payload.Enabled)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "update_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tokenSaverPublicApi": enabled,
	})
}

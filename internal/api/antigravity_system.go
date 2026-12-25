package api

import (
	"context"
	"net/http"
)

// AntigravityAutoUpdateStatus describes the Blue-Green switcher auto-update state.
type AntigravityAutoUpdateStatus struct {
	Supported    bool   `json:"supported"`
	Enabled      bool   `json:"enabled"`
	ActiveSlot   string `json:"activeSlot,omitempty"`
	Deploying    bool   `json:"deploying"`
	WatchBinary  string `json:"watchBinary,omitempty"`
	LastDeployAt string `json:"lastDeployAt,omitempty"`
	LastError    string `json:"lastError,omitempty"`
}

// AntigravityAutoStartStatus describes the Windows elevated startup task state.
type AntigravityAutoStartStatus struct {
	Supported bool   `json:"supported"`
	Enabled   bool   `json:"enabled"`
	Elevated  bool   `json:"elevated"`
	TaskName  string `json:"taskName,omitempty"`
	Error     string `json:"error,omitempty"`
}

// AntigravitySystemStatus aggregates Blue-Green auto-update and Windows auto-start state.
type AntigravitySystemStatus struct {
	AutoUpdate AntigravityAutoUpdateStatus `json:"autoUpdate"`
	AutoStart  AntigravityAutoStartStatus  `json:"autoStart"`
}

// AntigravitySystemAdmin exposes system-level automation controls under /api/antigravity/system/*.
type AntigravitySystemAdmin interface {
	SetAutoUpdate(ctx context.Context, enabled bool) (AntigravityAutoUpdateStatus, error)
	TriggerDeploy(ctx context.Context) (AntigravityAutoUpdateStatus, error)
	SetAutoStart(ctx context.Context, enabled bool) (AntigravityAutoStartStatus, error)
}

func (s *server) registerAntigravitySystem(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/antigravity/system/auto-update", s.handleAntigravitySetAutoUpdate)
	mux.HandleFunc("POST /api/antigravity/system/deploy", s.handleAntigravityTriggerDeploy)
	mux.HandleFunc("POST /api/antigravity/system/autostart", s.handleAntigravitySetAutoStart)
}

func (s *server) antigravitySystemAdmin(w http.ResponseWriter) AntigravitySystemAdmin {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return nil
	}
	sys, ok := ag.(AntigravitySystemAdmin)
	if !ok {
		writeAdminError(w, http.StatusNotImplemented, "system_unavailable", "System controls are not configured")
		return nil
	}
	return sys
}

func (s *server) handleAntigravitySetAutoUpdate(w http.ResponseWriter, r *http.Request) {
	sys := s.antigravitySystemAdmin(w)
	if sys == nil {
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	res, err := sys.SetAutoUpdate(r.Context(), req.Enabled)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "auto_update_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleAntigravityTriggerDeploy(w http.ResponseWriter, r *http.Request) {
	sys := s.antigravitySystemAdmin(w)
	if sys == nil {
		return
	}
	res, err := sys.TriggerDeploy(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "deploy_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleAntigravitySetAutoStart(w http.ResponseWriter, r *http.Request) {
	sys := s.antigravitySystemAdmin(w)
	if sys == nil {
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	res, err := sys.SetAutoStart(r.Context(), req.Enabled)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "autostart_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

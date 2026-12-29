package api

import (
	"context"
	"net/http"
	"os"
	"strconv"

	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
	"github.com/Mag1cFall/AIStudio2API/internal/tokensaver"
)

// AntigravityMITMConfig is the editable MITM gateway configuration returned and accepted by the admin API.
type AntigravityMITMConfig struct {
	Enabled            bool   `json:"enabled"`
	ListenAddr         string `json:"listenAddr"`
	Dir                string `json:"dir"`
	HostsAutoManage    bool   `json:"hostsAutoManage"`
	FailsafeEnabled    bool   `json:"failsafeEnabled"`
	FailsafeOn429      bool   `json:"failsafeOn429"`
	BypassMode         bool   `json:"bypassMode"`
	HideNativeModels   bool   `json:"hideNativeModels"`
	InsecureUpstream   bool   `json:"insecureUpstream"`
	OverrideIDEVersion bool   `json:"overrideIdeVersion"`
	HoldOnRestartMs    int    `json:"holdOnRestartMs"`
}

// AntigravityStatus combines MITM gateway runtime status, hosts/CA metadata, and Token Saver telemetry.
type AntigravityStatus struct {
	MITM                AntigravityMITMConfig            `json:"mitm"`
	Gateway             mitm.GatewayStats                `json:"gateway"`
	CAExists            bool                             `json:"caExists"`
	TokenSaver          tokensaver.Config                `json:"tokenSaver"`
	TokenSaverPublicAPI bool                             `json:"tokenSaverPublicApi"`
	Stats               tokensaver.StatsSnapshot         `json:"stats"`
	Events              []tokensaver.Event               `json:"events"`
	AuthBypass          mitm.AntigravityAuthBypassStatus `json:"authBypass"`
	System              *AntigravitySystemStatus         `json:"system,omitempty"`
}

// AntigravityAdmin exposes native Antigravity MITM and Token Saver controls to the admin API.
type AntigravityAdmin interface {
	Status(ctx context.Context) (AntigravityStatus, error)
	InjectAuthBypass(ctx context.Context, email string) (AntigravityStatus, error)
	RemoveAuthBypass(ctx context.Context) (AntigravityStatus, error)
	UpdateMITMConfig(ctx context.Context, cfg AntigravityMITMConfig) (AntigravityStatus, error)
	StartMITM(ctx context.Context) (AntigravityStatus, error)
	StopMITM(ctx context.Context) (AntigravityStatus, error)
	ReloadMITM(ctx context.Context) error
	ClearMITMError(ctx context.Context) (AntigravityStatus, error)
	Import9Router(ctx context.Context, overwrite bool) (mitm.ImportSummary, error)
	ApplyHosts(ctx context.Context, takeOver bool) (mitm.HostsStatus, error)
	RemoveHosts(ctx context.Context) error
	TrustCA(ctx context.Context) error
	UpdateTokenSaverConfig(ctx context.Context, cfg tokensaver.Config) (tokensaver.Config, error)
	TokenSaverEvents(limit int) []tokensaver.Event
	Models(ctx context.Context) (mitm.ModelsSnapshot, error)
	UpsertModel(ctx context.Context, model mitm.CustomModel) (mitm.ModelsSnapshot, error)
	DeleteModel(ctx context.Context, id string) (mitm.ModelsSnapshot, error)
}

func (s *server) registerAntigravity(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/antigravity/status", s.handleAntigravityStatus)
	mux.HandleFunc("GET /api/antigravity/models", s.handleAntigravityModels)
	mux.HandleFunc("POST /api/antigravity/models", s.handleAntigravityUpsertModel)
	mux.HandleFunc("DELETE /api/antigravity/models/{id}", s.handleAntigravityDeleteModel)
	mux.HandleFunc("PUT /api/antigravity/mitm", s.handleAntigravityUpdateMITM)
	mux.HandleFunc("POST /api/antigravity/mitm/start", s.handleAntigravityStartMITM)
	mux.HandleFunc("POST /api/antigravity/mitm/stop", s.handleAntigravityStopMITM)
	mux.HandleFunc("POST /api/antigravity/mitm/reload", s.handleAntigravityReloadMITM)
	mux.HandleFunc("POST /api/antigravity/mitm/error/clear", s.handleAntigravityClearMITMError)
	mux.HandleFunc("POST /api/antigravity/mitm/import", s.handleAntigravityImport)
	mux.HandleFunc("POST /api/antigravity/mitm/hosts/apply", s.handleAntigravityApplyHosts)
	mux.HandleFunc("POST /api/antigravity/mitm/hosts/remove", s.handleAntigravityRemoveHosts)
	mux.HandleFunc("POST /api/antigravity/mitm/ca/trust", s.handleAntigravityTrustCA)
	mux.HandleFunc("POST /api/antigravity/auth-bypass/inject", s.handleAntigravityInjectAuthBypass)
	mux.HandleFunc("POST /api/antigravity/auth-bypass/remove", s.handleAntigravityRemoveAuthBypass)
	mux.HandleFunc("PUT /api/antigravity/tokensaver", s.handleAntigravityUpdateTokenSaver)
	mux.HandleFunc("GET /api/antigravity/tokensaver/events", s.handleAntigravityTokenSaverEvents)
	s.registerAntigravityDiagnostics(mux)
	s.registerAntigravitySystem(mux)
	s.registerAntigravityPool(mux)
}

func (s *server) antigravityAdmin(w http.ResponseWriter) AntigravityAdmin {
	if s.config.Antigravity == nil {
		writeAdminError(w, http.StatusNotImplemented, "antigravity_unavailable", "Antigravity MITM controller is not configured")
		return nil
	}
	return s.config.Antigravity
}

func (s *server) handleAntigravityStatus(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	status, err := ag.Status(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "antigravity_error", err.Error())
		return
	}
	if status.Gateway.CACertPath != "" {
		if _, statErr := os.Stat(status.Gateway.CACertPath); statErr == nil {
			status.CAExists = true
		}
	}
	if status.Events == nil {
		status.Events = []tokensaver.Event{}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleAntigravityUpdateMITM(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	var cfg AntigravityMITMConfig
	if err := decodeJSON(r, &cfg); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	status, err := ag.UpdateMITMConfig(r.Context(), cfg)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_config", err.Error())
		return
	}
	if status.Gateway.CACertPath != "" {
		if _, statErr := os.Stat(status.Gateway.CACertPath); statErr == nil {
			status.CAExists = true
		}
	}
	if status.Events == nil {
		status.Events = []tokensaver.Event{}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleAntigravityStartMITM(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	status, err := ag.StartMITM(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "mitm_start_failed", err.Error())
		return
	}
	if status.Gateway.CACertPath != "" {
		if _, statErr := os.Stat(status.Gateway.CACertPath); statErr == nil {
			status.CAExists = true
		}
	}
	if status.Events == nil {
		status.Events = []tokensaver.Event{}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleAntigravityStopMITM(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	status, err := ag.StopMITM(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "mitm_stop_failed", err.Error())
		return
	}
	if status.Gateway.CACertPath != "" {
		if _, statErr := os.Stat(status.Gateway.CACertPath); statErr == nil {
			status.CAExists = true
		}
	}
	if status.Events == nil {
		status.Events = []tokensaver.Event{}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleAntigravityReloadMITM(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	if err := ag.ReloadMITM(r.Context()); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "mitm_reload_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleAntigravityClearMITMError(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	status, err := ag.ClearMITMError(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "mitm_clear_error_failed", err.Error())
		return
	}
	if status.Gateway.CACertPath != "" {
		if _, statErr := os.Stat(status.Gateway.CACertPath); statErr == nil {
			status.CAExists = true
		}
	}
	if status.Events == nil {
		status.Events = []tokensaver.Event{}
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleAntigravityImport(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	var body struct {
		Overwrite bool `json:"overwrite"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	summary, err := ag.Import9Router(r.Context(), body.Overwrite)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "mitm_import_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (s *server) handleAntigravityApplyHosts(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	var body struct {
		TakeOver bool `json:"takeOver"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	hs, err := ag.ApplyHosts(r.Context(), body.TakeOver)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "hosts_apply_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, hs)
}

func (s *server) handleAntigravityRemoveHosts(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	if err := ag.RemoveHosts(r.Context()); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "hosts_remove_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleAntigravityTrustCA(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	if err := ag.TrustCA(r.Context()); err != nil {
		writeAdminError(w, http.StatusInternalServerError, "ca_trust_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *server) handleAntigravityInjectAuthBypass(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	var body struct {
		Email string `json:"email"`
	}
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSON(r, &body); err != nil {
			writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	}
	st, err := ag.InjectAuthBypass(r.Context(), body.Email)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "auth_bypass_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityRemoveAuthBypass(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	st, err := ag.RemoveAuthBypass(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "auth_bypass_remove_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *server) handleAntigravityUpdateTokenSaver(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	var cfg tokensaver.Config
	if err := decodeJSON(r, &cfg); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	updated, err := ag.UpdateTokenSaverConfig(r.Context(), cfg)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "tokensaver_update_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

func (s *server) handleAntigravityTokenSaverEvents(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	limit := 50
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			limit = min(parsed, 500)
		}
	}
	events := ag.TokenSaverEvents(limit)
	if events == nil {
		events = []tokensaver.Event{}
	}
	writeJSON(w, http.StatusOK, map[string][]tokensaver.Event{"events": events})
}

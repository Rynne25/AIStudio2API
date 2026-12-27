package api

import (
	"context"
	"net/http"
	"time"
)

// WatchdogIssue describes one diagnostic finding from the 4-layer health analyzer.
type WatchdogIssue struct {
	Severity     string   `json:"severity"`
	Layer        string   `json:"layer"`
	Title        string   `json:"title"`
	RootCause    string   `json:"rootCause"`
	Evidence     []string `json:"evidence"`
	SuggestedFix string   `json:"suggestedFix"`
	Route        string   `json:"route"`
}

// WatchdogMetrics summarizes the numeric health indicators across all 4 layers.
type WatchdogMetrics struct {
	LogErrors        int     `json:"logErrors"`
	LogWarnings      int     `json:"logWarnings"`
	RecentRequests   int64   `json:"recentRequests"`
	ErrorRatePct     float64 `json:"errorRatePct"`
	RateLimitedCount int64   `json:"rateLimitedCount"`
	FailedCount      int64   `json:"failedCount"`
	P95LatencyMS     float64 `json:"p95LatencyMs"`
	EnabledAccounts  int     `json:"enabledAccounts"`
	CoolingAccounts  int     `json:"coolingAccounts"`
	ErrorAccounts    int     `json:"errorAccounts"`
	ExpiredAccounts  int     `json:"expiredAccounts"`
	MITMRunning      bool    `json:"mitmRunning"`
	ServiceRunning   bool    `json:"serviceRunning"`
	CamoufoxReady    bool    `json:"camoufoxReady"`
}

// WatchdogReport is the structured 4-layer diagnostic report returned by the watchdog endpoint.
type WatchdogReport struct {
	Severity    string          `json:"severity"`
	Title       string          `json:"title"`
	Summary     string          `json:"summary"`
	Issues      []WatchdogIssue `json:"issues"`
	Metrics     WatchdogMetrics `json:"metrics"`
	GeneratedAt time.Time       `json:"generatedAt"`
	Cached      bool            `json:"cached"`
}

// WatchdogProvider is optionally implemented by AdminService to expose 4-layer health diagnostics.
type WatchdogProvider interface {
	DiagnoseWatchdog(ctx context.Context, forceRefresh bool) (WatchdogReport, error)
}

func (s *server) registerWatchdog(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/watchdog/diagnose", s.handleWatchdogDiagnose)
	mux.HandleFunc("GET /api/antigravity/watchdog", s.handleWatchdogDiagnose)
}

func (s *server) handleWatchdogDiagnose(w http.ResponseWriter, r *http.Request) {
	provider, ok := s.config.Admin.(WatchdogProvider)
	if !ok || provider == nil {
		writeAdminError(w, http.StatusNotImplemented, "watchdog_unavailable", "Watchdog diagnostic provider is not configured")
		return
	}
	forceRefresh := r.URL.Query().Get("refresh") == "1" || r.URL.Query().Get("force") == "true"
	report, err := provider.DiagnoseWatchdog(r.Context(), forceRefresh)
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "watchdog_error", err.Error())
		return
	}
	if report.Issues == nil {
		report.Issues = []WatchdogIssue{}
	}
	writeJSON(w, http.StatusOK, report)
}

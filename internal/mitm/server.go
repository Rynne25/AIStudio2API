package mitm

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/http2"
)

// GeminiHandler invokes AIStudio2API's in-process Gemini handler without a localhost HTTP hop.
type GeminiHandler func(w http.ResponseWriter, r *http.Request, model, method string)

// TokenSaverHook connects optional token optimization middleware without creating circular imports.
type TokenSaverHook interface {
	Apply(body []byte, model string, stream bool, bypassHeader string, userAgent string) (out []byte, eventID string, savedTokens int)
	RecordUsage(eventID string, completionTokens int)
}

// GatewayStats snapshots lightweight runtime counters for status endpoints and UI.
type GatewayStats struct {
	Running             bool     `json:"running"`
	ListenAddr          string   `json:"listenAddr"`
	TotalRequests       int64    `json:"totalRequests"`
	LocalRequests       int64    `json:"localRequests"`
	PassthroughRequests int64    `json:"passthroughRequests"`
	Errors              int64    `json:"errors"`
	LastError           string   `json:"lastError,omitempty"`
	ActiveHosts         []string `json:"activeHosts,omitempty"`
	ExternalHosts       bool     `json:"externalHosts"`
	ManagedHosts        bool     `json:"managedHosts"`
	CACertPath          string   `json:"caCertPath,omitempty"`
	TrustHint           string   `json:"trustHint,omitempty"`
}

// Gateway terminates TLS for Antigravity Cloud Code domains, serving mapped local models in-process
// and transparently forwarding unmapped traffic to real Google upstream servers.
type Gateway struct {
	mu            sync.RWMutex
	cfg           Config
	certs         *CertStore
	resolver      *ModelResolver
	hosts         *HostsManager
	dns           *UpstreamDNS
	upstream      *http.Client
	pool          *AntigravityPool
	geminiHandler GeminiHandler
	tokenSaver    TokenSaverHook
	quotaProvider QuotaProvider
	server        *http.Server
	listener      net.Listener
	running       bool

	// upstreamOverride allows unit tests to point passthrough requests at httptest.NewTLSServer.
	upstreamOverride string

	totalReqs       atomic.Int64
	localReqs       atomic.Int64
	passthroughReqs atomic.Int64
	errorCount      atomic.Int64
	lastErrMu       sync.RWMutex
	lastErr         string

	mockCacheMu   sync.RWMutex
	mockCachePath string
	mockCacheMod  time.Time
	mockCacheSize int64
	mockCacheTok  string
	mockCacheMail string
	mockCacheOK   bool
	mockTokenLoad func() (token, email string, ok bool)
}

// NewGateway initializes cert store, model resolver, hosts manager, and loopback-safe upstream transport.
func NewGateway(cfg Config, geminiHandler GeminiHandler, tokenSaver TokenSaverHook) (*Gateway, error) {
	cfg = cfg.WithDefaults()
	certs, err := NewCertStore(cfg.Dir)
	if err != nil {
		return nil, err
	}
	resolver, err := NewModelResolver(cfg.Dir)
	if err != nil {
		return nil, err
	}
	resolver.SetHideNativeModels(cfg.HideNativeModels)
	pool, poolErr := NewAntigravityPool(cfg.Dir)
	if poolErr != nil {
		slog.Warn("mitm pool initialization failed", "error", poolErr)
	}
	if pool != nil && !pool.HasOAuthSecret() {
		if sec := ResolveDefaultOAuthSecretFrom9Router(); sec != "" {
			pool.SetOAuthClientSecret(sec)
		}
	}
	dns := NewUpstreamDNS(cfg.UpstreamDNS)
	upstream := &http.Client{
		Transport: NewUpstreamRoundTripper(dns, cfg.InsecureUpstream),
		// Do not automatically follow redirects across Google hosts.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &Gateway{
		cfg:           cfg,
		certs:         certs,
		resolver:      resolver,
		hosts:         NewHostsManager(cfg.HostsPath),
		dns:           dns,
		upstream:      upstream,
		pool:          pool,
		geminiHandler: geminiHandler,
		tokenSaver:    tokenSaver,
	}, nil
}

// Pool returns the native Antigravity upstream account rotation pool.
func (g *Gateway) Pool() *AntigravityPool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.pool
}

// Start binds the TLS listener (HTTP/2 + HTTP/1.1) and optionally manages hosts if HostsAutoManage is true.
func (g *Gateway) Start(ctx context.Context) error {
	g.mu.Lock()
	if g.running {
		g.mu.Unlock()
		return nil
	}
	cfg := g.cfg
	certs := g.certs
	hosts := g.hosts
	g.mu.Unlock()

	if g.pool != nil {
		g.pool.Reopen()
	}
	if cfg.HostsAutoManage {
		if _, err := hosts.Apply(false); err != nil {
			wrapped := fmt.Errorf("mitm: apply hosts: %w", err)
			if isPermissionError(err) {
				wrapped = fmt.Errorf("mitm: apply hosts requires administrator/elevated privileges (run as Administrator or grant hosts file write access): %w", err)
			}
			g.setLastError(wrapped)
			return wrapped
		}
	}

	tlsCfg := &tls.Config{
		GetCertificate: certs.GetCertificate,
		NextProtos:     []string{"h2", "http/1.1"},
		MinVersion:     tls.VersionTLS12,
	}
	var lc net.ListenConfig
	rawLn, err := lc.Listen(ctx, "tcp", cfg.ListenAddr)
	if err != nil {
		wrapped := fmt.Errorf("mitm: listen %s: %w", cfg.ListenAddr, err)
		if isPermissionError(err) {
			wrapped = fmt.Errorf("mitm: listen %s requires administrator/elevated privileges (run as Administrator or use a non-privileged port): %w", cfg.ListenAddr, err)
		}
		g.setLastError(wrapped)
		return wrapped
	}
	srv := &http.Server{
		Handler:           g,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 30 * time.Second,
	}
	if err := http2.ConfigureServer(srv, &http2.Server{}); err != nil {
		_ = rawLn.Close()
		g.setLastError(err)
		return fmt.Errorf("mitm: configure http2: %w", err)
	}
	tlsLn := tls.NewListener(rawLn, tlsCfg)

	g.mu.Lock()
	g.server = srv
	g.listener = tlsLn
	g.running = true
	g.mu.Unlock()

	go func() {
		if err := srv.Serve(tlsLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			g.setLastError(err)
			slog.Warn("mitm gateway stopped unexpectedly", "error", err)
		}
		g.mu.Lock()
		if g.server == srv {
			g.running = false
		}
		g.mu.Unlock()
	}()
	return nil
}

// Addr returns the bound listener address (useful when listening on 127.0.0.1:0).
func (g *Gateway) Addr() string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if g.listener == nil {
		return ""
	}
	return g.listener.Addr().String()
}

// Stop gracefully shuts down the TLS listener and removes managed hosts markers if auto-managed.
func (g *Gateway) Stop(ctx context.Context) error {
	g.mu.Lock()
	srv := g.server
	cfg := g.cfg
	hosts := g.hosts
	g.server = nil
	g.listener = nil
	g.running = false
	g.mu.Unlock()

	var shutdownErr error
	if srv != nil {
		shutdownErr = srv.Shutdown(ctx)
	}
	if g.pool != nil {
		g.pool.Flush()
	}
	if cfg.HostsAutoManage {
		if err := hosts.Remove(); err != nil && shutdownErr == nil {
			shutdownErr = err
		}
	}
	return shutdownErr
}

// Status returns current listener, request counters, CA path, and hosts status.
func (g *Gateway) Status() GatewayStats {
	g.mu.RLock()
	running := g.running
	addr := g.cfg.ListenAddr
	if g.listener != nil {
		addr = g.listener.Addr().String()
	}
	certs := g.certs
	hosts := g.hosts
	g.mu.RUnlock()

	g.lastErrMu.RLock()
	lastErr := g.lastErr
	g.lastErrMu.RUnlock()

	stats := GatewayStats{
		Running:             running,
		ListenAddr:          addr,
		TotalRequests:       g.totalReqs.Load(),
		LocalRequests:       g.localReqs.Load(),
		PassthroughRequests: g.passthroughReqs.Load(),
		Errors:              g.errorCount.Load(),
		LastError:           lastErr,
		CACertPath:          certs.CACertPath(),
		TrustHint:           certs.InstallCATrustHint(),
	}
	if hs, err := hosts.Status(); err == nil {
		stats.ActiveHosts = hs.ActiveHosts
		stats.ExternalHosts = hs.ExternalEntries
		stats.ManagedHosts = hs.ManagedActive
	}
	return stats
}

// UpdateConfig updates runtime flags and refreshes upstream transport when DNS or TLS settings change.
func (g *Gateway) UpdateConfig(cfg Config) error {
	cfg = cfg.WithDefaults()
	g.mu.Lock()
	old := g.cfg
	g.cfg = cfg
	g.hosts = NewHostsManager(cfg.HostsPath)
	g.mu.Unlock()

	if old.Dir != cfg.Dir {
		certs, err := NewCertStore(cfg.Dir)
		if err != nil {
			return err
		}
		resolver, err := NewModelResolver(cfg.Dir)
		if err != nil {
			return err
		}
		resolver.SetHideNativeModels(cfg.HideNativeModels)
		g.mu.Lock()
		g.certs = certs
		g.resolver = resolver
		g.mu.Unlock()
	} else {
		g.mu.RLock()
		resolver := g.resolver
		g.mu.RUnlock()
		if resolver != nil {
			resolver.SetHideNativeModels(cfg.HideNativeModels)
		}
	}
	if old.InsecureUpstream != cfg.InsecureUpstream || !slicesEqual(old.UpstreamDNS, cfg.UpstreamDNS) {
		dns := NewUpstreamDNS(cfg.UpstreamDNS)
		upstream := &http.Client{
			Transport: NewUpstreamRoundTripper(dns, cfg.InsecureUpstream),
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		g.mu.Lock()
		g.dns = dns
		g.upstream = upstream
		g.mu.Unlock()
	}
	return nil
}

// SetQuotaProvider registers an optional callback that supplies live per-model quotaInfo for catalog responses.
func (g *Gateway) SetQuotaProvider(fn QuotaProvider) {
	g.mu.Lock()
	g.quotaProvider = fn
	g.mu.Unlock()
}

// ReloadMappings reloads all mapping JSON files from disk.
func (g *Gateway) ReloadMappings() error {
	g.mu.RLock()
	resolver := g.resolver
	g.mu.RUnlock()
	return resolver.Reload()
}

// Import9Router copies CA and config JSON files from Import9RouterDir into Dir without touching the source.
func (g *Gateway) Import9Router(overwrite bool) (ImportSummary, error) {
	g.mu.RLock()
	srcDir := g.cfg.Import9RouterDir
	dstDir := g.cfg.Dir
	certs := g.certs
	resolver := g.resolver
	g.mu.RUnlock()

	summary, err := ImportFrom9Router(srcDir, dstDir, overwrite)
	if err != nil {
		return summary, err
	}
	if err := certs.EnsureCACert(); err != nil {
		return summary, err
	}
	if err := resolver.Reload(); err != nil {
		return summary, err
	}
	if fsCfg, ok, fsErr := ReadLegacyFailsafeConfig(dstDir); fsErr == nil && ok {
		g.mu.Lock()
		if !g.cfg.FailsafeEnabled && fsCfg.Enabled {
			g.cfg.FailsafeEnabled = true
		}
		if !g.cfg.FailsafeOn429 && fsCfg.FallbackOn429 {
			g.cfg.FailsafeOn429 = true
		}
		g.mu.Unlock()
	}
	return summary, nil
}

// ApplyHosts adds AIStudio2API's marked entries to the hosts file.
func (g *Gateway) ApplyHosts(takeOver bool) (HostsStatus, error) {
	g.mu.RLock()
	hosts := g.hosts
	g.mu.RUnlock()
	return hosts.Apply(takeOver)
}

// RemoveHosts removes only AIStudio2API's marked entries from the hosts file.
func (g *Gateway) RemoveHosts() error {
	g.mu.RLock()
	hosts := g.hosts
	g.mu.RUnlock()
	return hosts.Remove()
}

// ServeHTTP handles Antigravity endpoints on intercepted hosts and transparently forwards everything else.
func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.totalReqs.Add(1)

	g.mu.RLock()
	cfg := g.cfg
	resolver := g.resolver
	g.mu.RUnlock()

	reqPath := r.URL.Path
	if reqPath == "/_mitm_health" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"status":"ok","service":"mitm"}`))
		}
		return
	}

	if !IsInterceptedHost(r.Host) {
		g.mu.RLock()
		override := g.upstreamOverride
		g.mu.RUnlock()
		if override == "" {
			g.writeError(w, http.StatusForbidden, fmt.Errorf("mitm: host %q is not in intercepted allowlist", normalizeHost(r.Host)))
			return
		}
		g.handlePassthrough(w, r, nil, "")
		return
	}

	if cfg.BypassMode {
		g.handlePassthrough(w, r, nil, "")
		return
	}

	if normalizeHost(r.Host) == "www.googleapis.com" {
		if g.tryHandleMockGoogleAuthEndpoint(w, r, reqPath) {
			return
		}
		g.handlePassthrough(w, r, nil, "")
		return
	}

	if g.tryHandleMockCodeAssistEndpoint(w, r, reqPath, resolver) {
		return
	}

	if r.Method != http.MethodPost {
		g.handlePassthrough(w, r, nil, "")
		return
	}

	switch {
	case strings.Contains(reqPath, ":fetchAvailableModels"):
		g.handleFetchAvailableModels(w, r, resolver)
	case strings.Contains(reqPath, ":countTokens"):
		g.handleModelEndpoint(w, r, resolver, cfg, "countTokens", false)
	case strings.Contains(reqPath, ":streamGenerateContent"):
		g.handleModelEndpoint(w, r, resolver, cfg, "streamGenerateContent", true)
	case strings.Contains(reqPath, ":generateContent"):
		g.handleModelEndpoint(w, r, resolver, cfg, "generateContent", false)
	default:
		g.handlePassthrough(w, r, nil, "")
	}
}

func (g *Gateway) activeMockBypass() (token, email string, ok bool) {
	if g != nil && g.mockTokenLoad != nil {
		return g.mockTokenLoad()
	}
	p := DefaultAntigravityTokenPath()
	if p == "" {
		return "", "", false
	}
	info, err := os.Stat(p)
	if err != nil {
		return "", "", false
	}
	if g != nil {
		g.mockCacheMu.RLock()
		if g.mockCachePath == p && g.mockCacheMod.Equal(info.ModTime()) && g.mockCacheSize == info.Size() {
			tok, mail, valid := g.mockCacheTok, g.mockCacheMail, g.mockCacheOK
			g.mockCacheMu.RUnlock()
			return tok, mail, valid
		}
		g.mockCacheMu.RUnlock()
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return "", "", false
	}
	var payload oauthTokenPayload
	if json.Unmarshal(raw, &payload) != nil || !isMockBypassAccessToken(payload.Token.AccessToken) {
		if g != nil {
			g.mockCacheMu.Lock()
			g.mockCachePath, g.mockCacheMod, g.mockCacheSize = p, info.ModTime(), info.Size()
			g.mockCacheTok, g.mockCacheMail, g.mockCacheOK = "", "", false
			g.mockCacheMu.Unlock()
		}
		return "", "", false
	}
	tok := strings.TrimSpace(payload.Token.AccessToken)
	email = strings.TrimSpace(payload.IDTokenEmail)
	if email == "" {
		email = "antigravity-bypass@local.dev"
	}
	if g != nil {
		g.mockCacheMu.Lock()
		g.mockCachePath, g.mockCacheMod, g.mockCacheSize = p, info.ModTime(), info.Size()
		g.mockCacheTok, g.mockCacheMail, g.mockCacheOK = tok, email, true
		g.mockCacheMu.Unlock()
	}
	return tok, email, true
}

func (g *Gateway) isMockBypassRequest(r *http.Request) (email string, ok bool) {
	if r == nil {
		return "", false
	}
	activeTok, activeEmail, hasMock := g.activeMockBypass()
	if !hasMock || activeTok == "" {
		return "", false
	}

	var candidate string
	authVals := r.Header.Values("Authorization")
	if len(authVals) > 1 {
		return "", false
	}
	if len(authVals) == 1 {
		auth := strings.TrimSpace(authVals[0])
		if len(auth) <= 7 || !strings.EqualFold(auth[:7], "Bearer ") {
			return "", false
		}
		candidate = strings.TrimSpace(auth[7:])
	} else {
		qVals := r.URL.Query()["access_token"]
		if len(qVals) != 1 {
			return "", false
		}
		candidate = strings.TrimSpace(qVals[0])
	}

	if !isMockBypassAccessToken(candidate) || len(candidate) != len(activeTok) {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(candidate), []byte(activeTok)) != 1 {
		return "", false
	}
	return activeEmail, true
}

func writeJSONBytes(w http.ResponseWriter, status int, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"error":"marshal response"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(raw)))
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func (g *Gateway) tryHandleMockGoogleAuthEndpoint(w http.ResponseWriter, r *http.Request, reqPath string) bool {
	if r.Method != http.MethodGet {
		return false
	}
	email, ok := g.isMockBypassRequest(r)
	if !ok {
		return false
	}
	switch reqPath {
	case "/oauth2/v3/tokeninfo":
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"scope": strings.Join([]string{
				"openid",
				"https://www.googleapis.com/auth/userinfo.email",
				"https://www.googleapis.com/auth/userinfo.profile",
				"https://www.googleapis.com/auth/aicode",
				"https://www.googleapis.com/auth/cloud-platform",
				"https://www.googleapis.com/auth/cclog",
				"https://www.googleapis.com/auth/experimentsandconfigs",
			}, " "),
			"expires_in": "315360000",
			"email":      email,
		})
		return true
	case "/oauth2/v2/userinfo":
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"id":      "antigravity-local-bypass",
			"email":   email,
			"name":    "Antigravity Bypass",
			"picture": "",
		})
		return true
	default:
		return false
	}
}

func (g *Gateway) tryHandleMockCodeAssistEndpoint(w http.ResponseWriter, r *http.Request, reqPath string, resolver *ModelResolver) bool {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		return false
	}
	if _, ok := g.isMockBypassRequest(r); !ok {
		return false
	}
	if r.Method == http.MethodGet {
		switch {
		case reqPath == "/v1internal/agentPlugins":
			writeJSONBytes(w, http.StatusOK, map[string]any{"agentPlugins": []any{}})
			return true
		case reqPath == "/v1internal/buildWithGooglePlugins":
			writeJSONBytes(w, http.StatusOK, map[string]any{"buildWithGooglePlugins": []any{}})
			return true
		case reqPath == "/v1internal/cascadeNuxes":
			writeJSONBytes(w, http.StatusOK, map[string]any{"cascadeNuxes": []any{}})
			return true
		case reqPath == "/v1internal/webDocsOptions":
			writeJSONBytes(w, http.StatusOK, map[string]any{"webDocsOptions": []any{}})
			return true
		case strings.HasSuffix(reqPath, ":listCloudAICompanionProjects"):
			writeJSONBytes(w, http.StatusOK, map[string]any{
				"projects": []any{
					map[string]any{
						"id":   "antigravity-local-bypass",
						"name": "projects/antigravity-local-bypass",
					},
				},
			})
			return true
		default:
			return false
		}
	}
	switch {
	case strings.HasSuffix(reqPath, ":loadCodeAssist"):
		freeTier := map[string]any{
			"id":        "free-tier",
			"name":      "Free",
			"isDefault": true,
		}
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"currentTier":             freeTier,
			"allowedTiers":            []any{freeTier},
			"cloudaicompanionProject": "antigravity-local-bypass",
		})
		return true
	case strings.HasSuffix(reqPath, ":onboardUser"),
		strings.HasSuffix(reqPath, ":onboardUserBackgroundTasks"):
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"name": "operations/antigravity-local-bypass",
			"done": true,
			"response": map[string]any{
				"@type": "type.googleapis.com/google.internal.cloud.code.v1internal.OnboardUserResponse",
				"cloudaicompanionProject": map[string]any{
					"id":   "antigravity-local-bypass",
					"name": "projects/antigravity-local-bypass",
				},
			},
		})
		return true
	case strings.HasSuffix(reqPath, ":fetchUserInfo"):
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"userSettings": map[string]any{},
		})
		return true
	case strings.HasSuffix(reqPath, ":getCodeAssistGlobalUserSetting"):
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"cloudaicompanionProject":     "antigravity-local-bypass",
			"freeTierDataCollectionOptin": false,
		})
		return true
	case strings.HasSuffix(reqPath, ":fetchAvailableModels"):
		g.mu.RLock()
		provider := g.quotaProvider
		g.mu.RUnlock()
		var quotas map[string]ModelQuota
		if provider != nil {
			quotas = provider()
		}
		mutated, mutErr := resolver.MutateCatalogWithQuotas([]byte(`{"models":{}}`), quotas)
		if mutErr != nil {
			g.setLastError(mutErr)
			writeJSONBytes(w, http.StatusOK, map[string]any{"models": map[string]any{}})
			return true
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(mutated)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(mutated)
		return true
	case strings.HasSuffix(reqPath, ":fetchAdminControls"):
		// Keep adminControlsApplicable=false so the client honors local user settings
		// rather than applying forced MDM overrides (or failing closed when offline).
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"adminControlsApplicable": false,
			"previewModelsEnabled":    true,
			"disableTelemetry":        true,
			"disableFeedback":         true,
			"mcpSetting": map[string]any{
				"mcpEnabled": true,
			},
			"browserSetting": map[string]any{
				"browserEnabled": true,
			},
			"extensionsSetting": map[string]any{
				"extensionsEnabled": true,
			},
			"adminControls": map[string]any{
				"mcpControls": map[string]any{
					"mcpEnabled": true,
				},
				"featureControls": map[string]any{
					"remoteControlEnabled": true,
					"remoteAgentsEnabled":  true,
					"localAgentsDisabled":  false,
					"liveVoiceEnabled":     true,
					"multiagentControls": map[string]any{
						"boostCommandDisabled":           false,
						"teamworkPreviewCommandDisabled": false,
					},
				},
				"browserControls": map[string]any{
					"browserEnabled": true,
				},
				"pluginControls": map[string]any{
					"pluginsDisabled":     false,
					"marketplaceDisabled": false,
				},
			},
		})
		return true
	case strings.HasSuffix(reqPath, ":listExperiments"):
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"flags": []any{
				map[string]any{"name": "enable-plugins", "boolValue": true},
				map[string]any{"name": "enable-plugin-sidebar-section", "boolValue": true},
				map[string]any{"name": "enable-plugin-auth", "boolValue": true},
				map[string]any{"name": "enable-plugin-themes", "boolValue": true},
				map[string]any{"name": "enable-plugin-card-auto-resume", "boolValue": true},
				map[string]any{"name": "enable-plugin-context-providers", "boolValue": true},
				map[string]any{"name": "enable-plugin-updates-menu", "boolValue": true},
				map[string]any{"name": "enable-remote-plugin-sync", "boolValue": false},
				map[string]any{"name": "enable-add-marketplace", "boolValue": true},
				map[string]any{"name": "enable-marketplace-search-tool", "boolValue": true},
				map[string]any{"name": "enable-agent-plugins-spec", "boolValue": true},
				map[string]any{"name": "enable-agent-plugins-spec-1-1", "boolValue": true},
				map[string]any{"name": "enable-customization-kind-agent", "boolValue": true},
				map[string]any{"name": "enable-customization-kind-hooks", "boolValue": true},
				map[string]any{"name": "enable-customization-kind-mcp", "boolValue": true},
				map[string]any{"name": "enable-customization-kind-plugin", "boolValue": true},
				map[string]any{"name": "enable-customization-kind-rule", "boolValue": true},
				map[string]any{"name": "enable-customization-kind-skill", "boolValue": true},
				map[string]any{"name": "enable-customization-kind-workflow", "boolValue": true},
				map[string]any{"name": "enable-mcp-apps", "boolValue": true},
				map[string]any{"name": "enable-mcp-plugin-auth", "boolValue": true},
				map[string]any{"name": "enable-mcp-oauth-redirect", "boolValue": true},
				map[string]any{"name": "enable-mcp-non-blocking-turn-load", "boolValue": true},
				map[string]any{"name": "enable-sidecars", "boolValue": true},
				map[string]any{"name": "enable-sidecar-sdk", "boolValue": true},
				map[string]any{"name": "enable-sidecar-pill-auto-open", "boolValue": true},
				map[string]any{"name": "scheduled-tasks-v2", "boolValue": true},
				map[string]any{"name": "enable-native-swarm", "boolValue": true},
				map[string]any{"name": "enable-teamwork-subagent", "boolValue": true},
				map[string]any{"name": "enable-persistent-agents", "boolValue": true},
				map[string]any{"name": "customization-token-budget", "intValue": "200000"},
				map[string]any{"name": "rules-token-budget", "intValue": "200000"},
			},
		})
		return true
	case strings.HasSuffix(reqPath, ":retrieveUserQuotaSummary"):
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"buckets": []any{},
			"groups":  []any{},
		})
		return true
	case strings.HasSuffix(reqPath, ":listModelConfigs"):
		writeJSONBytes(w, http.StatusOK, map[string]any{
			"allowedModelConfigs": []any{},
		})
		return true
	case strings.HasSuffix(reqPath, ":checkUrlDenylist"):
		// Offline local-bypass stub (only reached with the exact active mock token).
		writeJSONBytes(w, http.StatusOK, map[string]any{"isDenied": false})
		return true
	case strings.HasSuffix(reqPath, ":checkUrlAntivirus"):
		// Offline local-bypass stub (only reached with the exact active mock token).
		writeJSONBytes(w, http.StatusOK, map[string]any{"isClean": true})
		return true
	case strings.HasSuffix(reqPath, ":setUserSettings"),
		strings.HasSuffix(reqPath, ":setCodeAssistGlobalUserSetting"),
		strings.HasSuffix(reqPath, ":recordClientEvent"),
		strings.HasSuffix(reqPath, ":recordTrajectoryAnalytics"),
		strings.HasSuffix(reqPath, ":retrieveUserQuota"),
		strings.HasSuffix(reqPath, ":recordCodeAssistMetrics"),
		strings.HasSuffix(reqPath, ":fetchCodeCustomizationState"),
		strings.HasSuffix(reqPath, ":listAuthorizedDevices"):
		writeJSONBytes(w, http.StatusOK, map[string]any{})
		return true
	default:
		return false
	}
}

func (g *Gateway) handleFetchAvailableModels(w http.ResponseWriter, r *http.Request, resolver *ModelResolver) {
	g.passthroughReqs.Add(1)

	rawBody, err := readLimitedBody(r.Body, maxRequestBodyBytes)
	if err != nil {
		g.writeError(w, http.StatusRequestEntityTooLarge, err)
		return
	}

	resp, err := g.doUpstreamCatalogWithPool(r, rawBody)
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		g.writeError(w, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()

	respRaw, err := readLimitedBody(resp.Body, maxCatalogBodyBytes)
	if err != nil {
		g.writeError(w, http.StatusBadGateway, err)
		return
	}
	decoded, err := DecodeBody(respRaw, resp.Header.Get("Content-Encoding"), maxCatalogBodyBytes)
	if err != nil {
		g.writeError(w, http.StatusBadGateway, err)
		return
	}

	if resp.StatusCode == http.StatusOK {
		g.mu.RLock()
		provider := g.quotaProvider
		g.mu.RUnlock()
		var quotas map[string]ModelQuota
		if provider != nil {
			quotas = provider()
		}
		mutated, mutErr := resolver.MutateCatalogWithQuotas(decoded, quotas)
		if mutErr != nil {
			g.setLastError(mutErr)
			slog.Warn("mitm catalog mutation failed, returning upstream catalog", "error", mutErr)
		} else {
			decoded = mutated
		}
	}

	copyResponseHeaders(w.Header(), resp.Header)
	w.Header().Del("Content-Encoding")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(decoded)))
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(decoded)
}

func (g *Gateway) handleModelEndpoint(w http.ResponseWriter, r *http.Request, resolver *ModelResolver, cfg Config, method string, stream bool) {
	rawBody, err := readLimitedBody(r.Body, maxRequestBodyBytes)
	if err != nil {
		g.writeError(w, http.StatusRequestEntityTooLarge, err)
		return
	}
	decoded, err := DecodeBody(rawBody, r.Header.Get("Content-Encoding"), maxRequestBodyBytes)
	if err != nil {
		g.writeError(w, http.StatusRequestEntityTooLarge, err)
		return
	}

	var (
		meta     envelopeMeta
		hasMeta  bool
		rawModel string
	)
	if len(bytes.TrimSpace(decoded)) > 0 {
		parsedMeta, err := parseEnvelopeMeta(decoded)
		if err != nil {
			g.handlePassthrough(w, r, decoded, "")
			return
		}
		meta = parsedMeta
		hasMeta = true
	}

	rawModel = extractModelFromURLPath(r.URL.Path)
	if rawModel == "" {
		rawModel = meta.model
	}
	res := resolver.Resolve(rawModel, meta.thinking)

	if !res.IsLocal || g.geminiHandler == nil {
		g.handlePassthrough(w, r, decoded, res.OriginalModel)
		return
	}

	g.localReqs.Add(1)
	var innerBody []byte
	if hasMeta {
		innerBody, err = unwrapEnvelopeFromMeta(meta, decoded, res)
	} else {
		innerBody, err = UnwrapEnvelope(decoded, res)
	}
	if err != nil {
		g.writeError(w, http.StatusBadRequest, err)
		return
	}

	var eventID string
	if g.tokenSaver != nil && method != "countTokens" {
		out, evID, _ := g.tokenSaver.Apply(innerBody, res.Model, stream, r.Header.Get("X-AIStudio2API-Bypass-TokenSaver"), r.Header.Get("User-Agent"))
		if len(out) > 0 {
			innerBody = out
		}
		eventID = evID
	}

	isSSE := stream && strings.EqualFold(r.URL.Query().Get("alt"), "sse")
	fsEnabled := cfg.FailsafeEnabled
	fsOn429 := cfg.FailsafeOn429
	holdMax := resolveHoldDuration(cfg.HoldOnRestartMs)

	g.invokeLocalHandler(w, r, res, method, innerBody, decoded, eventID, isSSE, fsEnabled, fsOn429, holdMax)
}

func (g *Gateway) invokeLocalHandler(
	w http.ResponseWriter,
	r *http.Request,
	res Resolution,
	method string,
	innerBody []byte,
	decoded []byte,
	eventID string,
	isSSE bool,
	fsEnabled bool,
	fsOn429 bool,
	holdMax time.Duration,
) {
	pollInterval := defaultHoldPollMs * time.Millisecond
	var fellBack bool
	var lastEW *EnvelopeWriter

	status, commitFn := runWithHold(r.Context(), holdMax, pollInterval, func() (int, func(), bool) {
		fellBack = false
		localReq := cloneLocalRequest(r, innerBody)
		if fsEnabled {
			return g.attemptLocalWithFailsafe(w, localReq, res, method, isSSE, fsOn429, holdMax > 0, &fellBack, &lastEW)
		}
		return g.attemptLocalDirect(w, localReq, res, method, isSSE, holdMax > 0, &lastEW)
	})

	if fellBack {
		if lastEW != nil {
			_ = lastEW.Finish()
		}
		g.handlePassthrough(w, r, decoded, res.OriginalModel)
		return
	}
	if isHoldRetryableStatus(status) && fsEnabled {
		if lastEW != nil {
			_ = lastEW.Finish()
		}
		g.handlePassthrough(w, r, decoded, res.OriginalModel)
		return
	}
	if lastEW != nil {
		if err := lastEW.Finish(); err != nil {
			if commitFn != nil {
				g.writeError(w, http.StatusInternalServerError, err)
				return
			}
			g.setLastError(err)
		}
		if g.tokenSaver != nil && eventID != "" && lastEW.CompletionTokens() > 0 {
			g.tokenSaver.RecordUsage(eventID, lastEW.CompletionTokens())
		}
	}
	if commitFn != nil {
		commitFn()
	}
}

func (g *Gateway) attemptLocalWithFailsafe(
	w http.ResponseWriter,
	localReq *http.Request,
	res Resolution,
	method string,
	isSSE bool,
	fsOn429 bool,
	holdEnabled bool,
	fellBack *bool,
	lastEW **EnvelopeWriter,
) (int, func(), bool) {
	if !isSSE {
		buf := newBufferedWriter()
		ew := NewEnvelopeWriter(buf, false, false)
		g.geminiHandler(ew, localReq, res.Model, method)
		*lastEW = ew
		code := ew.StatusCode()
		if holdEnabled && isHoldRetryableStatus(code) {
			return code, func() { buf.copyTo(w) }, true
		}
		if code == http.StatusNotFound || (fsOn429 && code == http.StatusTooManyRequests) {
			*fellBack = true
			return code, nil, false
		}
		return code, func() { buf.copyTo(w) }, false
	}

	gate := newSSEFailsafeWriter(w, fsOn429, holdEnabled)
	ew := NewEnvelopeWriter(gate, true, false)
	g.geminiHandler(ew, localReq, res.Model, method)
	*lastEW = ew
	if holdEnabled && (gate.held || isHoldRetryableStatus(ew.StatusCode())) {
		_ = ew.Finish()
		*lastEW = nil
		code := gate.statusCode
		if !gate.held {
			code = ew.StatusCode()
			return code, func() {
				copyHeaderMap(w.Header(), gate.header)
				w.WriteHeader(code)
			}, true
		}
		return code, func() { gate.commitHeld(w) }, true
	}
	if gate.triggeredFallback() {
		*fellBack = true
		return http.StatusNotFound, nil, false
	}
	return http.StatusOK, nil, false
}

func (g *Gateway) attemptLocalDirect(
	w http.ResponseWriter,
	localReq *http.Request,
	res Resolution,
	method string,
	isSSE bool,
	holdEnabled bool,
	lastEW **EnvelopeWriter,
) (int, func(), bool) {
	if !holdEnabled {
		ew := NewEnvelopeWriter(w, isSSE, isSSE)
		g.geminiHandler(ew, localReq, res.Model, method)
		*lastEW = ew
		return ew.StatusCode(), nil, false
	}
	if !isSSE {
		buf := newBufferedWriter()
		ew := NewEnvelopeWriter(buf, false, false)
		g.geminiHandler(ew, localReq, res.Model, method)
		*lastEW = ew
		code := ew.StatusCode()
		return code, func() { buf.copyTo(w) }, isHoldRetryableStatus(code)
	}
	gate := newHoldGate(w, true)
	ew := NewEnvelopeWriter(gate, true, true)
	g.geminiHandler(ew, localReq, res.Model, method)
	*lastEW = ew
	if gate.held || isHoldRetryableStatus(ew.StatusCode()) {
		_ = ew.Finish()
		*lastEW = nil
		if !gate.held {
			code := ew.StatusCode()
			return code, func() {
				copyHeaderMap(w.Header(), gate.header)
				w.WriteHeader(code)
			}, true
		}
		return gate.status, func() { gate.commitBuffered(w) }, true
	}
	return gate.status, nil, false
}

func (g *Gateway) handlePassthrough(w http.ResponseWriter, r *http.Request, preReadBody []byte, model string) {
	g.passthroughReqs.Add(1)

	isGeneration := isGenerationEndpoint(r.URL.Path) || strings.Contains(r.URL.Path, ":countTokens")
	if preReadBody == nil && !isGeneration && normalizeHost(r.Host) == "www.googleapis.com" {
		g.handleStreamingPassthrough(w, r)
		return
	}

	body := preReadBody
	preserveContentEncoding := false
	if body == nil && r.Body != nil {
		raw, err := readLimitedBody(r.Body, maxRequestBodyBytes)
		if err != nil {
			g.writeError(w, http.StatusRequestEntityTooLarge, err)
			return
		}
		if decoded, decErr := DecodeBody(raw, r.Header.Get("Content-Encoding"), maxRequestBodyBytes); decErr == nil {
			body = decoded
		} else {
			if strings.Contains(decErr.Error(), "exceeds") {
				g.writeError(w, http.StatusRequestEntityTooLarge, decErr)
				return
			}
			// Forward unmodified raw bytes with original Content-Encoding preserved.
			body = raw
			preserveContentEncoding = true
		}
	}

	g.mu.RLock()
	overrideIDE := g.cfg.OverrideIDEVersion
	g.mu.RUnlock()

	targetHost := r.Host
	if isGeneration {
		targetHost = RewritePassthroughHost(r.Host)
		if !preserveContentEncoding {
			body = RewritePassthroughBody(body, model)
			if overrideIDE {
				body, _ = ApplyAntigravityIDEVersionOverride(body, nil, r.URL.Path, true, DefaultAntigravityIDEVersion)
			}
		}
	}

	var (
		resp *http.Response
		err  error
	)
	if isGeneration && g.Pool() != nil && g.Pool().Enabled() {
		resp, err = g.doUpstreamWithPool(r, targetHost, body, model, false, preserveContentEncoding)
	} else {
		if _, isMock := g.isMockBypassRequest(r); isMock && isGeneration {
			g.writeError(w, http.StatusServiceUnavailable, errors.New("mitm pool unavailable: enable 9router Antigravity pool to call native upstream models while mock auth bypass is active"))
			return
		}
		resp, err = g.doUpstream(r, targetHost, body, false, preserveContentEncoding)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			// Client disconnected or canceled the upstream passthrough request; do not pollute gateway error stats.
			return
		}
		g.writeError(w, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	streamResponse(w, resp.Body)
}

func shouldRetryPoolStatus(status int) bool {
	return status == http.StatusTooManyRequests ||
		status == http.StatusUnauthorized ||
		status == http.StatusForbidden ||
		status >= 500
}

func cloneResponseErrorHeaders(src http.Header) http.Header {
	if src == nil {
		return make(http.Header)
	}
	hdr := src.Clone()
	hdr.Del("Content-Length")
	hdr.Del("Content-Encoding")
	return hdr
}

func decodeOrFallbackErrorBody(raw []byte, contentEncoding string, statusCode int) []byte {
	if len(raw) == 0 {
		return raw
	}
	if strings.TrimSpace(contentEncoding) == "" {
		return raw
	}
	decoded, err := DecodeBody(raw, contentEncoding, 4096)
	if err == nil {
		return decoded
	}
	return []byte(fmt.Sprintf(`{"error":{"code":%d,"message":"upstream error (truncated compressed response)"}}`, statusCode))
}

func (g *Gateway) doUpstreamCatalogWithPool(r *http.Request, body []byte) (*http.Response, error) {
	if pool := g.Pool(); pool != nil && pool.Enabled() {
		return g.doUpstreamWithPool(r, r.Host, body, "", true, false)
	}
	if _, isMock := g.isMockBypassRequest(r); isMock {
		return nil, errors.New("mitm pool unavailable: enable 9router Antigravity pool to fetch native upstream catalog while mock auth bypass is active")
	}
	return g.doUpstream(r, r.Host, body, true, false)
}

func (g *Gateway) doUpstreamWithPool(orig *http.Request, targetHost string, body []byte, model string, isCatalog bool, preserveContentEncoding bool) (*http.Response, error) {
	pool := g.Pool()
	if pool == nil || !pool.Enabled() {
		if _, isMock := g.isMockBypassRequest(orig); isMock {
			return nil, errors.New("mitm pool unavailable")
		}
		return g.doUpstream(orig, targetHost, body, isCatalog, preserveContentEncoding)
	}
	maxRetries := pool.Config().MaxRetries
	if maxRetries <= 0 {
		maxRetries = defaultPoolMaxRetries
	}
	maxAttempts := maxRetries + 1
	excluded := make(map[string]bool, maxAttempts)
	var (
		lastResp *http.Response
		lastErr  error
	)

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if orig.Context().Err() != nil {
			return nil, orig.Context().Err()
		}
		acc, err := pool.Acquire(orig.Context(), model, excluded)
		if err != nil {
			if lastResp != nil {
				return lastResp, nil
			}
			if lastErr != nil {
				return nil, lastErr
			}
			// Never leak a local mock bypass token to real Google upstream when the pool is exhausted.
			if _, isMock := g.isMockBypassRequest(orig); isMock {
				return nil, fmt.Errorf("mitm pool unavailable: %w", err)
			}
			return g.doUpstream(orig, targetHost, body, isCatalog, preserveContentEncoding)
		}
		excluded[acc.ID] = true
		if attempt > 0 {
			pool.ReportRetry()
		}

		attemptBody := body
		if !preserveContentEncoding && len(body) > 0 && acc.ProjectID != "" {
			attemptBody = RewriteBodyProject(body, acc.ProjectID)
		}

		resp, err := g.doUpstreamAttempt(orig, targetHost, attemptBody, isCatalog, preserveContentEncoding, acc.AccessToken)
		if err != nil {
			if errors.Is(err, context.Canceled) || orig.Context().Err() != nil {
				return nil, err
			}
			lastErr = err
			pool.ReportFailure(acc.ID, model, http.StatusBadGateway, 0, err.Error())
			continue
		}

		// On 401, try one forced refresh for this same account before rotating.
		if resp.StatusCode == http.StatusUnauthorized {
			rawErr, _ := readLimitedBody(resp.Body, 4096)
			rawErr = decodeOrFallbackErrorBody(rawErr, resp.Header.Get("Content-Encoding"), resp.StatusCode)
			_ = resp.Body.Close()
			if orig.Context().Err() != nil {
				return nil, orig.Context().Err()
			}
			refreshedTok, refErr := pool.RefreshAccountToken(orig.Context(), acc.ID)
			if refErr != nil {
				if errors.Is(refErr, context.Canceled) || orig.Context().Err() != nil {
					return nil, refErr
				}
				pool.ReportFailure(acc.ID, model, http.StatusUnauthorized, 0, string(rawErr))
				hdr := cloneResponseErrorHeaders(resp.Header)
				lastResp = &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader(rawErr)),
				}
				if attempt+1 < maxAttempts {
					continue
				}
				return lastResp, nil
			}
			if refreshedTok != "" {
				if orig.Context().Err() != nil {
					return nil, orig.Context().Err()
				}
				resp2, err2 := g.doUpstreamAttempt(orig, targetHost, attemptBody, isCatalog, preserveContentEncoding, refreshedTok)
				if err2 != nil {
					if errors.Is(err2, context.Canceled) || orig.Context().Err() != nil {
						return nil, err2
					}
					lastErr = err2
					pool.ReportFailure(acc.ID, model, http.StatusBadGateway, 0, err2.Error())
					continue
				}
				resp = resp2
			}
		}

		if shouldRetryPoolStatus(resp.StatusCode) {
			rawErr, _ := readLimitedBody(resp.Body, 4096)
			rawErr = decodeOrFallbackErrorBody(rawErr, resp.Header.Get("Content-Encoding"), resp.StatusCode)
			retryAfter := ParseRetryAfter(resp.Header, time.Now())
			pool.ReportFailure(acc.ID, model, resp.StatusCode, retryAfter, string(rawErr))
			hdr := cloneResponseErrorHeaders(resp.Header)
			if attempt+1 < maxAttempts {
				_ = resp.Body.Close()
				lastResp = &http.Response{
					StatusCode: resp.StatusCode,
					Header:     hdr,
					Body:       io.NopCloser(bytes.NewReader(rawErr)),
				}
				continue
			}
			_ = resp.Body.Close()
			return &http.Response{
				StatusCode: resp.StatusCode,
				Header:     hdr,
				Body:       io.NopCloser(bytes.NewReader(rawErr)),
			}, nil
		}

		pool.ReportSuccess(acc.ID, model)
		return resp, nil
	}

	if lastResp != nil {
		return lastResp, nil
	}
	return nil, lastErr
}

func (g *Gateway) buildUpstreamURL(r *http.Request, targetHost, override string) (*url.URL, error) {
	if override != "" {
		parsed, err := url.Parse(override)
		if err != nil {
			return nil, err
		}
		return &url.URL{
			Scheme:   parsed.Scheme,
			Host:     parsed.Host,
			Path:     r.URL.Path,
			RawQuery: r.URL.RawQuery,
		}, nil
	}
	host := normalizeHost(targetHost)
	if host == "" {
		return nil, fmt.Errorf("mitm: empty target host")
	}
	if !IsInterceptedHost(host) {
		return nil, fmt.Errorf("mitm: target host %q is not allowed", host)
	}
	return &url.URL{
		Scheme:   "https",
		Host:     host,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
	}, nil
}

var passthroughBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 32*1024)
		return &b
	},
}

func streamResponse(w http.ResponseWriter, body io.Reader) {
	flusher, canFlush := w.(http.Flusher)
	bufPtr := passthroughBufPool.Get().(*[]byte)
	buf := *bufPtr
	defer passthroughBufPool.Put(bufPtr)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if readErr != nil {
			return
		}
	}
}

func (g *Gateway) handleStreamingPassthrough(w http.ResponseWriter, r *http.Request) {
	g.mu.RLock()
	client := g.upstream
	override := g.upstreamOverride
	g.mu.RUnlock()

	targetURL, err := g.buildUpstreamURL(r, r.Host, override)
	if err != nil {
		status := http.StatusBadGateway
		if strings.Contains(err.Error(), "not allowed") {
			status = http.StatusForbidden
		}
		g.writeError(w, status, err)
		return
	}

	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL.String(), r.Body)
	if err != nil {
		g.writeError(w, http.StatusBadGateway, err)
		return
	}
	copyPassthroughHeaders(req.Header, r.Header)
	if r.ContentLength >= 0 {
		req.ContentLength = r.ContentLength
	}
	if override == "" {
		req.Host = targetURL.Host
	}

	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
			return
		}
		g.writeError(w, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	streamResponse(w, resp.Body)
}

func (g *Gateway) doUpstream(orig *http.Request, targetHost string, body []byte, isCatalog bool, preserveContentEncoding bool) (*http.Response, error) {
	return g.doUpstreamAttempt(orig, targetHost, body, isCatalog, preserveContentEncoding, "")
}

func (g *Gateway) doUpstreamAttempt(orig *http.Request, targetHost string, body []byte, isCatalog bool, preserveContentEncoding bool, overrideBearer string) (*http.Response, error) {
	g.mu.RLock()
	client := g.upstream
	override := g.upstreamOverride
	overrideIDE := g.cfg.OverrideIDEVersion
	g.mu.RUnlock()

	var targetURL *url.URL
	if override != "" {
		parsed, err := url.Parse(override)
		if err != nil {
			return nil, err
		}
		targetURL = &url.URL{
			Scheme:   parsed.Scheme,
			Host:     parsed.Host,
			Path:     orig.URL.Path,
			RawQuery: orig.URL.RawQuery,
		}
	} else {
		host := normalizeHost(targetHost)
		if host == "" {
			host = InterceptedHosts[0]
		}
		targetURL = &url.URL{
			Scheme:   "https",
			Host:     host,
			Path:     orig.URL.Path,
			RawQuery: orig.URL.RawQuery,
		}
	}

	var bodyReader io.Reader
	if len(body) > 0 {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(orig.Context(), orig.Method, targetURL.String(), bodyReader)
	if err != nil {
		return nil, err
	}
	if !isCatalog && overrideIDE && isGenerationEndpoint(orig.URL.Path) {
		RewritePassthroughHeaders(req.Header, orig.Header, false)
	} else {
		copyPassthroughHeaders(req.Header, orig.Header)
	}
	if len(body) > 0 {
		req.ContentLength = int64(len(body))
		if preserveContentEncoding {
			if ce := orig.Header.Get("Content-Encoding"); ce != "" {
				req.Header.Set("Content-Encoding", ce)
			}
		} else {
			req.Header.Del("Content-Encoding")
		}
		req.Header.Set("Content-Length", fmt.Sprintf("%d", len(body)))
	}
	if isCatalog {
		req.Header.Del("If-None-Match")
		req.Header.Del("If-Modified-Since")
		req.Header.Set("Accept-Encoding", "gzip, br")
	}
	if overrideBearer != "" {
		req.Header.Set("Authorization", "Bearer "+overrideBearer)
	}
	if override == "" {
		req.Host = normalizeHost(targetHost)
	}
	return client.Do(req)
}

func redactError(err error) string {
	if err == nil {
		return "mitm gateway error"
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.URL != "" {
		if parsed, parseErr := url.Parse(urlErr.URL); parseErr == nil && parsed.RawQuery != "" {
			q := parsed.Query()
			redacted := false
			for _, key := range []string{"access_token", "token", "key", "client_secret", "refresh_token"} {
				if q.Has(key) {
					q.Set(key, "[REDACTED]")
					redacted = true
				}
			}
			if redacted {
				parsed.RawQuery = q.Encode()
				return fmt.Sprintf("%s %q: %v", urlErr.Op, parsed.String(), urlErr.Err)
			}
		}
	}
	return err.Error()
}

func (g *Gateway) writeError(w http.ResponseWriter, status int, err error) {
	g.errorCount.Add(1)
	g.setLastError(err)
	msg := redactError(err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    status,
			"message": msg,
		},
	})
}

func (g *Gateway) setLastError(err error) {
	if err == nil {
		return
	}
	msg := redactError(err)
	g.lastErrMu.Lock()
	g.lastErr = msg
	g.lastErrMu.Unlock()
}

// ClearLastError resets the displayed gateway error message and error counter.
func (g *Gateway) ClearLastError() {
	g.errorCount.Store(0)
	g.lastErrMu.Lock()
	g.lastErr = ""
	g.lastErrMu.Unlock()
}

func readLimitedBody(r io.Reader, limit int64) ([]byte, error) {
	if r == nil {
		return nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("mitm: body exceeds %d bytes", limit)
	}
	return data, nil
}

func copyResponseHeaders(dst, src http.Header) {
	for k, vals := range src {
		lk := strings.ToLower(k)
		if lk == "connection" || lk == "keep-alive" || lk == "transfer-encoding" || lk == "upgrade" || lk == "proxy-connection" || lk == "te" {
			continue
		}
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func copyPassthroughHeaders(dst, src http.Header) {
	copyResponseHeaders(dst, src)
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

type bufferedWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func newBufferedWriter() *bufferedWriter {
	return &bufferedWriter{header: make(http.Header), status: http.StatusOK}
}

func (b *bufferedWriter) Header() http.Header         { return b.header }
func (b *bufferedWriter) WriteHeader(code int)        { b.status = code }
func (b *bufferedWriter) Write(p []byte) (int, error) { return b.buf.Write(p) }
func isPermissionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) && (errno == 5 || errno == 10013) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "permission denied") || strings.Contains(msg, "access is denied")
}

func (b *bufferedWriter) copyTo(w http.ResponseWriter) {
	for k, vals := range b.header {
		w.Header().Del(k)
		for _, v := range vals {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(b.status)
	_, _ = w.Write(b.buf.Bytes())
}

// sseFailsafeWriter intercepts pre-commit status codes for SSE streams so 404 (or 429 when enabled)
// can cleanly fall back to upstream passthrough while HTTP 200 streams immediately with zero buffering.
type sseFailsafeWriter struct {
	w           http.ResponseWriter
	flusher     http.Flusher
	fallback429 bool
	holdEnabled bool
	header      http.Header
	statusCode  int
	buf         bytes.Buffer
	committed   bool
	fallback    bool
	held        bool
}

func newSSEFailsafeWriter(w http.ResponseWriter, fallback429, holdEnabled bool) *sseFailsafeWriter {
	flusher, _ := w.(http.Flusher)
	return &sseFailsafeWriter{
		w:           w,
		flusher:     flusher,
		fallback429: fallback429,
		holdEnabled: holdEnabled,
		header:      make(http.Header),
		statusCode:  http.StatusOK,
	}
}

func (s *sseFailsafeWriter) Header() http.Header { return s.header }

func (s *sseFailsafeWriter) WriteHeader(code int) {
	if s.committed || s.fallback || s.held {
		return
	}
	s.statusCode = code
	if s.holdEnabled && isHoldRetryableStatus(code) {
		s.held = true
		return
	}
	if code == http.StatusNotFound || (s.fallback429 && code == http.StatusTooManyRequests) {
		s.fallback = true
		return
	}
	copyHeaderMap(s.w.Header(), s.header)
	s.w.WriteHeader(code)
	s.committed = true
}

func (s *sseFailsafeWriter) Write(p []byte) (int, error) {
	if s.fallback {
		return len(p), nil
	}
	if s.held {
		return s.buf.Write(p)
	}
	if !s.committed {
		s.WriteHeader(http.StatusOK)
	}
	return s.w.Write(p)
}

func (s *sseFailsafeWriter) commitHeld(dst http.ResponseWriter) {
	if s.committed || s.fallback {
		return
	}
	copyHeaderMap(dst.Header(), s.header)
	dst.WriteHeader(s.statusCode)
	if s.buf.Len() > 0 {
		_, _ = dst.Write(s.buf.Bytes())
	}
	s.committed = true
}

func (s *sseFailsafeWriter) Flush() {
	if s.fallback || s.held || !s.committed {
		return
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
}

func (s *sseFailsafeWriter) triggeredFallback() bool { return s.fallback }

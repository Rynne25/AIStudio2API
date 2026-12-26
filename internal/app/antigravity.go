package app

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
	"github.com/Mag1cFall/AIStudio2API/internal/tokensaver"
)

type tokenSaverAdapter struct {
	pipeline *tokensaver.Pipeline
}

func (a tokenSaverAdapter) Apply(body []byte, model string, stream bool, bypassHeader string, userAgent string) ([]byte, string, int) {
	if a.pipeline == nil {
		return body, "", 0
	}
	out, ev, err := a.pipeline.ApplyGemini(body, tokensaver.ApplyOptions{
		Provider:     "antigravity",
		Model:        model,
		Format:       "gemini",
		UserAgent:    userAgent,
		Stream:       stream,
		BypassHeader: bypassHeader,
	})
	if err != nil {
		return body, "", 0
	}
	return out, ev.EventID, ev.TokensSaved
}

func (a tokenSaverAdapter) RecordUsage(eventID string, completionTokens int) {
	if a.pipeline != nil {
		a.pipeline.RecordUsage(eventID, completionTokens)
	}
}

type antigravityController struct {
	mu              sync.Mutex
	configPath      string
	tokenSaverPath  string
	mitmCfg         api.AntigravityMITMConfig
	gateway         *mitm.Gateway
	pipeline        *tokensaver.Pipeline
	internalHandler atomic.Pointer[http.Handler]
	manager         *runtimeManager
}

func newAntigravityController(configPath string, cfg config.Config, manager *runtimeManager) (*antigravityController, error) {
	tsPath := strings.TrimSpace(cfg.TokenSaverConfig)
	if tsPath == "" {
		tsPath = "runtime/token-saver/config.json"
	}
	tsCfg, err := tokensaver.LoadConfig(tsPath)
	if err != nil {
		tsCfg = tokensaver.DefaultConfig()
	}
	if _, statErr := os.Stat(tsPath); os.IsNotExist(statErr) {
		tsCfg.Enabled = cfg.TokenSaverEnabled
	}
	pipeline := tokensaver.NewPipeline(tsCfg)

	mitmCfg := api.AntigravityMITMConfig{
		Enabled:          cfg.AntigravityMITMEnabled,
		ListenAddr:       cfg.AntigravityMITMListen,
		Dir:              cfg.AntigravityMITMDir,
		HostsAutoManage:  cfg.AntigravityMITMHostsAuto,
		FailsafeEnabled:  cfg.AntigravityMITMFailsafe,
		FailsafeOn429:    cfg.AntigravityMITMFailsafe429,
		BypassMode:       cfg.AntigravityMITMBypass,
		HideNativeModels: cfg.AntigravityMITMHideNative,
		InsecureUpstream: cfg.AntigravityMITMInsecureUpstream,
	}
	ctrl := &antigravityController{
		configPath:     configPath,
		tokenSaverPath: tsPath,
		mitmCfg:        mitmCfg,
		pipeline:       pipeline,
		manager:        manager,
	}
	gw, err := mitm.NewGateway(toMITMConfig(mitmCfg), ctrl.handleGemini, tokenSaverAdapter{pipeline: pipeline})
	if err != nil {
		return nil, err
	}
	ctrl.gateway = gw
	return ctrl, nil
}

func (c *antigravityController) setInternalHandler(h http.Handler) {
	c.internalHandler.Store(&h)
}

func (c *antigravityController) handleGemini(w http.ResponseWriter, r *http.Request, model, method string) {
	ptr := c.internalHandler.Load()
	if ptr == nil || *ptr == nil {
		http.Error(w, `{"error":{"code":503,"message":"internal handler not ready"}}`, http.StatusServiceUnavailable)
		return
	}
	req := r.Clone(r.Context())
	req.URL.Path = "/v1beta/models/" + strings.TrimPrefix(model, "models/") + ":" + method
	req.URL.RawPath = ""
	req.Method = http.MethodPost
	req.Header.Set("Content-Type", "application/json")
	(*ptr).ServeHTTP(w, req)
}

func toMITMConfig(cfg api.AntigravityMITMConfig) mitm.Config {
	return mitm.Config{
		Enabled:          cfg.Enabled,
		ListenAddr:       cfg.ListenAddr,
		Dir:              cfg.Dir,
		HostsAutoManage:  cfg.HostsAutoManage,
		FailsafeEnabled:  cfg.FailsafeEnabled,
		FailsafeOn429:    cfg.FailsafeOn429,
		BypassMode:       cfg.BypassMode,
		HideNativeModels: cfg.HideNativeModels,
		InsecureUpstream: cfg.InsecureUpstream,
	}.WithDefaults()
}

func (c *antigravityController) statusLocked() api.AntigravityStatus {
	events := c.pipeline.RecentEvents(50)
	if events == nil {
		events = []tokensaver.Event{}
	}
	return api.AntigravityStatus{
		MITM:       c.mitmCfg,
		Gateway:    c.gateway.Status(),
		TokenSaver: c.pipeline.GetConfig(),
		Stats:      c.pipeline.SnapshotStats(),
		Events:     events,
		AuthBypass: mitm.CheckAuthBypass(""),
	}
}

func (c *antigravityController) InjectAuthBypass(ctx context.Context, email string) (api.AntigravityStatus, error) {
	if _, err := mitm.InjectAuthBypass("", email); err != nil {
		st, _ := c.Status(ctx)
		return st, err
	}
	return c.Status(ctx)
}

func (c *antigravityController) RemoveAuthBypass(ctx context.Context) (api.AntigravityStatus, error) {
	if _, err := mitm.RemoveAuthBypass(""); err != nil {
		st, _ := c.Status(ctx)
		return st, err
	}
	return c.Status(ctx)
}

func (c *antigravityController) Status(ctx context.Context) (api.AntigravityStatus, error) {
	c.mu.Lock()
	st := c.statusLocked()
	c.mu.Unlock()
	sys := c.systemStatus(ctx)
	st.System = &sys
	return st, nil
}

func (c *antigravityController) UpdateMITMConfig(ctx context.Context, next api.AntigravityMITMConfig) (api.AntigravityStatus, error) {
	if strings.TrimSpace(next.ListenAddr) == "" {
		next.ListenAddr = ":443"
	}
	if strings.TrimSpace(next.Dir) == "" {
		next.Dir = "runtime/mitm"
	}
	if err := c.persistMITMConfig(next); err != nil {
		return api.AntigravityStatus{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	wasEnabled := c.mitmCfg.Enabled
	c.mitmCfg = next
	if err := c.gateway.UpdateConfig(toMITMConfig(next)); err != nil {
		return api.AntigravityStatus{}, err
	}
	if next.Enabled && !wasEnabled {
		if err := c.gateway.Start(ctx); err != nil {
			return api.AntigravityStatus{}, err
		}
	} else if !next.Enabled && wasEnabled {
		if err := c.gateway.Stop(ctx); err != nil {
			return api.AntigravityStatus{}, err
		}
	}
	return c.statusLocked(), nil
}

func (c *antigravityController) persistMITMConfig(next api.AntigravityMITMConfig) error {
	if c.manager != nil {
		c.manager.configMu.Lock()
		defer c.manager.configMu.Unlock()
	}
	saved, err := config.Load(c.configPath)
	if err != nil {
		return err
	}
	saved.AntigravityMITMEnabled = next.Enabled
	saved.AntigravityMITMListen = next.ListenAddr
	saved.AntigravityMITMDir = next.Dir
	saved.AntigravityMITMHostsAuto = next.HostsAutoManage
	saved.AntigravityMITMFailsafe = next.FailsafeEnabled
	saved.AntigravityMITMFailsafe429 = next.FailsafeOn429
	saved.AntigravityMITMBypass = next.BypassMode
	saved.AntigravityMITMHideNative = next.HideNativeModels
	saved.AntigravityMITMInsecureUpstream = next.InsecureUpstream
	return saved.Save(c.configPath)
}

func (c *antigravityController) StartMITM(ctx context.Context) (api.AntigravityStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.gateway.Start(ctx); err != nil {
		return api.AntigravityStatus{}, err
	}
	return c.statusLocked(), nil
}

func (c *antigravityController) StopMITM(ctx context.Context) (api.AntigravityStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.gateway.Stop(ctx); err != nil {
		return api.AntigravityStatus{}, err
	}
	return c.statusLocked(), nil
}

func (c *antigravityController) ReloadMITM(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gateway.ReloadMappings()
}

func (c *antigravityController) Import9Router(_ context.Context, overwrite bool) (mitm.ImportSummary, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gateway.Import9Router(overwrite)
}

func (c *antigravityController) ApplyHosts(_ context.Context, takeOver bool) (mitm.HostsStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gateway.ApplyHosts(takeOver)
}

func (c *antigravityController) RemoveHosts(_ context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gateway.RemoveHosts()
}

func (c *antigravityController) TrustCA(_ context.Context) error {
	c.mu.Lock()
	certPath := c.gateway.Status().CACertPath
	c.mu.Unlock()
	if certPath == "" {
		return fmt.Errorf("CA certificate path is empty")
	}
	return mitm.TrustRootCAWindows(certPath)
}

func (c *antigravityController) UpdateTokenSaverConfig(_ context.Context, cfg tokensaver.Config) (tokensaver.Config, error) {
	if err := tokensaver.SaveConfig(c.tokenSaverPath, cfg); err != nil {
		return tokensaver.Config{}, err
	}
	c.pipeline.UpdateConfig(cfg)
	if c.manager != nil {
		c.manager.configMu.Lock()
		saved, err := config.Load(c.configPath)
		if err == nil {
			saved.TokenSaverEnabled = cfg.Enabled
			_ = saved.Save(c.configPath)
		}
		c.manager.configMu.Unlock()
	}
	return c.pipeline.GetConfig(), nil
}

func (c *antigravityController) TokenSaverEvents(limit int) []tokensaver.Event {
	return c.pipeline.RecentEvents(limit)
}

func (c *antigravityController) Models(_ context.Context) (mitm.ModelsSnapshot, error) {
	return c.gateway.ModelsSnapshot(), nil
}

func (c *antigravityController) UpsertModel(_ context.Context, model mitm.CustomModel) (mitm.ModelsSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gateway.UpsertCustomModel(model)
}

func (c *antigravityController) DeleteModel(_ context.Context, id string) (mitm.ModelsSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gateway.DeleteCustomModel(id)
}

func (c *antigravityController) StartIfEnabled(ctx context.Context) error {
	warmAutoStartCache(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.mitmCfg.Enabled {
		return nil
	}
	return c.gateway.Start(ctx)
}

func (c *antigravityController) Stop(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gateway.Stop(ctx)
}

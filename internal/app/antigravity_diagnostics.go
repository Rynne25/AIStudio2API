package app

import (
	"context"
	"fmt"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
	"github.com/Mag1cFall/AIStudio2API/internal/tokensaver"
)

// EnabledForPublicAPI reports whether TokenSaver is enabled for public HTTP API traffic.
func (c *antigravityController) EnabledForPublicAPI() bool {
	return c != nil && c.tokenSaverPublic.Load()
}

// ApplyPublicJSON runs TokenSaver on a public API JSON body for the specified format.
func (c *antigravityController) ApplyPublicJSON(body []byte, format, model, bypassHeader, userAgent string) ([]byte, bool) {
	if c == nil || c.pipeline == nil {
		return body, false
	}
	out, ev, err := c.pipeline.ApplyJSON(body, tokensaver.ApplyOptions{
		Provider:     "public-api",
		Model:        model,
		Format:       format,
		UserAgent:    userAgent,
		BypassHeader: bypassHeader,
	})
	if err != nil {
		return body, false
	}
	return out, ev.BytesSaved > 0
}

// RunMITMDoctor executes the 5-step MITM gateway health checks on demand.
func (c *antigravityController) RunMITMDoctor(ctx context.Context) (mitm.DoctorReport, error) {
	if c.gateway == nil {
		return mitm.DoctorReport{}, fmt.Errorf("MITM gateway is not initialized")
	}
	return c.gateway.RunDoctor(ctx), nil
}

// TokenSaverPresets returns the built-in TokenSaver preset profiles.
func (c *antigravityController) TokenSaverPresets() []tokensaver.PresetInfo {
	return tokensaver.Presets()
}

// SimulateTokenSaver performs a dry-run TokenSaver compression without mutating live stats or logs.
func (c *antigravityController) SimulateTokenSaver(req api.TokenSaverSimulateRequest) (tokensaver.SimulateResult, error) {
	if len(req.Body) == 0 {
		return tokensaver.SimulateResult{}, fmt.Errorf("body is required")
	}
	cfg := c.pipeline.GetConfig()
	if req.Config != nil {
		cfg = *req.Config
	}
	cfg.Enabled = true
	return tokensaver.Simulate(req.Body, cfg, tokensaver.ApplyOptions{
		Provider: "simulator",
		Model:    req.Model,
		Format:   req.Format,
	})
}

// UpdateTokenSaverPublicAPI toggles and persists public API TokenSaver compression.
func (c *antigravityController) UpdateTokenSaverPublicAPI(_ context.Context, enabled bool) (bool, error) {
	if c.configPath != "" {
		if c.manager != nil {
			c.manager.configMu.Lock()
			defer c.manager.configMu.Unlock()
		}
		saved, err := config.Load(c.configPath)
		if err != nil {
			return c.tokenSaverPublic.Load(), err
		}
		saved.TokenSaverPublicAPI = enabled
		if err := saved.Save(c.configPath); err != nil {
			return c.tokenSaverPublic.Load(), err
		}
	}
	c.tokenSaverPublic.Store(enabled)
	return enabled, nil
}

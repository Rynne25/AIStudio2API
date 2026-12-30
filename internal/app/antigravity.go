package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
	mu                sync.Mutex
	configPath        string
	tokenSaverPath    string
	mitmCfg           api.AntigravityMITMConfig
	gateway           *mitm.Gateway
	pipeline          *tokensaver.Pipeline
	tokenSaverPublic  atomic.Bool
	internalHandler   atomic.Pointer[http.Handler]
	manager           *runtimeManager
	lastQuotaWarnUnix atomic.Int64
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
		Enabled:            cfg.AntigravityMITMEnabled,
		ListenAddr:         cfg.AntigravityMITMListen,
		Dir:                cfg.AntigravityMITMDir,
		HostsAutoManage:    cfg.AntigravityMITMHostsAuto,
		FailsafeEnabled:    cfg.AntigravityMITMFailsafe,
		FailsafeOn429:      cfg.AntigravityMITMFailsafe429,
		BypassMode:         cfg.AntigravityMITMBypass,
		HideNativeModels:   cfg.AntigravityMITMHideNative,
		InsecureUpstream:   cfg.AntigravityMITMInsecureUpstream,
		OverrideIDEVersion: cfg.AntigravityMITMOverrideIDEVersion,
		HoldOnRestartMs:    cfg.AntigravityMITMHoldMs,
	}
	ctrl := &antigravityController{
		configPath:     configPath,
		tokenSaverPath: tsPath,
		mitmCfg:        mitmCfg,
		pipeline:       pipeline,
		manager:        manager,
	}
	ctrl.tokenSaverPublic.Store(cfg.TokenSaverPublicAPI)
	if _, err := mitm.EnsureDefaultCustomModels(mitmCfg.Dir); err != nil {
		return nil, err
	}
	gw, err := mitm.NewGateway(toMITMConfig(mitmCfg), ctrl.handleGemini, tokenSaverAdapter{pipeline: pipeline})
	if err != nil {
		return nil, err
	}
	gw.SetQuotaProvider(ctrl.modelQuotas)
	ctrl.gateway = gw
	return ctrl, nil
}

// modelQuotas computes live per-model remainingFraction from enabled accounts, active cooldowns,
// and the daily Pacific quota reset boundary (America/Los_Angeles 00:00).
func (c *antigravityController) modelQuotas() map[string]mitm.ModelQuota {
	if c.manager == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	accounts, err := c.manager.Accounts(ctx)
	if err != nil || len(accounts) == 0 {
		return nil
	}
	cooldowns, err := c.manager.Cooldowns(ctx)
	if err != nil {
		c.warnQuotaCooldownsFailure(err)
		return nil
	}
	now := time.Now()
	resetTime := nextPacificQuotaReset(now).Format(time.RFC3339)

	cooledByModel := make(map[string]map[string]time.Time)
	cooledAll := make(map[string]time.Time)
	for _, cd := range cooldowns {
		if !cd.Until.After(now) {
			continue
		}
		if cd.Scope == "*" {
			if cur := cooledAll[cd.AccountID]; cd.Until.After(cur) {
				cooledAll[cd.AccountID] = cd.Until
			}
			continue
		}
		modelID := cd.ModelID
		if modelID == "" {
			continue
		}
		m := cooledByModel[modelID]
		if m == nil {
			m = make(map[string]time.Time)
			cooledByModel[modelID] = m
		}
		if cur := m[cd.AccountID]; cd.Until.After(cur) {
			m[cd.AccountID] = cd.Until
		}
	}

	totals := make(map[string]int)
	ready := make(map[string]int)
	earliestReset := make(map[string]time.Time)
	for _, acct := range accounts {
		if !acct.Enabled {
			continue
		}
		models := acct.CallableModels
		if len(models) == 0 {
			models = acct.Models
		}
		for _, modelID := range models {
			totals[modelID]++
			coolUntil := cooledAll[acct.ID]
			if until := cooledByModel[modelID][acct.ID]; until.After(coolUntil) {
				coolUntil = until
			}
			if acct.State == "ready" || acct.State == "busy" {
				if !coolUntil.After(now) {
					ready[modelID]++
					continue
				}
			}
			if coolUntil.After(now) {
				if cur, ok := earliestReset[modelID]; !ok || coolUntil.Before(cur) {
					earliestReset[modelID] = coolUntil
				}
			}
		}
	}
	if len(totals) == 0 {
		return nil
	}
	out := make(map[string]mitm.ModelQuota, len(totals))
	for modelID, total := range totals {
		if total <= 0 {
			continue
		}
		rem := float64(ready[modelID]) / float64(total)
		rt := resetTime
		if rem == 0 {
			if er, ok := earliestReset[modelID]; ok && er.After(now) {
				rt = er.UTC().Format(time.RFC3339)
			}
		}
		out[modelID] = mitm.ModelQuota{
			RemainingFraction: rem,
			ResetTime:         rt,
		}
	}
	return out
}

const quotaCooldownWarnInterval = time.Minute

func (c *antigravityController) warnQuotaCooldownsFailure(err error) {
	nowUnix := time.Now().Unix()
	last := c.lastQuotaWarnUnix.Load()
	if last > 0 && nowUnix-last < int64(quotaCooldownWarnInterval/time.Second) {
		return
	}
	if !c.lastQuotaWarnUnix.CompareAndSwap(last, nowUnix) {
		return
	}
	slog.Warn("antigravity modelQuotas failed to read cooldowns", "error", err)
}

func nextPacificQuotaReset(now time.Time) time.Time {
	loc, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		loc = time.FixedZone("PST", -8*3600)
	}
	local := now.In(loc)
	return time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc).UTC()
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
		Enabled:            cfg.Enabled,
		ListenAddr:         cfg.ListenAddr,
		Dir:                cfg.Dir,
		HostsAutoManage:    cfg.HostsAutoManage,
		FailsafeEnabled:    cfg.FailsafeEnabled,
		FailsafeOn429:      cfg.FailsafeOn429,
		BypassMode:         cfg.BypassMode,
		HideNativeModels:   cfg.HideNativeModels,
		InsecureUpstream:   cfg.InsecureUpstream,
		OverrideIDEVersion: cfg.OverrideIDEVersion,
		HoldOnRestartMs:    cfg.HoldOnRestartMs,
	}.WithDefaults()
}

func (c *antigravityController) statusLocked() api.AntigravityStatus {
	events := c.pipeline.RecentEvents(50)
	if events == nil {
		events = []tokensaver.Event{}
	}
	return api.AntigravityStatus{
		MITM:                c.mitmCfg,
		Gateway:             c.gateway.Status(),
		TokenSaver:          c.pipeline.GetConfig(),
		TokenSaverPublicAPI: c.tokenSaverPublic.Load(),
		Stats:               c.pipeline.SnapshotStats(),
		Events:              events,
		AuthBypass:          mitm.CheckAuthBypass(""),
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
	prev := c.mitmCfg
	wasEnabled := prev.Enabled
	wasRunning := c.gateway.Status().Running
	needsRestart := next.Enabled && wasRunning && (prev.ListenAddr != next.ListenAddr || prev.Dir != next.Dir)
	rollback := func() {
		_ = c.gateway.UpdateConfig(toMITMConfig(prev))
		_ = c.persistMITMConfig(prev)
		c.mitmCfg = prev
		if wasRunning && !c.gateway.Status().Running {
			_ = c.gateway.Start(ctx)
		}
	}
	if err := c.gateway.UpdateConfig(toMITMConfig(next)); err != nil {
		rollback()
		return api.AntigravityStatus{}, err
	}
	if needsRestart {
		if err := c.gateway.Stop(ctx); err != nil {
			rollback()
			return api.AntigravityStatus{}, err
		}
		if err := c.gateway.Start(ctx); err != nil {
			rollback()
			return api.AntigravityStatus{}, err
		}
	} else if next.Enabled && !wasEnabled {
		if err := c.gateway.Start(ctx); err != nil {
			rollback()
			return api.AntigravityStatus{}, err
		}
	} else if !next.Enabled && wasEnabled {
		if err := c.gateway.Stop(ctx); err != nil {
			rollback()
			return api.AntigravityStatus{}, err
		}
	}
	c.mitmCfg = next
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
	saved.AntigravityMITMOverrideIDEVersion = next.OverrideIDEVersion
	saved.AntigravityMITMHoldMs = next.HoldOnRestartMs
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

func (c *antigravityController) ClearMITMError(_ context.Context) (api.AntigravityStatus, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gateway.ClearLastError()
	return c.statusLocked(), nil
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

func (c *antigravityController) PoolStatus(_ context.Context) (mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolStatus{Accounts: []mitm.PoolAccountView{}}, nil
	}
	return pool.Status(), nil
}

func (c *antigravityController) UpdatePoolConfig(_ context.Context, cfg mitm.PoolConfig) (mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	return pool.UpdateConfig(cfg)
}

func (c *antigravityController) AddPoolAccountsJSON(_ context.Context, raw []byte) (mitm.PoolImportResult, mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolImportResult{}, mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	res, err := pool.ImportAccountsJSON(raw)
	return res, pool.Status(), err
}

func (c *antigravityController) ImportPoolSQLite(_ context.Context, dbPath string) (mitm.PoolImportResult, mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolImportResult{}, mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	res, err := pool.ImportAccountsFromSQLite(dbPath)
	return res, pool.Status(), err
}

func (c *antigravityController) RemovePoolAccount(_ context.Context, id string) (mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	removed, err := pool.RemoveAccount(id)
	if err != nil {
		return pool.Status(), err
	}
	if !removed {
		return pool.Status(), fmt.Errorf("account %q not found", id)
	}
	return pool.Status(), nil
}

func (c *antigravityController) StartPoolOAuth(ctx context.Context) (mitm.OAuthStartResult, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.OAuthStartResult{}, fmt.Errorf("mitm pool is not initialized")
	}
	return pool.StartOAuthLogin(ctx)
}

func (c *antigravityController) CancelPoolOAuth(_ context.Context) mitm.PoolStatus {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolStatus{Accounts: []mitm.PoolAccountView{}}
	}
	pool.CancelOAuthLogin()
	return pool.Status()
}

func (c *antigravityController) ResetPoolAccount(_ context.Context, id string) (mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	pool.ResetAccount(id)
	return pool.Status(), nil
}

func (c *antigravityController) SetPoolAccountDisabled(_ context.Context, id string, disabled bool) (mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	if !pool.SetAccountDisabled(id, disabled) {
		return pool.Status(), fmt.Errorf("account %q not found", id)
	}
	return pool.Status(), nil
}

func (c *antigravityController) CheckPoolAccounts(ctx context.Context, id string) (mitm.PoolCheckResult, mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolCheckResult{}, mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	res, err := pool.CheckAccounts(ctx, id)
	return res, pool.Status(), err
}

func (c *antigravityController) SetPoolAccountPriority(_ context.Context, id string, priority int) (mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	if !pool.SetAccountPriority(id, priority) {
		return pool.Status(), fmt.Errorf("account %q not found", id)
	}
	return pool.Status(), nil
}

func (c *antigravityController) WarmupPoolAccounts(ctx context.Context, id, model string) (mitm.PoolWarmupResult, mitm.PoolStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolWarmupResult{}, mitm.PoolStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	res, err := pool.WarmupAccounts(ctx, id, model)
	return res, pool.Status(), err
}

func (c *antigravityController) ExportPoolAccounts(_ context.Context) ([]mitm.PoolExportAccount, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return nil, fmt.Errorf("mitm pool is not initialized")
	}
	return pool.ExportAccounts(), nil
}

func (c *antigravityController) PoolAutoPingStatus(_ context.Context) (mitm.PoolAutoPingView, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolAutoPingView{}, fmt.Errorf("mitm pool is not initialized")
	}
	return pool.AutoPingStatus(), nil
}

func (c *antigravityController) UpdatePoolAutoPing(_ context.Context, cfg mitm.PoolAutoPingConfig) (mitm.PoolAutoPingView, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.PoolAutoPingView{}, fmt.Errorf("mitm pool is not initialized")
	}
	return pool.UpdateAutoPingConfig(cfg)
}

func (c *antigravityController) PoolActiveClients(_ context.Context) (mitm.ActiveClientsStatus, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.ActiveClientsStatus{}, fmt.Errorf("mitm pool is not initialized")
	}
	return pool.DetectActiveClients(), nil
}

func (c *antigravityController) SwitchPoolLocalAccount(ctx context.Context, id, target string) (mitm.SwitchAccountResult, error) {
	pool := c.gateway.Pool()
	if pool == nil {
		return mitm.SwitchAccountResult{}, fmt.Errorf("mitm pool is not initialized")
	}
	return pool.SwitchLocalAccount(ctx, id, target)
}

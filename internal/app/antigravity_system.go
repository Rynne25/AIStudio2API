package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

const (
	defaultSwitcherAdminURL = "http://127.0.0.1:2049"
	defaultStartupTaskName  = "AIStudio2API"
	autoStartCacheTTL       = 30 * time.Second
)

type autoStartCacheEntry struct {
	mu        sync.Mutex
	taskName  string
	status    api.AntigravityAutoStartStatus
	expiresAt time.Time
	valid     bool
}

var autoStartCache autoStartCacheEntry

func getCachedAutoStartStatus(ctx context.Context, taskName string) api.AntigravityAutoStartStatus {
	now := time.Now()
	autoStartCache.mu.Lock()
	if autoStartCache.valid && autoStartCache.taskName == taskName && now.Before(autoStartCache.expiresAt) {
		cached := autoStartCache.status
		autoStartCache.mu.Unlock()
		return cached
	}
	autoStartCache.mu.Unlock()

	status := queryAutoStartStatus(ctx, taskName)
	autoStartCache.mu.Lock()
	autoStartCache.taskName = taskName
	autoStartCache.status = status
	autoStartCache.expiresAt = time.Now().Add(autoStartCacheTTL)
	autoStartCache.valid = true
	autoStartCache.mu.Unlock()
	return status
}

func invalidateAutoStartCache() {
	autoStartCache.mu.Lock()
	autoStartCache.valid = false
	autoStartCache.expiresAt = time.Time{}
	autoStartCache.status = api.AntigravityAutoStartStatus{}
	autoStartCache.mu.Unlock()
}

type systemPrefs struct {
	AutoUpdateEnabled *bool `json:"autoUpdateEnabled,omitempty"`
}

func systemPrefsPath(mitmDir string) string {
	dir := strings.TrimSpace(mitmDir)
	if dir == "" {
		dir = "runtime/mitm"
	}
	return filepath.Join(dir, "system-prefs.json")
}

func loadSystemPrefs(path string) systemPrefs {
	raw, err := os.ReadFile(path)
	if err != nil {
		return systemPrefs{}
	}
	var prefs systemPrefs
	if json.Unmarshal(raw, &prefs) != nil {
		return systemPrefs{}
	}
	return prefs
}

func saveSystemPrefs(path string, prefs systemPrefs) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(prefs, "", "  ")
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, ".system-prefs-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(0o600); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func switcherAdminURL() string {
	if raw := strings.TrimSpace(os.Getenv("AISTUDIO_SWITCH_ADMIN_URL")); raw != "" {
		return strings.TrimRight(raw, "/")
	}
	return defaultSwitcherAdminURL
}

type switcherStatusResponse struct {
	ActiveSlot string `json:"activeSlot"`
	AutoDeploy *struct {
		Enabled      *bool  `json:"enabled"`
		WatchBinary  string `json:"watchBinary"`
		Deploying    bool   `json:"deploying"`
		LastError    string `json:"lastError"`
		LastDeployAt string `json:"lastDeployAt"`
	} `json:"autoDeploy"`
}

func (c *antigravityController) systemStatus(ctx context.Context) api.AntigravitySystemStatus {
	return api.AntigravitySystemStatus{
		AutoUpdate: c.autoUpdateStatus(ctx),
		AutoStart:  getCachedAutoStartStatus(ctx, defaultStartupTaskName),
	}
}

func (c *antigravityController) autoUpdateStatus(ctx context.Context) api.AntigravityAutoUpdateStatus {
	c.mu.Lock()
	mitmDir := c.mitmCfg.Dir
	c.mu.Unlock()
	prefs := loadSystemPrefs(systemPrefsPath(mitmDir))
	enabledPref := true
	if prefs.AutoUpdateEnabled != nil {
		enabledPref = *prefs.AutoUpdateEnabled
	}

	reqCtx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, switcherAdminURL()+"/status", nil)
	if err != nil {
		return api.AntigravityAutoUpdateStatus{Supported: false, Enabled: enabledPref}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return api.AntigravityAutoUpdateStatus{Supported: false, Enabled: enabledPref}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return api.AntigravityAutoUpdateStatus{Supported: false, Enabled: enabledPref}
	}
	var snap switcherStatusResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&snap); err != nil {
		return api.AntigravityAutoUpdateStatus{Supported: false, Enabled: enabledPref, LastError: err.Error()}
	}
	out := api.AntigravityAutoUpdateStatus{
		Supported:  true,
		Enabled:    enabledPref,
		ActiveSlot: snap.ActiveSlot,
	}
	if snap.AutoDeploy != nil {
		out.Deploying = snap.AutoDeploy.Deploying
		out.WatchBinary = snap.AutoDeploy.WatchBinary
		out.LastDeployAt = snap.AutoDeploy.LastDeployAt
		out.LastError = snap.AutoDeploy.LastError
		if snap.AutoDeploy.Enabled != nil {
			out.Enabled = *snap.AutoDeploy.Enabled
		}
	}
	return out
}

func (c *antigravityController) SetAutoUpdate(ctx context.Context, enabled bool) (api.AntigravityAutoUpdateStatus, error) {
	c.mu.Lock()
	prefsPath := systemPrefsPath(c.mitmCfg.Dir)
	c.mu.Unlock()
	prefs := loadSystemPrefs(prefsPath)
	prefs.AutoUpdateEnabled = &enabled
	if err := saveSystemPrefs(prefsPath, prefs); err != nil {
		return api.AntigravityAutoUpdateStatus{}, fmt.Errorf("save auto-update preference: %w", err)
	}

	payload, _ := json.Marshal(map[string]bool{"enabled": enabled})
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, switcherAdminURL()+"/auto-update", bytes.NewReader(payload))
	var switcherErr string
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		resp, doErr := http.DefaultClient.Do(req)
		if doErr == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
				switcherErr = fmt.Sprintf("switcher rejected auto-update (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
			}
		}
	}
	status := c.autoUpdateStatus(ctx)
	if switcherErr != "" {
		status.LastError = switcherErr
	} else if !status.Supported {
		status.Enabled = enabled
	}
	return status, nil
}

func (c *antigravityController) TriggerDeploy(ctx context.Context) (api.AntigravityAutoUpdateStatus, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, switcherAdminURL()+"/deploy", nil)
	if err != nil {
		return api.AntigravityAutoUpdateStatus{}, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return api.AntigravityAutoUpdateStatus{}, fmt.Errorf("cannot reach switcher at %s: %w", switcherAdminURL(), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return api.AntigravityAutoUpdateStatus{}, fmt.Errorf("deploy failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return c.autoUpdateStatus(ctx), nil
}

func (c *antigravityController) SetAutoStart(ctx context.Context, enabled bool) (api.AntigravityAutoStartStatus, error) {
	invalidateAutoStartCache()
	status, err := setAutoStartStatus(ctx, defaultStartupTaskName, enabled)
	invalidateAutoStartCache()
	return status, err
}

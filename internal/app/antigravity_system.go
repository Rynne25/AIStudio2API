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
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
)

const (
	defaultSwitcherAdminURL = "http://127.0.0.1:2049"
	defaultStartupTaskName  = "AIStudio2API"
	autoStartCacheTTL       = 30 * time.Second
	autoStartWarmTimeout    = 5 * time.Second
	autoStartRefreshTimeout = 10 * time.Second
)

type autoStartInFlight struct {
	taskName string
	done     chan struct{}
	status   api.AntigravityAutoStartStatus
}

type autoStartCacheEntry struct {
	mu         sync.Mutex
	taskName   string
	status     api.AntigravityAutoStartStatus
	expiresAt  time.Time
	valid      bool
	generation uint64
	inFlight   *autoStartInFlight
}

var (
	autoStartCache         autoStartCacheEntry
	queryAutoStartStatusFn = queryAutoStartStatus
	switcherHTTPClient     = &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        4,
			MaxIdleConnsPerHost: 4,
			IdleConnTimeout:     60 * time.Second,
		},
	}
	systemPrefsCache struct {
		mu    sync.Mutex
		path  string
		mtime time.Time
		size  int64
		valid bool
		prefs systemPrefs
	}
)

func startAutoStartRefreshLocked(parentCtx context.Context, taskName string, timeout time.Duration) *autoStartInFlight {
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	queryFn := queryAutoStartStatusFn
	startGen := autoStartCache.generation
	flight := &autoStartInFlight{
		taskName: taskName,
		done:     make(chan struct{}),
	}
	autoStartCache.inFlight = flight

	go func() {
		runCtx, cancel := context.WithTimeout(parentCtx, timeout)
		defer cancel()

		status := queryFn(runCtx, taskName)
		flight.status = status

		autoStartCache.mu.Lock()
		if autoStartCache.inFlight == flight {
			autoStartCache.inFlight = nil
		}
		if autoStartCache.generation == startGen && runCtx.Err() == nil {
			autoStartCache.taskName = taskName
			autoStartCache.status = status
			autoStartCache.expiresAt = time.Now().Add(autoStartCacheTTL)
			autoStartCache.valid = true
		}
		autoStartCache.mu.Unlock()

		close(flight.done)
	}()

	return flight
}

func warmAutoStartCache(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}
	autoStartCache.mu.Lock()
	defer autoStartCache.mu.Unlock()
	if autoStartCache.valid && autoStartCache.taskName == defaultStartupTaskName && time.Now().Before(autoStartCache.expiresAt) {
		return
	}
	if autoStartCache.inFlight != nil && autoStartCache.inFlight.taskName == defaultStartupTaskName {
		return
	}
	startAutoStartRefreshLocked(ctx, defaultStartupTaskName, autoStartWarmTimeout)
}

func getCachedAutoStartStatus(ctx context.Context, taskName string) api.AntigravityAutoStartStatus {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	autoStartCache.mu.Lock()
	if autoStartCache.valid && autoStartCache.taskName == taskName {
		cached := autoStartCache.status
		if now.Before(autoStartCache.expiresAt) {
			autoStartCache.mu.Unlock()
			return cached
		}
		if autoStartCache.inFlight == nil || autoStartCache.inFlight.taskName != taskName {
			startAutoStartRefreshLocked(context.Background(), taskName, autoStartRefreshTimeout)
		}
		autoStartCache.mu.Unlock()
		return cached
	}

	flight := autoStartCache.inFlight
	if flight == nil || flight.taskName != taskName {
		flight = startAutoStartRefreshLocked(context.Background(), taskName, autoStartRefreshTimeout)
	}
	autoStartCache.mu.Unlock()

	select {
	case <-flight.done:
		return flight.status
	case <-ctx.Done():
		return api.AntigravityAutoStartStatus{
			Supported: runtime.GOOS == "windows",
			TaskName:  taskName,
			Error:     ctx.Err().Error(),
		}
	}
}

func invalidateAutoStartCache() {
	autoStartCache.mu.Lock()
	autoStartCache.generation++
	autoStartCache.valid = false
	autoStartCache.expiresAt = time.Time{}
	autoStartCache.status = api.AntigravityAutoStartStatus{}
	autoStartCache.inFlight = nil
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
	info, statErr := os.Stat(path)
	if statErr != nil {
		return systemPrefs{}
	}
	systemPrefsCache.mu.Lock()
	if systemPrefsCache.valid &&
		systemPrefsCache.path == path &&
		systemPrefsCache.size == info.Size() &&
		systemPrefsCache.mtime.Equal(info.ModTime()) {
		cached := systemPrefsCache.prefs
		systemPrefsCache.mu.Unlock()
		return cached
	}
	systemPrefsCache.mu.Unlock()

	raw, err := os.ReadFile(path)
	if err != nil {
		return systemPrefs{}
	}
	var prefs systemPrefs
	if json.Unmarshal(raw, &prefs) != nil {
		return systemPrefs{}
	}
	systemPrefsCache.mu.Lock()
	systemPrefsCache.path = path
	systemPrefsCache.mtime = info.ModTime()
	systemPrefsCache.size = info.Size()
	systemPrefsCache.prefs = prefs
	systemPrefsCache.valid = true
	systemPrefsCache.mu.Unlock()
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
	systemPrefsCache.mu.Lock()
	systemPrefsCache.valid = false
	systemPrefsCache.mu.Unlock()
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
	resp, err := switcherHTTPClient.Do(req)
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
	reqCtx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, switcherAdminURL()+"/deploy", bytes.NewReader([]byte("{}")))
	if err != nil {
		return api.AntigravityAutoUpdateStatus{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := switcherHTTPClient.Do(req)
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

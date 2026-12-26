package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/api"
	"github.com/Mag1cFall/AIStudio2API/internal/config"
	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
)

func TestAntigravityUpdateMITMHideNativePersistsAndUpdatesLiveResolver(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	mitmDir := filepath.Join(dir, "mitm")

	cfg := config.Default()
	cfg.AntigravityMITMListen = "127.0.0.1:443"
	cfg.AntigravityMITMDir = mitmDir
	cfg.AntigravityMITMHideNative = false
	if err := cfg.Save(envPath); err != nil {
		t.Fatal(err)
	}

	ctrl, err := newAntigravityController(envPath, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ctrl.Stop(context.Background()) })

	// Inject one enabled custom model directly so MutateCatalog tests hideNative live.
	if err := os.MkdirAll(mitmDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rawCustom, err := json.Marshal(mitm.CustomModelsStore{
		"antigravity": {
			{
				ID:          "custom-live",
				DisplayName: "Custom Live",
				TargetModel: "gemini-2.5-flash",
				Enabled:     true,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mitmDir, "customModels.json"), rawCustom, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ctrl.gateway.ReloadMappings(); err != nil {
		t.Fatal(err)
	}

	// Toggle hideNativeModels=true without starting the listener (Enabled stays false).
	next := api.AntigravityMITMConfig{
		Enabled:          false,
		ListenAddr:       "127.0.0.1:443",
		Dir:              mitmDir,
		HideNativeModels: true,
	}
	st, err := ctrl.UpdateMITMConfig(context.Background(), next)
	if err != nil {
		t.Fatalf("UpdateMITMConfig(true): %v", err)
	}
	if !st.MITM.HideNativeModels {
		t.Fatalf("expected status mitm hideNativeModels=true")
	}
	reloaded, err := config.Load(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.AntigravityMITMHideNative {
		t.Fatalf("expected ANTIGRAVITY_MITM_HIDE_NATIVE=true persisted in .env")
	}

	// Toggle back to false and verify persistence.
	next.HideNativeModels = false
	st, err = ctrl.UpdateMITMConfig(context.Background(), next)
	if err != nil {
		t.Fatalf("UpdateMITMConfig(false): %v", err)
	}
	if st.MITM.HideNativeModels {
		t.Fatalf("expected status mitm hideNativeModels=false")
	}
	reloaded, err = config.Load(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.AntigravityMITMHideNative {
		t.Fatalf("expected ANTIGRAVITY_MITM_HIDE_NATIVE=false persisted in .env")
	}
}

func TestAntigravitySystemAutoUpdateToggleWithSwitcher(t *testing.T) {
	var enabled atomic.Bool
	enabled.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/status":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"activeSlot": "b",
				"autoDeploy": map[string]any{
					"enabled":     enabled.Load(),
					"watchBinary": "D:/test/app.exe",
					"deploying":   false,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/auto-update":
			var req struct {
				Enabled bool `json:"enabled"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			enabled.Store(req.Enabled)
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"enabled": req.Enabled})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv("AISTUDIO_SWITCH_ADMIN_URL", srv.URL)
	dir := t.TempDir()
	cfg := config.Default()
	cfg.AntigravityMITMDir = filepath.Join(dir, "mitm")
	ctrl, err := newAntigravityController(filepath.Join(dir, ".env"), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := ctrl.SetAutoUpdate(context.Background(), false)
	if err != nil {
		t.Fatalf("SetAutoUpdate(false): %v", err)
	}
	if !res.Supported || res.Enabled || enabled.Load() {
		t.Fatalf("expected supported=true enabled=false, got %+v (server=%v)", res, enabled.Load())
	}

	res, err = ctrl.SetAutoUpdate(context.Background(), true)
	if err != nil {
		t.Fatalf("SetAutoUpdate(true): %v", err)
	}
	if !res.Supported || !res.Enabled || !enabled.Load() {
		t.Fatalf("expected supported=true enabled=true, got %+v (server=%v)", res, enabled.Load())
	}
}

func TestAntigravityAutoStartCacheTTLAndInvalidation(t *testing.T) {
	invalidateAutoStartCache()
	t.Cleanup(invalidateAutoStartCache)

	autoStartCache.mu.Lock()
	autoStartCache.taskName = "test-task"
	autoStartCache.status = api.AntigravityAutoStartStatus{
		Supported: true,
		Enabled:   true,
		Elevated:  true,
		TaskName:  "test-task",
	}
	autoStartCache.expiresAt = time.Now().Add(autoStartCacheTTL)
	autoStartCache.valid = true
	autoStartCache.mu.Unlock()

	got := getCachedAutoStartStatus(context.Background(), "test-task")
	if !got.Enabled || !got.Elevated || got.TaskName != "test-task" {
		t.Fatalf("expected cached autostart status, got %+v", got)
	}

	invalidateAutoStartCache()
	autoStartCache.mu.Lock()
	stillValid := autoStartCache.valid
	autoStartCache.mu.Unlock()
	if stillValid {
		t.Fatalf("expected invalidateAutoStartCache to clear valid flag")
	}
}

func withMockAutoStartQuery(t *testing.T, fn func(context.Context, string) api.AntigravityAutoStartStatus) {
	t.Helper()
	autoStartCache.mu.Lock()
	prev := queryAutoStartStatusFn
	queryAutoStartStatusFn = fn
	autoStartCache.mu.Unlock()
	invalidateAutoStartCache()

	t.Cleanup(func() {
		autoStartCache.mu.Lock()
		flight := autoStartCache.inFlight
		autoStartCache.mu.Unlock()
		if flight != nil {
			select {
			case <-flight.done:
			case <-time.After(2 * time.Second):
			}
		}
		autoStartCache.mu.Lock()
		queryAutoStartStatusFn = prev
		autoStartCache.mu.Unlock()
		invalidateAutoStartCache()
	})
}

func TestAntigravityAutoStartCacheWarmupAndHit(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	withMockAutoStartQuery(t, func(ctx context.Context, taskName string) api.AntigravityAutoStartStatus {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return api.AntigravityAutoStartStatus{
			Supported: true,
			Enabled:   true,
			Elevated:  true,
			TaskName:  taskName,
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	warmAutoStartCache(ctx)
	// Second warm call while in-flight must not spawn a duplicate query.
	warmAutoStartCache(ctx)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for warmup query to start")
	}
	close(release)

	// Wait for the in-flight warmup to complete by reading from cache.
	got := getCachedAutoStartStatus(context.Background(), defaultStartupTaskName)
	if !got.Enabled || !got.Elevated || got.TaskName != defaultStartupTaskName {
		t.Fatalf("unexpected warmed status: %+v", got)
	}

	// Subsequent read must hit cache without calling query again.
	got2 := getCachedAutoStartStatus(context.Background(), defaultStartupTaskName)
	if got2 != got {
		t.Fatalf("expected identical cached status, got %+v vs %+v", got2, got)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("expected exactly 1 query call, got %d", n)
	}
}

func TestAntigravityAutoStartCacheSingleFlightConcurrentMiss(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	withMockAutoStartQuery(t, func(ctx context.Context, taskName string) api.AntigravityAutoStartStatus {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return api.AntigravityAutoStartStatus{
			Supported: true,
			Enabled:   true,
			TaskName:  taskName,
		}
	})

	const workers = 8
	results := make([]api.AntigravityAutoStartStatus, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = getCachedAutoStartStatus(context.Background(), "concurrent-task")
		}(i)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for single-flight query to start")
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if n := calls.Load(); n != 1 {
		t.Fatalf("expected 1 single-flight query across %d callers, got %d", workers, n)
	}
	for i, res := range results {
		if !res.Enabled || res.TaskName != "concurrent-task" {
			t.Fatalf("caller %d got unexpected status: %+v", i, res)
		}
	}
}

func TestAntigravityAutoStartCacheStaleWhileRevalidate(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	withMockAutoStartQuery(t, func(ctx context.Context, taskName string) api.AntigravityAutoStartStatus {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return api.AntigravityAutoStartStatus{
			Supported: true,
			Enabled:   true,
			Elevated:  true,
			TaskName:  taskName,
		}
	})

	// Seed an expired cache entry.
	autoStartCache.mu.Lock()
	autoStartCache.taskName = "swr-task"
	autoStartCache.status = api.AntigravityAutoStartStatus{
		Supported: true,
		Enabled:   false,
		Elevated:  false,
		TaskName:  "swr-task",
	}
	autoStartCache.expiresAt = time.Now().Add(-time.Second)
	autoStartCache.valid = true
	autoStartCache.mu.Unlock()

	// First expired call returns stale immediately and kicks off a single background refresh.
	stale1 := getCachedAutoStartStatus(context.Background(), "swr-task")
	if stale1.Enabled {
		t.Fatalf("expected stale status (Enabled=false), got %+v", stale1)
	}

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for background SWR refresh")
	}

	// Second call while refresh is in-flight also returns stale immediately without spawning a 2nd query.
	stale2 := getCachedAutoStartStatus(context.Background(), "swr-task")
	if stale2.Enabled {
		t.Fatalf("expected stale status while refreshing, got %+v", stale2)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("expected 1 SWR background query, got %d", n)
	}

	autoStartCache.mu.Lock()
	flight := autoStartCache.inFlight
	autoStartCache.mu.Unlock()
	if flight == nil {
		t.Fatal("expected inFlight refresh to be active")
	}

	close(release)
	select {
	case <-flight.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SWR refresh completion")
	}

	// Cache is now fresh with updated value.
	fresh := getCachedAutoStartStatus(context.Background(), "swr-task")
	if !fresh.Enabled || !fresh.Elevated {
		t.Fatalf("expected refreshed status (Enabled=true, Elevated=true), got %+v", fresh)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("expected no additional query after SWR refresh, got %d", n)
	}
}

func TestAntigravityAutoStartCacheInvalidationDropsInFlight(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})

	withMockAutoStartQuery(t, func(ctx context.Context, taskName string) api.AntigravityAutoStartStatus {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return api.AntigravityAutoStartStatus{
			Supported: true,
			Enabled:   true,
			TaskName:  taskName,
		}
	})

	warmAutoStartCache(context.Background())
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for warmup query")
	}

	autoStartCache.mu.Lock()
	flight := autoStartCache.inFlight
	autoStartCache.mu.Unlock()

	invalidateAutoStartCache()
	close(release)

	if flight != nil {
		select {
		case <-flight.done:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for invalidated flight to exit")
		}
	}

	autoStartCache.mu.Lock()
	valid := autoStartCache.valid
	autoStartCache.mu.Unlock()
	if valid {
		t.Fatal("expected invalidated in-flight result not to repopulate cache")
	}
}

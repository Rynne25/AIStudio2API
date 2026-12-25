package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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

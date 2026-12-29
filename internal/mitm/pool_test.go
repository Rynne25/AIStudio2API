package mitm

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func createTest9RouterDB(t *testing.T, path string, accounts []struct {
	id, email, name, refresh, access, project string
	priority, active                          int
	tier                                      string
}) {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("open test sqlite: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`CREATE TABLE providerConnections (
		id TEXT PRIMARY KEY,
		provider TEXT,
		authType TEXT,
		name TEXT,
		email TEXT,
		priority INTEGER,
		isActive INTEGER,
		data TEXT,
		createdAt TEXT,
		updatedAt TEXT
	)`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}

	for _, a := range accounts {
		payload := map[string]any{
			"refreshToken": a.refresh,
			"accessToken":  a.access,
			"projectId":    a.project,
			"expiresAt":    time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339),
			"providerSpecificData": map[string]any{
				"tier": a.tier,
			},
		}
		raw, _ := json.Marshal(payload)
		_, err := db.Exec(`INSERT INTO providerConnections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES (?, 'antigravity', 'oauth', ?, ?, ?, ?, ?, ?, ?)`,
			a.id, a.name, a.email, a.priority, a.active, string(raw), "2026-01-01T00:00:00Z", "2026-01-01T00:00:00Z")
		if err != nil {
			t.Fatalf("insert row: %v", err)
		}
	}
	// Non-antigravity row must be ignored.
	_, _ = db.Exec(`INSERT INTO providerConnections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES ('codex-1', 'codex', 'oauth', 'c', 'c@test', 1, 1, '{"refreshToken":"r-codex"}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
}

func TestAntigravityPoolSyncRoundRobinAndCooldowns(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data.sqlite")
	createTest9RouterDB(t, dbPath, []struct {
		id, email, name, refresh, access, project string
		priority, active                          int
		tier                                      string
	}{
		{"a1", "a1@test", "A1", "rt-1", "at-1", "proj-1", 2, 1, "pro"},
		{"a2", "a2@test", "A2", "rt-2", "at-2", "proj-2", 1, 0, "free"},
		{"a3", "a3@test", "A3", "", "at-3", "proj-3", 3, 1, "free"}, // no refreshToken -> skipped
	})

	pool, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("NewAntigravityPool: %v", err)
	}
	_, err = pool.UpdateConfig(PoolConfig{
		Enabled:      true,
		SourceDBPath: dbPath,
		Strategy:     StrategyRoundRobin,
		MaxRetries:   3,
	}, true)
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	st := pool.Status()
	if st.TotalAccounts != 2 {
		t.Fatalf("expected 2 antigravity accounts with refreshToken, got %d", st.TotalAccounts)
	}

	first, err := pool.Acquire(context.Background(), "gemini-test", nil)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	second, err := pool.Acquire(context.Background(), "gemini-test", nil)
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if first.ID == second.ID {
		t.Fatalf("expected round-robin to alternate accounts, both got %s", first.ID)
	}

	// 429 cooldown is per-model.
	pool.ReportFailure(first.ID, "gemini-test", http.StatusTooManyRequests, 5*time.Minute, "rate limit")
	next, err := pool.Acquire(context.Background(), "gemini-test", nil)
	if err != nil || next.ID != second.ID {
		t.Fatalf("expected %s during model cooldown, got %s (err=%v)", second.ID, next.ID, err)
	}
	otherModel, err := pool.Acquire(context.Background(), "claude-other", nil)
	if err != nil {
		t.Fatalf("expected account available for different model, got err=%v", err)
	}
	if otherModel.ID == "" {
		t.Fatal("expected valid account ID for other model")
	}

	if pool.Status().HasOAuthSecret {
		// ok if env var is set
	} else {
		pool.SetOAuthClientSecret("GOCSPX-discovered-memory-only")
	}
	if !pool.Status().HasOAuthSecret {
		t.Fatal("expected HasOAuthSecret true after SetOAuthClientSecret")
	}
	if pool.Config().ClientSecret != "" {
		t.Fatal("expected Config() to redact ClientSecret")
	}
	// Ensure auto-discovered secret is never written plaintext into antigravity-pool-config.json.
	pool.SetOAuthClientSecret("GOCSPX-discovered-memory-only")
	if _, err := pool.UpdateConfig(PoolConfig{
		Enabled:      true,
		SourceDBPath: dbPath,
		Strategy:     StrategyRoundRobin,
		MaxRetries:   3,
	}, false); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	rawCfg, err := os.ReadFile(filepath.Join(dir, poolConfigFileName))
	if err != nil {
		t.Fatalf("read pool config: %v", err)
	}
	if bytes.Contains(rawCfg, []byte("GOCSPX-discovered-memory-only")) {
		t.Fatalf("discovered OAuth secret leaked to disk: %s", string(rawCfg))
	}

	// 403 ToS disables account until reset; generic 403 only cools down the model.
	pool.ReportFailure(first.ID, "gemini-test", http.StatusForbidden, 0, "permission denied for model")
	if pool.Status().DisabledCount != 0 {
		t.Fatalf("expected generic 403 not to permanently disable account, got %d", pool.Status().DisabledCount)
	}
	pool.ReportFailure(first.ID, "claude-other", http.StatusForbidden, 0, "Terms of Service")
	if pool.Status().DisabledCount != 1 {
		t.Fatalf("expected 1 disabled account after ToS 403, got %d", pool.Status().DisabledCount)
	}
	if n := pool.ResetAccount(first.ID); n != 1 {
		t.Fatalf("expected ResetAccount to reset 1 entry, got %d", n)
	}
	if pool.Status().DisabledCount != 0 {
		t.Fatalf("expected 0 disabled after reset, got %d", pool.Status().DisabledCount)
	}
	pool.Close()
}

func TestGatewayPoolRotationRetryProjectRewriteAndRefresh(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "data.sqlite")
	createTest9RouterDB(t, dbPath, []struct {
		id, email, name, refresh, access, project string
		priority, active                          int
		tier                                      string
	}{
		{"a1", "a1@test", "A1", "rt-1", "tok-expired", "proj-1", 1, 1, "pro"},
		{"a2", "a2@test", "A2", "rt-2", "tok-2", "proj-2", 2, 1, "free"},
	})

	var mu sync.Mutex
	var seenAuth []string
	var seenProject []string
	var refreshCalls atomic.Int32

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshCalls.Add(1)
		_ = r.ParseForm()
		tok := "refreshed-" + r.Form.Get("refresh_token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"`+tok+`","expires_in":3600}`)
	}))
	defer oauthSrv.Close()

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		var parsed struct {
			Project string `json:"project"`
		}
		_ = json.Unmarshal(body, &parsed)
		mu.Lock()
		seenAuth = append(seenAuth, auth)
		seenProject = append(seenProject, parsed.Project)
		mu.Unlock()

		if auth == "Bearer tok-expired" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":401}}`)
			return
		}
		if auth == "Bearer refreshed-rt-1" {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"text":"ok"}]}}]}`)
	}))
	defer upstream.Close()

	gw, err := NewGateway(Config{
		Dir:              dir,
		InsecureUpstream: true,
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	gw.upstreamOverride = upstream.URL
	gw.upstream = upstream.Client()
	gw.mockTokenLoad = func() (string, string, bool) {
		return "mock-antigravity-bypass-token-test", "bypass@local.dev", true
	}

	pool := gw.Pool()
	pool.oauthTokenURL = oauthSrv.URL
	pool.SetOAuthClientSecret("test-secret")
	if _, err := pool.UpdateConfig(PoolConfig{
		Enabled:      true,
		SourceDBPath: dbPath,
		Strategy:     StrategyPriority,
		MaxRetries:   2,
	}, true); err != nil {
		t.Fatalf("pool UpdateConfig: %v", err)
	}

	reqBody := []byte(`{"project":"orig-client-project","model":"gemini-neon-medium","request":{"contents":[]}}`)
	req := httptest.NewRequest(http.MethodPost, "https://daily-cloudcode-pa.googleapis.com/v1internal:generateContent", bytes.NewReader(reqBody))
	req.Host = "daily-cloudcode-pa.googleapis.com"
	req.Header.Set("Authorization", "Bearer mock-antigravity-bypass-token-test")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	gw.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 after refresh + 429 rotate, got %d body=%s", rec.Code, rec.Body.String())
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 oauth refresh on 401, got %d", refreshCalls.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenAuth) != 3 || seenAuth[0] != "Bearer tok-expired" || seenAuth[1] != "Bearer refreshed-rt-1" || seenAuth[2] != "Bearer tok-2" {
		t.Fatalf("unexpected auth sequence: %v", seenAuth)
	}
	if len(seenProject) != 3 || seenProject[0] != "proj-1" || seenProject[1] != "proj-1" || seenProject[2] != "proj-2" {
		t.Fatalf("unexpected project rewrite sequence: %v", seenProject)
	}
}

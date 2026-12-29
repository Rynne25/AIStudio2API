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
	"testing"
	"time"
)

func createTestSQLiteDB(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "accounts.sqlite")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	_, err = db.Exec(`
CREATE TABLE external_connections (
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
);`)
	if err != nil {
		t.Fatalf("create table: %v", err)
	}
	rows := []struct {
		id, name, email string
		prio            int
		active          int
		data            string
	}{
		{"ag-1", "Acct 1", "one@example.com", 2, 1, `{"refreshToken":"rt-1","accessToken":"tok-1","expiresAt":"2099-01-01T00:00:00Z","projectId":"proj-1","providerSpecificData":{"tier":"pro"}}`},
		{"ag-2", "Acct 2", "two@example.com", 1, 1, `{"refreshToken":"rt-2","accessToken":"tok-2","expiresAt":"2099-01-01T00:00:00Z","projectId":"proj-2"}`},
		{"ag-3", "No RT", "nort@example.com", 3, 1, `{"accessToken":"tok-3"}`},
	}
	for _, r := range rows {
		_, err = db.Exec(`INSERT INTO external_connections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES (?, 'antigravity', 'oauth', ?, ?, ?, ?, ?, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`,
			r.id, r.name, r.email, r.prio, r.active, r.data)
		if err != nil {
			t.Fatalf("insert %s: %v", r.id, err)
		}
	}
	_, _ = db.Exec(`INSERT INTO external_connections (id, provider, authType, name, email, priority, isActive, data, createdAt, updatedAt) VALUES ('other-1', 'other', 'oauth', 'c', 'c@test', 1, 1, '{"refreshToken":"r-other"}', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	return path
}

func TestAntigravityPoolStandaloneImportCooldownAndReset(t *testing.T) {
	dir := t.TempDir()
	dbPath := createTestSQLiteDB(t, dir)

	pool, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("NewAntigravityPool: %v", err)
	}
	if _, err := pool.UpdateConfig(PoolConfig{
		Enabled:       true,
		Strategy:      StrategyRoundRobin,
		MaxRetries:    3,
		PersistTokens: true,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	res, err := pool.ImportAccountsFromSQLite(dbPath)
	if err != nil {
		t.Fatalf("ImportAccountsFromSQLite: %v", err)
	}
	if res.Added != 2 || res.Skipped != 1 {
		t.Fatalf("unexpected import result: %+v", res)
	}

	// Delete source SQLite file to prove standalone store has zero ongoing dependency.
	if err := os.Remove(dbPath); err != nil {
		t.Fatalf("remove source db: %v", err)
	}

	// Reload from standalone DPAPI-encrypted store.
	pool.Close()
	pool2, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("reload NewAntigravityPool: %v", err)
	}
	defer pool2.Close()

	st := pool2.Status()
	if st.TotalAccounts != 2 {
		t.Fatalf("expected 2 standalone accounts after reload, got %d", st.TotalAccounts)
	}

	first, err := pool2.Acquire(context.Background(), "gemini-test", nil)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	second, err := pool2.Acquire(context.Background(), "gemini-test", nil)
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if first.ID == second.ID {
		t.Fatalf("expected round-robin to alternate accounts, both got %s", first.ID)
	}

	// 429 cooldown is per-model.
	pool2.ReportFailure(first.ID, "gemini-test", http.StatusTooManyRequests, 5*time.Minute, "rate limit")
	next, err := pool2.Acquire(context.Background(), "gemini-test", nil)
	if err != nil || next.ID != second.ID {
		t.Fatalf("expected %s during model cooldown, got %s (err=%v)", second.ID, next.ID, err)
	}
	otherModel, err := pool2.Acquire(context.Background(), "claude-other", nil)
	if err != nil {
		t.Fatalf("expected account available for different model, got err=%v", err)
	}
	_ = otherModel

	// 403 ToS disables account until reset; generic 403 only cools down the model.
	pool2.ReportFailure(first.ID, "gemini-test", http.StatusForbidden, 0, "permission denied for model")
	if pool2.Status().DisabledCount != 0 {
		t.Fatalf("expected generic 403 not to permanently disable account, got %d", pool2.Status().DisabledCount)
	}
	pool2.ReportFailure(first.ID, "claude-other", http.StatusForbidden, 0, "Terms of Service")
	if pool2.Status().DisabledCount != 1 {
		t.Fatalf("expected 1 disabled account after ToS 403, got %d", pool2.Status().DisabledCount)
	}
	if n := pool2.ResetAccount(first.ID); n != 1 {
		t.Fatalf("expected ResetAccount to reset 1 entry, got %d", n)
	}
	if pool2.Status().DisabledCount != 0 {
		t.Fatalf("expected 0 disabled after reset, got %d", pool2.Status().DisabledCount)
	}
	if removed, err := pool2.RemoveAccount(second.ID); err != nil || !removed {
		t.Fatalf("expected RemoveAccount to remove %s (removed=%v err=%v)", second.ID, removed, err)
	}
	if pool2.Status().TotalAccounts != 1 {
		t.Fatalf("expected 1 account after remove, got %d", pool2.Status().TotalAccounts)
	}
}

func TestAntigravityPoolJSONImportAndFlatSQLite(t *testing.T) {
	dir := t.TempDir()
	pool, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("NewAntigravityPool: %v", err)
	}
	defer pool.Close()

	res, err := pool.ImportAccountsJSON([]byte(`{"accounts":[{"email":"a@example.com","refreshToken":"rt-a","projectId":"p-a"},{"email":"b@example.com","refresh_token":"rt-b"}]}`))
	if err != nil {
		t.Fatalf("ImportAccountsJSON: %v", err)
	}
	if res.Added != 2 || res.Total != 2 {
		t.Fatalf("unexpected json import result: %+v", res)
	}

	flatDB := filepath.Join(dir, "flat.sqlite")
	db, err := sql.Open("sqlite3", flatDB)
	if err != nil {
		t.Fatalf("sql.Open flat: %v", err)
	}
	_, err = db.Exec(`CREATE TABLE accounts (id TEXT, email TEXT, refresh_token TEXT, project_id TEXT, is_active INTEGER);`)
	if err != nil {
		db.Close()
		t.Fatalf("create flat table: %v", err)
	}
	_, _ = db.Exec(`INSERT INTO accounts VALUES ('flat-1', 'flat@example.com', 'rt-flat', 'p-flat', 1)`)
	_ = db.Close()

	res2, err := pool.ImportAccountsFromSQLite(flatDB)
	if err != nil {
		t.Fatalf("ImportAccountsFromSQLite flat: %v", err)
	}
	if res2.Added != 1 || res2.Total != 3 {
		t.Fatalf("unexpected flat import result: %+v", res2)
	}
}

func TestGatewayPoolRotationRetryProjectRewriteAndRefresh(t *testing.T) {
	dir := t.TempDir()

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		tok := "refreshed-" + r.Form.Get("refresh_token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"`+tok+`","expires_in":3600}`)
	}))
	defer oauthSrv.Close()

	var (
		mu          sync.Mutex
		seenAuth    []string
		seenProject []string
		callCount   int
	)
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		var obj map[string]any
		_ = json.Unmarshal(body, &obj)
		proj, _ := obj["project"].(string)

		mu.Lock()
		seenAuth = append(seenAuth, auth)
		seenProject = append(seenProject, proj)
		callCount++
		n := callCount
		mu.Unlock()

		switch n {
		case 1:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"code":401,"message":"expired"}}`)
		case 2:
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":429,"message":"quota"}}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}
	}))
	defer upstream.Close()

	gw, err := NewGateway(Config{
		Dir:              dir,
		ListenAddr:       "127.0.0.1:0",
		InsecureUpstream: true,
	}, nil, nil)
	if err != nil {
		t.Fatalf("NewGateway: %v", err)
	}
	gw.upstreamOverride = upstream.URL
	gw.upstream = upstream.Client()

	pool := gw.Pool()
	pool.oauthTokenURL = oauthSrv.URL
	pool.SetOAuthClientSecret("test-secret")
	if _, err := pool.UpdateConfig(PoolConfig{
		Enabled:    true,
		Strategy:   StrategyRoundRobin,
		MaxRetries: 3,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if _, err := pool.ImportAccountsJSON([]byte(`[
		{"id":"ag-1","email":"one@example.com","refreshToken":"rt-1","accessToken":"tok-expired","expiresAt":"2099-01-01T00:00:00Z","projectId":"proj-1"},
		{"id":"ag-2","email":"two@example.com","refreshToken":"rt-2","accessToken":"tok-2","expiresAt":"2099-01-01T00:00:00Z","projectId":"proj-2"}
	]`)); err != nil {
		t.Fatalf("ImportAccountsJSON: %v", err)
	}

	reqBody := []byte(`{"project":"orig-proj","model":"gemini-native","request":{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`)
	req := httptest.NewRequest(http.MethodPost, "https://cloudcode-pa.googleapis.com/v1internal:generateContent", bytes.NewReader(reqBody))
	req.Host = "cloudcode-pa.googleapis.com"
	req.Header.Set("Authorization", "Bearer ya29.mock-token")
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	gw.handlePassthrough(rec, req, reqBody, "gemini-native")
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 after 401 refresh + 429 failover, got %d: %s", rec.Code, rec.Body.String())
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

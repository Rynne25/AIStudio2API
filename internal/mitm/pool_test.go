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

func TestAntigravityPoolSourceInactiveAndCheckAccounts(t *testing.T) {
	dir := t.TempDir()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rt := r.Form.Get("refresh_token")
		w.Header().Set("Content-Type", "application/json")
		if rt == "rt-revoked" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok-` + rt + `","expires_in":3600}`))
	}))
	defer tokenSrv.Close()

	checkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Header.Get("Authorization") {
		case "Bearer tok-rt-ok":
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":"proj-ok","currentTier":{"id":"free-tier"}}`))
		case "Bearer tok-rt-verify":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"Verify your account to continue."}}`))
		case "Bearer tok-rt-tos":
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"message":"This service has been disabled in this account for violation of Terms of Service."}}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"message":"Invalid credentials"}}`))
		}
	}))
	defer checkSrv.Close()

	pool, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("NewAntigravityPool: %v", err)
	}
	defer pool.Close()
	pool.oauthTokenURL = tokenSrv.URL
	pool.oauthClient = tokenSrv.Client()
	pool.checkURL = checkSrv.URL
	pool.checkClient = checkSrv.Client()
	pool.SetOAuthClientSecret("test-secret")

	if _, err := pool.ImportAccountsJSON([]byte(`[
		{"id":"ok","email":"ok@example.com","refreshToken":"rt-ok","sourceActive":true},
		{"id":"inactive","email":"inactive@example.com","refreshToken":"rt-ok","sourceActive":false},
		{"id":"verify","email":"verify@example.com","refreshToken":"rt-verify","sourceActive":true},
		{"id":"tos","email":"tos@example.com","refreshToken":"rt-tos","sourceActive":true},
		{"id":"revoked","email":"revoked@example.com","refreshToken":"rt-revoked","sourceActive":true}
	]`)); err != nil {
		t.Fatalf("ImportAccountsJSON: %v", err)
	}

	st0 := pool.Status()
	if st0.TotalAccounts != 5 || st0.HealthyAccounts != 4 || st0.DisabledCount != 1 {
		t.Fatalf("expected sourceActive=false to start disabled, got total=%d healthy=%d disabled=%d", st0.TotalAccounts, st0.HealthyAccounts, st0.DisabledCount)
	}

	res, err := pool.CheckAccounts(context.Background(), "")
	if err != nil {
		t.Fatalf("CheckAccounts: %v", err)
	}
	if res.Checked != 5 || res.Healthy != 2 || res.Disabled != 3 || res.Errors != 0 {
		t.Fatalf("unexpected CheckAccounts result: %+v", res)
	}

	st1 := pool.Status()
	reasons := map[string]string{}
	for _, a := range st1.Accounts {
		reasons[a.ID] = a.DisableReason
		if a.ID == "ok" && (a.ProjectID != "proj-ok" || a.Tier != "free") {
			t.Fatalf("expected project/tier update on healthy account, got %+v", a)
		}
	}
	if reasons["verify"] != "validation_blocked" || reasons["tos"] != "tos_disabled" || reasons["revoked"] != "invalid_grant" {
		t.Fatalf("unexpected disable reasons: %+v", reasons)
	}
}

func TestAntigravityPoolQuotaWarmupVerifyLinksAndExport(t *testing.T) {
	dir := t.TempDir()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rt := r.Form.Get("refresh_token")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-` + rt + `","expires_in":3600}`))
	}))
	defer tokenSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/load":
			if r.Header.Get("Authorization") == "Bearer tok-rt-verify" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"message":"Verify your account.","details":[{"reason":"VALIDATION_REQUIRED","metadata":{"validation_url":"https://accounts.google.com/verify/test"}}]}}`))
				return
			}
			_, _ = w.Write([]byte(`{"cloudaicompanionProject":{"id":"proj-123"},"paidTier":{"id":"g1-pro-tier"}}`))
		case "/models":
			_, _ = w.Write([]byte(`{"models":{"gemini-2.5-flash":{"displayName":"Gemini 2.5 Flash","quotaInfo":{"remainingFraction":0.72,"resetTime":"2030-01-01T00:00:00Z"}}}}`))
		case "/summary":
			_, _ = w.Write([]byte(`{"groups":[{"displayName":"Gemini","buckets":[{"bucketId":"gem_wk","displayName":"Weekly","remainingFraction":0.45,"resetTime":"2030-01-02T00:00:00Z"}]}]}`))
		case "/warmup":
			_, _ = w.Write([]byte(`{"candidates":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	pool, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("NewAntigravityPool: %v", err)
	}
	defer pool.Close()
	pool.oauthTokenURL = tokenSrv.URL
	pool.oauthClient = tokenSrv.Client()
	pool.checkURL = apiSrv.URL + "/load"
	pool.checkClient = apiSrv.Client()
	pool.SetQuotaEndpoints(apiSrv.URL+"/models", apiSrv.URL+"/summary", apiSrv.URL+"/warmup")
	pool.SetOAuthClientSecret("test-secret")

	if _, err := pool.ImportAccountsJSON([]byte(`[
		{"id":"pro","email":"pro@example.com","refreshToken":"rt-pro","sourceActive":true},
		{"id":"ver","email":"ver@example.com","refreshToken":"rt-verify","sourceActive":true},
		{"id":"low","email":"low@example.com","refreshToken":"rt-low","sourceActive":false}
	]`)); err != nil {
		t.Fatalf("ImportAccountsJSON: %v", err)
	}

	if _, err := pool.CheckAccounts(context.Background(), ""); err != nil {
		t.Fatalf("CheckAccounts: %v", err)
	}
	st := pool.Status()
	var proFound, verFound bool
	for _, a := range st.Accounts {
		if a.ID == "pro" {
			proFound = true
			if a.Tier != "pro" || a.ProjectID != "proj-123" || a.Quota == nil || len(a.Quota.Groups) != 2 || a.Quota.MinRemaining != 45 {
				t.Fatalf("unexpected pro account state: %+v", a)
			}
		}
		if a.ID == "ver" {
			verFound = true
			if a.ValidationURL != "https://accounts.google.com/verify/test" || a.DisableReason != "validation_blocked" {
				t.Fatalf("expected validationUrl to be captured, got %+v", a)
			}
		}
	}
	if !proFound || !verFound {
		t.Fatalf("missing test accounts: pro=%v ver=%v", proFound, verFound)
	}

	// Warmup should run on healthy accounts and stamp lastWarmupAt.
	warm, err := pool.WarmupAccounts(context.Background(), "pro", "")
	if err != nil || warm.Total != 1 || warm.Succeeded != 1 {
		t.Fatalf("unexpected warmup result: %+v err=%v", warm, err)
	}
	// Highest-quota strategy must pick the account with quota telemetry.
	if _, err := pool.UpdateConfig(PoolConfig{Enabled: true, Strategy: StrategyHighestQuota}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	acc, err := pool.Acquire(context.Background(), "gemini-2.5-flash", nil)
	if err != nil || acc.ID != "pro" {
		t.Fatalf("expected highest_quota to pick pro, got %+v err=%v", acc, err)
	}
	// Export should include all 3 accounts.
	exported := pool.ExportAccounts()
	if len(exported) != 3 {
		t.Fatalf("expected 3 exported accounts, got %d", len(exported))
	}
	// Reload with empty state file must still keep sourceActive=false disabled.
	pool.Close()
	_ = os.Remove(filepath.Join(dir, poolStateFileName))
	pool2, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	defer pool2.Close()
	st2 := pool2.Status()
	if st2.DisabledCount != 1 {
		t.Fatalf("expected syncInactiveDefaults to disable sourceActive=false account, got disabled=%d", st2.DisabledCount)
	}
}

func TestAntigravityPoolAutoPingAndStateDBHelpers(t *testing.T) {
	dir := t.TempDir()
	pool, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("NewAntigravityPool: %v", err)
	}
	defer pool.Close()

	// Schedule math: 09:30, 5h, 3 slots -> 09:30, 14:30, 19:30
	v, err := pool.UpdateAutoPingConfig(PoolAutoPingConfig{
		Enabled:     true,
		Anchor:      "09:30",
		WindowHours: 5,
		SlotsPerDay: 3,
		Model:       "gemini-2.5-flash",
	})
	if err != nil {
		t.Fatalf("UpdateAutoPingConfig: %v", err)
	}
	want := []string{"09:30", "14:30", "19:30"}
	if len(v.Slots) != 3 || v.Slots[0] != want[0] || v.Slots[1] != want[1] || v.Slots[2] != want[2] {
		t.Fatalf("unexpected auto-ping slots: %+v", v.Slots)
	}
	if v.NextRun == "" {
		t.Fatalf("expected NextRun to be populated when enabled")
	}

	// Reload from disk preserves schedule.
	pool.Close()
	pool2, err := NewAntigravityPool(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	defer pool2.Close()
	if got := pool2.AutoPingStatus(); !got.Enabled || got.Anchor != "09:30" || got.Model != "gemini-2.5-flash" {
		t.Fatalf("unexpected reloaded auto-ping: %+v", got)
	}

	// Protobuf unified OAuth payload round-trip + SQLite ItemTable inject/read.
	rt := "1//test-refresh-token-abc123"
	payload := buildOAuthUnifiedTokenPayload("ya29.test", rt, pool2.now().Add(time.Hour), false)
	if gotRT := extractRTFromUnifiedVal(payload); gotRT != rt {
		t.Fatalf("extractRTFromUnifiedVal mismatch: got %q want %q", gotRT, rt)
	}
	dbPath := filepath.Join(dir, "state.vscdb")
	db, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open temp state.vscdb: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT)`); err != nil {
		_ = db.Close()
		t.Fatalf("create ItemTable: %v", err)
	}
	_ = db.Close()

	if err := injectStateDB(dbPath, payload, buildUserStatusPayload("u@example.com"), "u@example.com"); err != nil {
		t.Fatalf("injectStateDB: %v", err)
	}
	if gotRT := readRefreshTokenFromStateDB(dbPath); gotRT != rt {
		t.Fatalf("readRefreshTokenFromStateDB mismatch: got %q want %q", gotRT, rt)
	}
}

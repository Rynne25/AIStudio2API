package mitm

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "github.com/mattn/go-sqlite3"
)

const (
	poolConfigFileName = "antigravity-pool-config.json"
	poolStateFileName  = "antigravity-pool-state.json"

	defaultPoolMaxRetries      = 3
	defaultPool429Cooldown     = 60 * time.Second
	defaultPool403Cooldown     = 5 * time.Minute
	defaultPool5xxCooldown     = 15 * time.Second
	defaultPool401Cooldown     = 30 * time.Second
	defaultPoolRefreshSkew     = 2 * time.Minute
	defaultPoolRefreshTimeout  = 15 * time.Second
	defaultOAuthTokenURL       = "https://oauth2.googleapis.com/token"
	defaultAntigravityClientID = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"

	// StrategyRoundRobin distributes requests evenly across healthy accounts.
	StrategyRoundRobin = "round_robin"
	// StrategyPriority prefers lower 9router priority first, skipping unhealthy accounts.
	StrategyPriority = "priority"
)

// Default9RouterDBPath returns the default 9router SQLite database path on Windows.
func Default9RouterDBPath() string {
	if runtime.GOOS == "windows" {
		if appData := strings.TrimSpace(os.Getenv("APPDATA")); appData != "" {
			return filepath.Join(appData, "9router", "db", "data.sqlite")
		}
	}
	return ""
}

// PoolConfig controls native Antigravity upstream account rotation backed by 9router's SQLite DB.
type PoolConfig struct {
	Enabled       bool   `json:"enabled"`
	SourceDBPath  string `json:"sourceDbPath"`
	Strategy      string `json:"strategy"`
	MaxRetries    int    `json:"maxRetries"`
	PersistTokens bool   `json:"persistTokens"`
	ClientID      string `json:"clientId,omitempty"`
	ClientSecret  string `json:"clientSecret,omitempty"`
}

// WithDefaults fills omitted PoolConfig fields with safe defaults.
func (c PoolConfig) WithDefaults() PoolConfig {
	if strings.TrimSpace(c.SourceDBPath) == "" {
		c.SourceDBPath = Default9RouterDBPath()
	}
	switch strings.TrimSpace(c.Strategy) {
	case StrategyPriority:
		c.Strategy = StrategyPriority
	default:
		c.Strategy = StrategyRoundRobin
	}
	if c.MaxRetries <= 0 {
		c.MaxRetries = defaultPoolMaxRetries
	}
	if c.MaxRetries > 10 {
		c.MaxRetries = 10
	}
	if strings.TrimSpace(c.ClientID) == "" {
		c.ClientID = defaultAntigravityClientID
	}
	return c
}

// PoolAccountView is the redacted status snapshot for one account in the rotation pool.
type PoolAccountView struct {
	ID              string            `json:"id"`
	Email           string            `json:"email"`
	Name            string            `json:"name,omitempty"`
	Priority        int               `json:"priority"`
	Tier            string            `json:"tier,omitempty"`
	ProjectID       string            `json:"projectId,omitempty"`
	SourceActive    bool              `json:"sourceActive"`
	Disabled        bool              `json:"disabled"`
	DisableReason   string            `json:"disableReason,omitempty"`
	HasAccessToken  bool              `json:"hasAccessToken"`
	TokenValid      bool              `json:"tokenValid"`
	ExpiresAt       string            `json:"expiresAt,omitempty"`
	LastUsedAt      string            `json:"lastUsedAt,omitempty"`
	LastError       string            `json:"lastError,omitempty"`
	LastErrorCode   int               `json:"lastErrorCode,omitempty"`
	LastErrorAt     string            `json:"lastErrorAt,omitempty"`
	SuccessCount    int64             `json:"successCount"`
	FailureCount    int64             `json:"failureCount"`
	ModelCooldowns  map[string]string `json:"modelCooldowns,omitempty"`
	GlobalCooldown  string            `json:"globalCooldown,omitempty"`
	ValidationBlock bool              `json:"validationBlock,omitempty"`
}

// PoolStatus summarizes the Antigravity native rotation pool state for the admin API/UI.
type PoolStatus struct {
	Config          PoolConfig        `json:"config"`
	TotalAccounts   int               `json:"totalAccounts"`
	HealthyAccounts int               `json:"healthyAccounts"`
	CoolingAccounts int               `json:"coolingAccounts"`
	DisabledCount   int               `json:"disabledCount"`
	HasOAuthSecret  bool              `json:"hasOAuthSecret"`
	LastSyncAt      string            `json:"lastSyncAt,omitempty"`
	LastSyncError   string            `json:"lastSyncError,omitempty"`
	RotationsTotal  int64             `json:"rotationsTotal"`
	RetriesTotal    int64             `json:"retriesTotal"`
	Accounts        []PoolAccountView `json:"accounts"`
}

// PoolAccount is a live runtime handle to one selected account from the pool.
type PoolAccount struct {
	ID          string
	Email       string
	ProjectID   string
	AccessToken string
}

type poolEntry struct {
	id              string
	email           string
	name            string
	priority        int
	tier            string
	projectID       string
	sourceActive    bool
	refreshToken    string
	accessToken     string
	expiresAt       time.Time
	lastUsedAt      time.Time
	lastError       string
	lastErrorCode   int
	lastErrorAt     time.Time
	disabled        bool
	disableReason   string
	validationBlock bool
	globalCooldown  time.Time
	modelCooldowns  map[string]time.Time
	successCount    int64
	failureCount    int64
}

type persistedPoolState struct {
	Accounts map[string]persistedAccountState `json:"accounts,omitempty"`
}

type persistedAccountState struct {
	Disabled       bool              `json:"disabled,omitempty"`
	DisableReason  string            `json:"disableReason,omitempty"`
	GlobalCooldown string            `json:"globalCooldown,omitempty"`
	ModelCooldowns map[string]string `json:"modelCooldowns,omitempty"`
	LastError      string            `json:"lastError,omitempty"`
	LastErrorCode  int               `json:"lastErrorCode,omitempty"`
	LastErrorAt    string            `json:"lastErrorAt,omitempty"`
	AccessTokenEnc string            `json:"accessTokenEnc,omitempty"`
	ExpiresAt      string            `json:"expiresAt,omitempty"`
}

// persistedPoolConfig stores non-secret fields plus DPAPI-encrypted user-supplied OAuth secret.
type persistedPoolConfig struct {
	Enabled         bool   `json:"enabled"`
	SourceDBPath    string `json:"sourceDbPath"`
	Strategy        string `json:"strategy"`
	MaxRetries      int    `json:"maxRetries"`
	PersistTokens   bool   `json:"persistTokens"`
	ClientID        string `json:"clientId,omitempty"`
	ClientSecretEnc string `json:"clientSecretEnc,omitempty"`
}

// AntigravityPool manages read-only synced 9router Antigravity OAuth accounts,
// token refreshes, round-robin/priority selection, and per-model cooldown tracking.
type AntigravityPool struct {
	mu               sync.Mutex
	dir              string
	cfg              PoolConfig
	userSecret       string // explicitly entered by user (persisted encrypted when DPAPI is available)
	discoveredSecret string // env / local 9router runtime (in-memory only, never persisted)
	entries          []*poolEntry
	pendingState     map[string]persistedAccountState
	rrIndex          int
	lastSyncAt       time.Time
	lastSyncError    string
	rotations        atomic.Int64
	retries          atomic.Int64

	oauthClient   *http.Client
	oauthTokenURL string
	now           func() time.Time

	refreshMu       sync.Mutex
	refreshInFlight map[string]*refreshCall

	persistTimer *time.Timer
	persistMu    sync.Mutex
	closed       bool
}

type refreshCall struct {
	done  chan struct{}
	token string
	exp   time.Time
	err   error
}

// NewAntigravityPool loads persisted pool config/state under dir and optionally syncs from SQLite.
func NewAntigravityPool(dir string) (*AntigravityPool, error) {
	p := &AntigravityPool{
		dir:             dir,
		cfg:             PoolConfig{}.WithDefaults(),
		oauthClient:     &http.Client{Timeout: defaultPoolRefreshTimeout},
		oauthTokenURL:   defaultOAuthTokenURL,
		now:             time.Now,
		refreshInFlight: make(map[string]*refreshCall),
	}
	p.loadConfig()
	p.loadState()
	if p.cfg.SourceDBPath != "" {
		if _, err := os.Stat(p.cfg.SourceDBPath); err == nil {
			_ = p.Sync()
		}
	}
	return p, nil
}

// Close cancels any pending debounce timer and flushes current pool state to disk.
// After Close, the pool will not schedule new background writes unless Reopen is called.
func (p *AntigravityPool) Close() {
	p.persistMu.Lock()
	p.closed = true
	if p.persistTimer != nil {
		p.persistTimer.Stop()
		p.persistTimer = nil
	}
	p.persistMu.Unlock()
	_ = p.persistNow()
}

// Reopen re-enables background persistence after a gateway Stop -> Start cycle.
func (p *AntigravityPool) Reopen() {
	p.persistMu.Lock()
	p.closed = false
	p.persistMu.Unlock()
}

// Flush cancels any pending debounce timer and writes current pool state immediately without closing the pool.
func (p *AntigravityPool) Flush() {
	p.persistMu.Lock()
	if p.persistTimer != nil {
		p.persistTimer.Stop()
		p.persistTimer = nil
	}
	p.persistMu.Unlock()
	_ = p.persistNow()
}

func (p *AntigravityPool) configPath() string {
	return filepath.Join(p.dir, poolConfigFileName)
}

func (p *AntigravityPool) statePath() string {
	return filepath.Join(p.dir, poolStateFileName)
}

func (p *AntigravityPool) loadConfig() {
	var raw persistedPoolConfig
	if err := LoadJSONFile(p.configPath(), &raw); err != nil {
		return
	}
	p.cfg = PoolConfig{
		Enabled:       raw.Enabled,
		SourceDBPath:  raw.SourceDBPath,
		Strategy:      raw.Strategy,
		MaxRetries:    raw.MaxRetries,
		PersistTokens: raw.PersistTokens,
		ClientID:      raw.ClientID,
	}.WithDefaults()
	if raw.ClientSecretEnc != "" {
		cipher, err := base64.StdEncoding.DecodeString(raw.ClientSecretEnc)
		if err != nil {
			slog.Warn("mitm pool: invalid base64 clientSecretEnc", "error", err)
			return
		}
		plain, err := unprotectPoolBytes(cipher)
		if err != nil {
			slog.Warn("mitm pool: decrypt clientSecretEnc failed", "error", err)
			return
		}
		p.userSecret = strings.TrimSpace(string(plain))
		clear(plain)
	}
}

func (p *AntigravityPool) saveConfig() error {
	if p.dir == "" {
		return nil
	}
	p.mu.Lock()
	out := persistedPoolConfig{
		Enabled:       p.cfg.Enabled,
		SourceDBPath:  p.cfg.SourceDBPath,
		Strategy:      p.cfg.Strategy,
		MaxRetries:    p.cfg.MaxRetries,
		PersistTokens: p.cfg.PersistTokens,
		ClientID:      p.cfg.ClientID,
	}
	secret := p.userSecret
	p.mu.Unlock()

	if secret != "" {
		cipher, err := protectPoolBytes([]byte(secret))
		if err != nil {
			return fmt.Errorf("mitm pool: encrypt OAuth client secret: %w", err)
		}
		if len(cipher) > 0 {
			out.ClientSecretEnc = base64.StdEncoding.EncodeToString(cipher)
		}
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("mitm pool: marshal config: %w", err)
	}
	return writeFileAtomic(p.configPath(), append(data, '\n'), 0o600)
}

func (p *AntigravityPool) loadState() {
	var st persistedPoolState
	if err := LoadJSONFile(p.statePath(), &st); err != nil || len(st.Accounts) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pendingState == nil {
		p.pendingState = make(map[string]persistedAccountState, len(st.Accounts))
	}
	for id, saved := range st.Accounts {
		p.pendingState[id] = saved
	}
}

func (p *AntigravityPool) applySavedStateLocked(e *poolEntry, saved persistedAccountState, now time.Time, persistTokens bool) {
	e.disabled = saved.Disabled
	e.disableReason = saved.DisableReason
	e.lastError = saved.LastError
	e.lastErrorCode = saved.LastErrorCode
	if t, err := time.Parse(time.RFC3339, saved.LastErrorAt); err == nil {
		e.lastErrorAt = t
	}
	if t, err := time.Parse(time.RFC3339, saved.GlobalCooldown); err == nil && t.After(now) {
		e.globalCooldown = t
	}
	if len(saved.ModelCooldowns) > 0 {
		if e.modelCooldowns == nil {
			e.modelCooldowns = make(map[string]time.Time)
		}
		for m, ts := range saved.ModelCooldowns {
			if t, err := time.Parse(time.RFC3339, ts); err == nil && t.After(now) {
				e.modelCooldowns[m] = t
			}
		}
	}
	if persistTokens && saved.AccessTokenEnc != "" {
		cipher, err := base64.StdEncoding.DecodeString(saved.AccessTokenEnc)
		if err != nil {
			slog.Warn("mitm pool: invalid base64 accessTokenEnc", "account", e.id, "error", err)
			return
		}
		plain, decErr := unprotectPoolBytes(cipher)
		if decErr != nil {
			slog.Warn("mitm pool: decrypt accessTokenEnc failed", "account", e.id, "error", decErr)
			return
		}
		if len(plain) > 0 {
			if exp, expErr := time.Parse(time.RFC3339, saved.ExpiresAt); expErr == nil && exp.After(e.expiresAt) {
				e.accessToken = string(plain)
				e.expiresAt = exp
			}
			clear(plain)
		}
	}
}

func (p *AntigravityPool) schedulePersist() {
	if p.dir == "" {
		return
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()
	if p.closed || p.persistTimer != nil {
		return
	}
	p.persistTimer = time.AfterFunc(250*time.Millisecond, func() {
		p.persistMu.Lock()
		if p.closed {
			p.persistTimer = nil
			p.persistMu.Unlock()
			return
		}
		p.persistTimer = nil
		p.persistMu.Unlock()
		_ = p.persistNow()
	})
}

func (p *AntigravityPool) persistNow() error {
	if p.dir == "" {
		return nil
	}
	// Serialize state writes so an older snapshot can never overwrite a newer one.
	p.persistMu.Lock()
	defer p.persistMu.Unlock()

	p.mu.Lock()
	persistTokens := p.cfg.PersistTokens
	now := p.now()
	st := persistedPoolState{Accounts: make(map[string]persistedAccountState, len(p.entries)+len(p.pendingState))}
	for id, pending := range p.pendingState {
		st.Accounts[id] = pending
	}
	for _, e := range p.entries {
		var saved persistedAccountState
		saved.Disabled = e.disabled
		saved.DisableReason = e.disableReason
		saved.LastError = e.lastError
		saved.LastErrorCode = e.lastErrorCode
		if !e.lastErrorAt.IsZero() {
			saved.LastErrorAt = e.lastErrorAt.UTC().Format(time.RFC3339)
		}
		if e.globalCooldown.After(now) {
			saved.GlobalCooldown = e.globalCooldown.UTC().Format(time.RFC3339)
		}
		for m, until := range e.modelCooldowns {
			if until.After(now) {
				if saved.ModelCooldowns == nil {
					saved.ModelCooldowns = make(map[string]string)
				}
				saved.ModelCooldowns[m] = until.UTC().Format(time.RFC3339)
			}
		}
		if persistTokens && e.accessToken != "" && e.expiresAt.After(now) {
			cipher, err := protectPoolBytes([]byte(e.accessToken))
			if err != nil {
				slog.Warn("mitm pool: DPAPI encrypt accessToken failed", "account", e.id, "error", err)
			} else if len(cipher) > 0 {
				saved.AccessTokenEnc = base64.StdEncoding.EncodeToString(cipher)
				saved.ExpiresAt = e.expiresAt.UTC().Format(time.RFC3339)
			}
		}
		if saved.Disabled || saved.GlobalCooldown != "" || len(saved.ModelCooldowns) > 0 || saved.LastError != "" || saved.AccessTokenEnc != "" {
			st.Accounts[e.id] = saved
		} else {
			delete(st.Accounts, e.id)
		}
	}
	p.mu.Unlock()
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("mitm pool: marshal state: %w", err)
	}
	return writeFileAtomic(p.statePath(), append(data, '\n'), 0o600)
}

// Config returns the current pool configuration with secrets redacted for display.
func (p *AntigravityPool) Config() PoolConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	cfg := p.cfg
	cfg.ClientSecret = ""
	return cfg
}

// Enabled reports whether rotation is enabled and at least one account is loaded.
func (p *AntigravityPool) Enabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg.Enabled && len(p.entries) > 0
}

// UpdateConfig validates and persists new pool settings.
// In-memory state is only committed after saveConfig succeeds.
func (p *AntigravityPool) UpdateConfig(next PoolConfig, resync bool) (PoolStatus, error) {
	next = next.WithDefaults()
	if err := validateSQLiteSourcePath(next.SourceDBPath); err != nil {
		return PoolStatus{}, err
	}
	p.mu.Lock()
	prevCfg := p.cfg
	prevSecret := p.userSecret
	prevPath := p.cfg.SourceDBPath
	if secret := strings.TrimSpace(next.ClientSecret); secret != "" {
		p.userSecret = secret
	}
	next.ClientSecret = ""
	p.cfg = next
	p.mu.Unlock()

	if err := p.saveConfig(); err != nil {
		p.mu.Lock()
		p.cfg = prevCfg
		p.userSecret = prevSecret
		p.mu.Unlock()
		return PoolStatus{}, err
	}
	var syncErr error
	if resync || (next.SourceDBPath != "" && next.SourceDBPath != prevPath) {
		syncErr = p.Sync()
	}
	_ = p.persistNow()
	if resync && syncErr != nil {
		return p.Status(), syncErr
	}
	return p.Status(), nil
}

func validateSQLiteSourcePath(dbPath string) error {
	trimmed := strings.TrimSpace(dbPath)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, `\\`) || strings.HasPrefix(trimmed, "//") {
		return errors.New("mitm pool: UNC/network SQLite paths are not allowed")
	}
	ext := strings.ToLower(filepath.Ext(trimmed))
	if ext != ".sqlite" && ext != ".sqlite3" && ext != ".db" {
		return fmt.Errorf("mitm pool: SQLite path must end with .sqlite, .sqlite3, or .db (got %q)", ext)
	}
	if info, err := os.Lstat(trimmed); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return errors.New("mitm pool: SQLite path must be a regular local file")
		}
	}
	return nil
}

// Status returns a redacted snapshot of the pool for admin API/UI responses.
func (p *AntigravityPool) Status() PoolStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	cfg := p.cfg
	hasSecret := p.resolveClientSecretLocked() != ""
	cfg.ClientSecret = ""

	st := PoolStatus{
		Config:         cfg,
		TotalAccounts:  len(p.entries),
		HasOAuthSecret: hasSecret,
		RotationsTotal: p.rotations.Load(),
		RetriesTotal:   p.retries.Load(),
		LastSyncError:  p.lastSyncError,
		Accounts:       make([]PoolAccountView, 0, len(p.entries)),
	}
	if !p.lastSyncAt.IsZero() {
		st.LastSyncAt = p.lastSyncAt.UTC().Format(time.RFC3339)
	}
	for _, e := range p.entries {
		v := PoolAccountView{
			ID:              e.id,
			Email:           e.email,
			Name:            e.name,
			Priority:        e.priority,
			Tier:            e.tier,
			ProjectID:       e.projectID,
			SourceActive:    e.sourceActive,
			Disabled:        e.disabled,
			DisableReason:   e.disableReason,
			HasAccessToken:  e.accessToken != "",
			TokenValid:      e.accessToken != "" && e.expiresAt.After(now.Add(defaultPoolRefreshSkew)),
			LastError:       e.lastError,
			LastErrorCode:   e.lastErrorCode,
			SuccessCount:    e.successCount,
			FailureCount:    e.failureCount,
			ValidationBlock: e.validationBlock,
		}
		if !e.expiresAt.IsZero() {
			v.ExpiresAt = e.expiresAt.UTC().Format(time.RFC3339)
		}
		if !e.lastUsedAt.IsZero() {
			v.LastUsedAt = e.lastUsedAt.UTC().Format(time.RFC3339)
		}
		if !e.lastErrorAt.IsZero() {
			v.LastErrorAt = e.lastErrorAt.UTC().Format(time.RFC3339)
		}
		cooling := false
		if e.globalCooldown.After(now) {
			v.GlobalCooldown = e.globalCooldown.UTC().Format(time.RFC3339)
			cooling = true
		}
		for m, until := range e.modelCooldowns {
			if until.After(now) {
				if v.ModelCooldowns == nil {
					v.ModelCooldowns = make(map[string]string)
				}
				v.ModelCooldowns[m] = until.UTC().Format(time.RFC3339)
				cooling = true
			}
		}
		switch {
		case e.disabled:
			st.DisabledCount++
		case cooling:
			st.CoolingAccounts++
		default:
			st.HealthyAccounts++
		}
		st.Accounts = append(st.Accounts, v)
	}
	return st
}

// resolveClientSecretLocked checks user-supplied secret, environment, and in-memory discovered secret.
func (p *AntigravityPool) resolveClientSecretLocked() string {
	if s := strings.TrimSpace(p.userSecret); s != "" {
		return s
	}
	if s := strings.TrimSpace(os.Getenv("ANTIGRAVITY_OAUTH_CLIENT_SECRET")); s != "" {
		return s
	}
	return strings.TrimSpace(p.discoveredSecret)
}

// HasOAuthSecret reports whether any OAuth client secret source is currently configured.
func (p *AntigravityPool) HasOAuthSecret() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resolveClientSecretLocked() != ""
}

// SetOAuthClientSecret sets an in-memory-only OAuth client secret (never persisted to disk).
func (p *AntigravityPool) SetOAuthClientSecret(secret string) {
	p.mu.Lock()
	p.discoveredSecret = strings.TrimSpace(secret)
	p.mu.Unlock()
}

func buildSQLiteReadOnlyURI(dbPath string) string {
	slashed := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(slashed, "/") {
		slashed = "/" + slashed
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashed,
		RawQuery: "mode=ro&_busy_timeout=2000",
	}
	return u.String()
}

// Sync reads all provider='antigravity' accounts containing a refreshToken from 9router's SQLite DB (read-only).
func (p *AntigravityPool) Sync() error {
	p.mu.Lock()
	dbPath := strings.TrimSpace(p.cfg.SourceDBPath)
	p.mu.Unlock()
	if dbPath == "" {
		err := errors.New("mitm pool: 9router SQLite path is empty")
		p.setSyncError(err)
		return err
	}
	if err := validateSQLiteSourcePath(dbPath); err != nil {
		p.setSyncError(err)
		return err
	}
	if _, err := os.Stat(dbPath); err != nil {
		err = fmt.Errorf("mitm pool: open %s: %w", dbPath, err)
		p.setSyncError(err)
		return err
	}

	dsn := buildSQLiteReadOnlyURI(dbPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		err = fmt.Errorf("mitm pool: sqlite open: %w", err)
		p.setSyncError(err)
		return err
	}
	defer db.Close()

	rows, err := db.Query(`SELECT id, COALESCE(name, ''), COALESCE(email, ''), COALESCE(priority, 0), COALESCE(isActive, 0), COALESCE(data, '{}') FROM providerConnections WHERE provider = 'antigravity' ORDER BY priority ASC, createdAt ASC`)
	if err != nil {
		err = fmt.Errorf("mitm pool: sqlite query: %w", err)
		p.setSyncError(err)
		return err
	}
	defer rows.Close()

	type rowData struct {
		AccessToken          string `json:"accessToken"`
		RefreshToken         string `json:"refreshToken"`
		ExpiresAt            string `json:"expiresAt"`
		ProjectID            string `json:"projectId"`
		ProviderSpecificData struct {
			Tier                string `json:"tier"`
			SubscriptionTier    string `json:"subscriptionTier"`
			ValidationBlocked   bool   `json:"validationBlocked"`
			IsValidationBlocked bool   `json:"isValidationBlocked"`
		} `json:"providerSpecificData"`
	}

	var parsed []*poolEntry
	var skippedRows int
	for rows.Next() {
		var (
			id, name, email, dataStr string
			priority                 int
			isActive                 int
		)
		if err := rows.Scan(&id, &name, &email, &priority, &isActive, &dataStr); err != nil {
			skippedRows++
			continue
		}
		var d rowData
		if err := json.Unmarshal([]byte(dataStr), &d); err != nil {
			skippedRows++
			continue
		}
		rt := strings.TrimSpace(d.RefreshToken)
		if rt == "" {
			continue
		}
		tier := strings.TrimSpace(d.ProviderSpecificData.Tier)
		if tier == "" {
			tier = strings.TrimSpace(d.ProviderSpecificData.SubscriptionTier)
		}
		var exp time.Time
		if ts := strings.TrimSpace(d.ExpiresAt); ts != "" {
			if t, err := time.Parse(time.RFC3339Nano, ts); err == nil {
				exp = t
			} else if t, err := time.Parse(time.RFC3339, ts); err == nil {
				exp = t
			}
		}
		parsed = append(parsed, &poolEntry{
			id:              id,
			email:           strings.TrimSpace(email),
			name:            strings.TrimSpace(name),
			priority:        priority,
			tier:            tier,
			projectID:       strings.TrimSpace(d.ProjectID),
			sourceActive:    isActive != 0,
			refreshToken:    rt,
			accessToken:     strings.TrimSpace(d.AccessToken),
			expiresAt:       exp,
			validationBlock: d.ProviderSpecificData.ValidationBlocked || d.ProviderSpecificData.IsValidationBlocked,
			modelCooldowns:  make(map[string]time.Time),
		})
	}
	if err := rows.Err(); err != nil {
		err = fmt.Errorf("mitm pool: sqlite rows: %w", err)
		p.setSyncError(err)
		return err
	}

	if skippedRows > 0 {
		slog.Warn("mitm pool: skipped unreadable rows during sync", "count", skippedRows, "db", dbPath)
	}

	p.mu.Lock()
	now := p.now()
	persistTokens := p.cfg.PersistTokens
	existing := make(map[string]*poolEntry, len(p.entries))
	for _, e := range p.entries {
		existing[e.id] = e
	}
	for _, next := range parsed {
		if prev, ok := existing[next.id]; ok {
			// Keep fresher in-memory access token and health counters when refreshToken matches.
			if prev.refreshToken == next.refreshToken && prev.accessToken != "" && prev.expiresAt.After(next.expiresAt) {
				next.accessToken = prev.accessToken
				next.expiresAt = prev.expiresAt
			}
			next.lastUsedAt = prev.lastUsedAt
			next.lastError = prev.lastError
			next.lastErrorCode = prev.lastErrorCode
			next.lastErrorAt = prev.lastErrorAt
			next.disabled = prev.disabled
			next.disableReason = prev.disableReason
			next.globalCooldown = prev.globalCooldown
			next.modelCooldowns = prev.modelCooldowns
			next.successCount = prev.successCount
			next.failureCount = prev.failureCount
		} else if p.pendingState != nil {
			if saved, ok := p.pendingState[next.id]; ok {
				p.applySavedStateLocked(next, saved, now, persistTokens)
				delete(p.pendingState, next.id)
			}
		}
	}
	p.entries = parsed
	if p.rrIndex >= len(p.entries) {
		p.rrIndex = 0
	}
	p.lastSyncAt = p.now()
	p.lastSyncError = ""
	p.mu.Unlock()
	return nil
}

func (p *AntigravityPool) setSyncError(err error) {
	p.mu.Lock()
	if err != nil {
		p.lastSyncError = err.Error()
	} else {
		p.lastSyncError = ""
	}
	p.mu.Unlock()
}

// ResetAccount clears disabled/cooldown/error state for one account (or all if id == "").
func (p *AntigravityPool) ResetAccount(id string) int {
	p.mu.Lock()
	count := 0
	for _, e := range p.entries {
		if id != "" && e.id != id {
			continue
		}
		e.disabled = false
		e.disableReason = ""
		e.globalCooldown = time.Time{}
		e.modelCooldowns = make(map[string]time.Time)
		e.lastError = ""
		e.lastErrorCode = 0
		e.lastErrorAt = time.Time{}
		count++
	}
	p.mu.Unlock()
	p.schedulePersist()
	return count
}

// SetAccountDisabled manually enables or disables an account in the rotation pool.
func (p *AntigravityPool) SetAccountDisabled(id string, disabled bool) bool {
	p.mu.Lock()
	found := false
	for _, e := range p.entries {
		if e.id == id {
			e.disabled = disabled
			if disabled {
				e.disableReason = "manual"
			} else {
				e.disableReason = ""
				e.globalCooldown = time.Time{}
				e.modelCooldowns = make(map[string]time.Time)
				e.lastError = ""
				e.lastErrorCode = 0
				e.lastErrorAt = time.Time{}
			}
			found = true
			break
		}
	}
	p.mu.Unlock()
	if found {
		p.schedulePersist()
	}
	return found
}

// Acquire picks the next eligible account for model (excluding IDs already attempted in this request)
// and ensures a valid access token (refreshing via Google OAuth if expired or forceRefresh is true).
func (p *AntigravityPool) Acquire(ctx context.Context, model string, excluded map[string]bool) (PoolAccount, error) {
	entry, err := p.pickNext(model, excluded)
	if err != nil {
		return PoolAccount{}, err
	}
	tok, err := p.ensureToken(ctx, entry, false)
	if err != nil {
		return PoolAccount{}, err
	}
	p.rotations.Add(1)
	p.mu.Lock()
	var live *poolEntry
	for _, e := range p.entries {
		if e.id == entry.id {
			live = e
			break
		}
	}
	if live == nil {
		p.mu.Unlock()
		return PoolAccount{}, errors.New("mitm pool: account removed during token refresh")
	}
	now := p.now()
	modelKey := strings.ToLower(strings.TrimSpace(model))
	if live.disabled || live.globalCooldown.After(now) {
		p.mu.Unlock()
		return PoolAccount{}, errors.New("mitm pool: account became unavailable during token refresh")
	}
	if modelKey != "" {
		if until, ok := live.modelCooldowns[modelKey]; ok && until.After(now) {
			p.mu.Unlock()
			return PoolAccount{}, errors.New("mitm pool: account entered cooldown during token refresh")
		}
	}
	live.lastUsedAt = now
	acc := PoolAccount{
		ID:          live.id,
		Email:       live.email,
		ProjectID:   live.projectID,
		AccessToken: tok,
	}
	p.mu.Unlock()
	return acc, nil
}

// RefreshAccountToken forces a fresh OAuth token refresh for account id (e.g., after HTTP 401).
func (p *AntigravityPool) RefreshAccountToken(ctx context.Context, id string) (string, error) {
	p.mu.Lock()
	var target *poolEntry
	for _, e := range p.entries {
		if e.id == id {
			target = e
			break
		}
	}
	p.mu.Unlock()
	if target == nil {
		return "", errors.New("mitm pool: account not found")
	}
	return p.ensureToken(ctx, target, true)
}

func (p *AntigravityPool) pickNext(model string, excluded map[string]bool) (*poolEntry, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.entries) == 0 {
		return nil, errors.New("mitm pool: no accounts loaded")
	}
	now := p.now()
	modelKey := strings.ToLower(strings.TrimSpace(model))

	isEligible := func(e *poolEntry) bool {
		if e.disabled {
			return false
		}
		if excluded != nil && excluded[e.id] {
			return false
		}
		if e.globalCooldown.After(now) {
			return false
		}
		if modelKey != "" {
			if until, ok := e.modelCooldowns[modelKey]; ok && until.After(now) {
				return false
			}
		}
		return true
	}

	n := len(p.entries)
	if p.cfg.Strategy == StrategyPriority {
		idxs := make([]int, n)
		for i := range idxs {
			idxs[i] = i
		}
		sort.SliceStable(idxs, func(i, j int) bool {
			return p.entries[idxs[i]].priority < p.entries[idxs[j]].priority
		})
		for _, idx := range idxs {
			if isEligible(p.entries[idx]) {
				return p.entries[idx], nil
			}
		}
		return nil, errors.New("mitm pool: all accounts are cooling down or disabled")
	}

	// Default: round_robin
	start := p.rrIndex % n
	for offset := 0; offset < n; offset++ {
		idx := (start + offset) % n
		e := p.entries[idx]
		if isEligible(e) {
			p.rrIndex = (idx + 1) % n
			return e, nil
		}
	}
	return nil, errors.New("mitm pool: all accounts are cooling down or disabled")
}

// ReportSuccess clears transient error/cooldown markers and increments successCount.
func (p *AntigravityPool) ReportSuccess(id, model string) {
	p.mu.Lock()
	modelKey := strings.ToLower(strings.TrimSpace(model))
	for _, e := range p.entries {
		if e.id != id {
			continue
		}
		e.successCount++
		e.lastError = ""
		e.lastErrorCode = 0
		if modelKey != "" && e.modelCooldowns != nil {
			delete(e.modelCooldowns, modelKey)
		}
		break
	}
	p.mu.Unlock()
}

// ReportRetry increments retry counter when switching accounts mid-request.
func (p *AntigravityPool) ReportRetry() {
	p.retries.Add(1)
}

// ReportFailure updates cooldown/disable state based on HTTP status or error message.
func (p *AntigravityPool) ReportFailure(id, model string, statusCode int, retryAfter time.Duration, errMsg string) {
	p.mu.Lock()
	now := p.now()
	modelKey := strings.ToLower(strings.TrimSpace(model))
	msg := truncatePoolError(errMsg)
	for _, e := range p.entries {
		if e.id != id {
			continue
		}
		e.failureCount++
		e.lastErrorCode = statusCode
		e.lastError = msg
		e.lastErrorAt = now

		switch statusCode {
		case http.StatusTooManyRequests:
			cd := defaultPool429Cooldown
			if retryAfter > 0 {
				cd = retryAfter
			}
			if cd > 24*time.Hour {
				cd = 24 * time.Hour
			}
			until := now.Add(cd)
			if modelKey != "" {
				if e.modelCooldowns == nil {
					e.modelCooldowns = make(map[string]time.Time)
				}
				e.modelCooldowns[modelKey] = until
			} else {
				e.globalCooldown = until
			}
		case http.StatusForbidden:
			lower := strings.ToLower(msg)
			isAccountBlock := strings.Contains(lower, "terms of service") ||
				strings.Contains(lower, "account has been disabled") ||
				strings.Contains(lower, "service has been disabled") ||
				strings.Contains(lower, "suspended") ||
				strings.Contains(lower, "verify your account") ||
				strings.Contains(lower, "validation_required")
			if isAccountBlock {
				e.disabled = true
				if strings.Contains(lower, "terms of service") {
					e.disableReason = "tos_403"
				} else {
					e.disableReason = "forbidden_403"
				}
			} else {
				until := now.Add(defaultPool403Cooldown)
				if modelKey != "" {
					if e.modelCooldowns == nil {
						e.modelCooldowns = make(map[string]time.Time)
					}
					e.modelCooldowns[modelKey] = until
				} else {
					e.globalCooldown = until
				}
			}
		case http.StatusUnauthorized:
			e.globalCooldown = now.Add(defaultPool401Cooldown)
		default:
			if statusCode >= 500 {
				e.globalCooldown = now.Add(defaultPool5xxCooldown)
			}
		}
		break
	}
	p.mu.Unlock()
	p.schedulePersist()
}

func (p *AntigravityPool) ensureToken(ctx context.Context, entry *poolEntry, force bool) (string, error) {
	p.mu.Lock()
	tok := entry.accessToken
	exp := entry.expiresAt
	rt := entry.refreshToken
	clientID := p.cfg.ClientID
	clientSecret := p.resolveClientSecretLocked()
	tokenURL := p.oauthTokenURL
	client := p.oauthClient
	now := p.now()
	p.mu.Unlock()

	if !force && tok != "" && exp.After(now.Add(defaultPoolRefreshSkew)) {
		return tok, nil
	}
	if rt == "" {
		return "", errors.New("mitm pool: account missing refreshToken")
	}
	if clientSecret == "" {
		if !force && tok != "" {
			return tok, nil
		}
		return "", errors.New("mitm pool: OAuth client secret not configured (set ANTIGRAVITY_OAUTH_CLIENT_SECRET or configure in Pool settings)")
	}

	// Singleflight refresh per account ID.
	p.refreshMu.Lock()
	if call, ok := p.refreshInFlight[entry.id]; ok {
		p.refreshMu.Unlock()
		select {
		case <-call.done:
			return call.token, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	call := &refreshCall{done: make(chan struct{})}
	p.refreshInFlight[entry.id] = call
	p.refreshMu.Unlock()

	// Run shared OAuth refresh detached from caller A's cancellation so waiters aren't poisoned.
	refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), defaultPoolRefreshTimeout)
	newTok, newExp, err := p.doRefresh(refreshCtx, client, tokenURL, clientID, clientSecret, rt)
	cancelRefresh()
	call.token = newTok
	call.exp = newExp
	call.err = err

	p.refreshMu.Lock()
	delete(p.refreshInFlight, entry.id)
	close(call.done)
	p.refreshMu.Unlock()

	p.mu.Lock()
	target := entry
	for _, e := range p.entries {
		if e.id == entry.id {
			target = e
			break
		}
	}
	if target.refreshToken != rt {
		p.mu.Unlock()
		return "", errors.New("mitm pool: account refreshToken changed during refresh")
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			p.mu.Unlock()
			return "", err
		}
		invalidGrant := strings.Contains(strings.ToLower(err.Error()), "invalid_grant")
		target.failureCount++
		target.lastError = truncatePoolError(err.Error())
		target.lastErrorCode = 0
		target.lastErrorAt = p.now()
		if invalidGrant {
			target.disabled = true
			target.disableReason = "invalid_grant"
		} else {
			target.globalCooldown = p.now().Add(defaultPool401Cooldown)
		}
		p.mu.Unlock()
		p.schedulePersist()
		return "", err
	}

	target.accessToken = newTok
	target.expiresAt = newExp
	persist := p.cfg.PersistTokens
	p.mu.Unlock()
	if persist {
		p.schedulePersist()
	}
	return newTok, nil
}

func (p *AntigravityPool) doRefresh(ctx context.Context, client *http.Client, tokenURL, clientID, clientSecret, refreshToken string) (string, time.Time, error) {
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("oauth refresh HTTP %d: %s", resp.StatusCode, truncatePoolError(string(raw)))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
		Error       string `json:"error"`
		ErrorDesc   string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", time.Time{}, err
	}
	if parsed.Error != "" {
		return "", time.Time{}, fmt.Errorf("oauth refresh %s: %s", parsed.Error, parsed.ErrorDesc)
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return "", time.Time{}, errors.New("oauth refresh returned empty access_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	return parsed.AccessToken, p.now().Add(ttl), nil
}

// ParseRetryAfter extracts a Retry-After duration from an HTTP response header.
func ParseRetryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	raw := strings.TrimSpace(h.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// RewriteBodyProject updates only the top-level "project" field in a JSON body if present.
func RewriteBodyProject(body []byte, projectID string) []byte {
	if len(body) == 0 || strings.TrimSpace(projectID) == "" {
		return body
	}
	outer, err := scanTopLevelJSONObject(body)
	if err != nil || outer == nil {
		return body
	}
	if _, hasProject := outer["project"]; !hasProject {
		return body
	}
	encoded, err := json.Marshal(strings.TrimSpace(projectID))
	if err != nil {
		return body
	}
	if bytes.Equal(bytes.TrimSpace(outer["project"]), encoded) {
		return body
	}
	outer["project"] = encoded
	rebuilt, err := assembleRawJSONObject(outer)
	if err != nil {
		return body
	}
	return rebuilt
}

func truncatePoolError(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	const maxBytes = 240
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ResolveDefaultOAuthSecretFrom9Router attempts to read Antigravity's OAuth client secret
// from a local 9router installation without hardcoding credentials in source control.
func ResolveDefaultOAuthSecretFrom9Router() string {
	if s := strings.TrimSpace(os.Getenv("ANTIGRAVITY_OAUTH_CLIENT_SECRET")); s != "" {
		return s
	}
	if runtime.GOOS != "windows" {
		return ""
	}
	appData := strings.TrimSpace(os.Getenv("APPDATA"))
	if appData == "" {
		return ""
	}
	matches, _ := filepath.Glob(filepath.Join(appData, "npm-9router-*", "node_modules", "9router", "app", ".next-cli-build", "server", "chunks", "*.js"))
	needle := []byte(defaultAntigravityClientID + `",clientSecret:"`)
	for _, p := range matches {
		info, err := os.Lstat(p)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 4<<20 {
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil || len(data) > 4<<20 {
			continue
		}
		idx := bytes.Index(data, needle)
		if idx < 0 {
			continue
		}
		rest := data[idx+len(needle):]
		end := bytes.IndexByte(rest, '"')
		if end > 0 && end < 128 {
			sec := strings.TrimSpace(string(rest[:end]))
			if strings.HasPrefix(sec, "GOCSPX-") {
				return sec
			}
		}
	}
	return ""
}

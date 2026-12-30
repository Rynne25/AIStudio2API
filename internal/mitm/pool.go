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
	"regexp"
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
	poolConfigFileName   = "antigravity-pool-config.json"
	poolAccountsFileName = "antigravity-pool-accounts.json"
	poolStateFileName    = "antigravity-pool-state.json"

	defaultPoolMaxRetries     = 3
	defaultPool429Cooldown    = 60 * time.Second
	defaultPool403Cooldown    = 5 * time.Minute
	defaultPool5xxCooldown    = 15 * time.Second
	defaultPool401Cooldown    = 30 * time.Second
	defaultPoolRefreshSkew    = 2 * time.Minute
	defaultPoolRefreshTimeout = 15 * time.Second
	defaultPoolCheckTimeout   = 15 * time.Second
	defaultPoolCheckURL       = "https://cloudcode-pa.googleapis.com/v1internal:loadCodeAssist"
	defaultPoolCheckWorkers   = 4
	defaultOAuthTokenURL      = "https://oauth2.googleapis.com/token"
	defaultOAuthAuthURL       = "https://accounts.google.com/o/oauth2/v2/auth"
	defaultOAuthUserInfoURL   = "https://www.googleapis.com/oauth2/v2/userinfo"
	defaultAntigravityClient  = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	maxSQLiteImportRows = 5000
	maxJSONImportItems  = 5000
	maxSQLiteFileBytes  = 64 << 20
	maxSQLiteJSONBytes  = 2 << 20
	maxSQLiteQueryTime  = 10 * time.Second
	maxAccountFieldLen  = 256
	maxTokenFieldLen    = 4096

	// StrategyRoundRobin distributes requests evenly across healthy accounts.
	StrategyRoundRobin = "round_robin"
	// StrategyPriority prefers lower priority numbers first, skipping unhealthy accounts.
	StrategyPriority = "priority"
	// StrategyHighestQuota prefers accounts with the highest remaining quota percentage.
	StrategyHighestQuota = "highest_quota"
	// StrategyLeastUsed prefers accounts with the oldest lastUsedAt timestamp.
	StrategyLeastUsed = "least_used"
)

var (
	safeSQLIdentRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	safeAccountID  = regexp.MustCompile(`^[A-Za-z0-9._:@-]{1,128}$`)
)

// PoolConfig controls standalone native Antigravity upstream account rotation.
type PoolConfig struct {
	Enabled       bool   `json:"enabled"`
	Strategy      string `json:"strategy"`
	MaxRetries    int    `json:"maxRetries"`
	PersistTokens bool   `json:"persistTokens"`
	ClientID      string `json:"clientId,omitempty"`
	ClientSecret  string `json:"clientSecret,omitempty"`
}

// WithDefaults fills omitted PoolConfig fields with safe defaults.
func (c PoolConfig) WithDefaults() PoolConfig {
	switch strings.ToLower(strings.TrimSpace(c.Strategy)) {
	case StrategyPriority:
		c.Strategy = StrategyPriority
	case StrategyHighestQuota:
		c.Strategy = StrategyHighestQuota
	case StrategyLeastUsed:
		c.Strategy = StrategyLeastUsed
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
		c.ClientID = defaultAntigravityClient
	}
	return c
}

// PoolAccountInput adds or updates one account in AIStudio2API's standalone pool store.
type PoolAccountInput struct {
	ID           string `json:"id,omitempty"`
	Email        string `json:"email"`
	Name         string `json:"name,omitempty"`
	Priority     int    `json:"priority,omitempty"`
	Tier         string `json:"tier,omitempty"`
	ProjectID    string `json:"projectId,omitempty"`
	SourceActive *bool  `json:"sourceActive,omitempty"`
	RefreshToken string `json:"refreshToken"`
	AccessToken  string `json:"accessToken,omitempty"`
	ExpiresAt    string `json:"expiresAt,omitempty"`
}

// PoolImportResult summarizes a one-time JSON or SQLite import into the standalone store.
type PoolImportResult struct {
	Added   int `json:"added"`
	Updated int `json:"updated"`
	Skipped int `json:"skipped"`
	Total   int `json:"total"`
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
	ValidationURL   string            `json:"validationUrl,omitempty"`
	AppealURL       string            `json:"appealUrl,omitempty"`
	LastWarmupAt    string            `json:"lastWarmupAt,omitempty"`
	LastWarmupModel string            `json:"lastWarmupModel,omitempty"`
	Quota           *PoolQuotaSnapshot `json:"quota,omitempty"`
}

// PoolCheckResult summarizes a live refresh + upstream probe across pool accounts.
type PoolCheckResult struct {
	Checked  int `json:"checked"`
	Healthy  int `json:"healthy"`
	Disabled int `json:"disabled"`
	Errors   int `json:"errors"`
}

// PoolStatus summarizes the standalone Antigravity native rotation pool for the admin API/UI.
type PoolStatus struct {
	Config            PoolConfig        `json:"config"`
	TotalAccounts     int               `json:"totalAccounts"`
	HealthyAccounts   int               `json:"healthyAccounts"`
	CoolingAccounts   int               `json:"coolingAccounts"`
	DisabledCount     int               `json:"disabledCount"`
	HasOAuthSecret    bool              `json:"hasOAuthSecret"`
	OAuthLoginPending bool              `json:"oauthLoginPending,omitempty"`
	LastImportAt      string            `json:"lastImportAt,omitempty"`
	LastImportError   string            `json:"lastImportError,omitempty"`
	RotationsTotal    int64             `json:"rotationsTotal"`
	RetriesTotal      int64             `json:"retriesTotal"`
	Accounts          []PoolAccountView `json:"accounts"`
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
	disabled        bool
	disableReason   string
	validationBlock bool
	validationURL   string
	appealURL       string
	lastWarmupAt    time.Time
	lastWarmupModel string
	quota           *PoolQuotaSnapshot
	lastError       string
	lastErrorCode   int
	lastErrorAt     time.Time
	successCount    int64
	failureCount    int64
	globalCooldown  time.Time
	modelCooldowns  map[string]time.Time
}

type persistedPoolStore struct {
	Accounts []persistedStoredAccount `json:"accounts"`
}

type persistedStoredAccount struct {
	ID              string `json:"id"`
	Email           string `json:"email"`
	Name            string `json:"name,omitempty"`
	Priority        int    `json:"priority,omitempty"`
	Tier            string `json:"tier,omitempty"`
	ProjectID       string `json:"projectId,omitempty"`
	SourceActive    bool   `json:"sourceActive"`
	RefreshTokenEnc string `json:"refreshTokenEnc"`
	AccessTokenEnc  string `json:"accessTokenEnc,omitempty"`
	ExpiresAt       string `json:"expiresAt,omitempty"`
}

type persistedPoolState struct {
	Accounts map[string]persistedAccountState `json:"accounts"`
}

type persistedAccountState struct {
	Disabled        bool              `json:"disabled,omitempty"`
	DisableReason   string            `json:"disableReason,omitempty"`
	ValidationBlock bool              `json:"validationBlock,omitempty"`
	ValidationURL   string            `json:"validationUrl,omitempty"`
	AppealURL       string            `json:"appealUrl,omitempty"`
	LastWarmupAt    string            `json:"lastWarmupAt,omitempty"`
	LastWarmupModel string            `json:"lastWarmupModel,omitempty"`
	Quota           *PoolQuotaSnapshot `json:"quota,omitempty"`
	LastError      string            `json:"lastError,omitempty"`
	LastErrorCode  int               `json:"lastErrorCode,omitempty"`
	LastErrorAt    string            `json:"lastErrorAt,omitempty"`
	GlobalCooldown string            `json:"globalCooldown,omitempty"`
	ModelCooldowns map[string]string `json:"modelCooldowns,omitempty"`
	AccessTokenEnc string            `json:"accessTokenEnc,omitempty"`
	ExpiresAt      string            `json:"expiresAt,omitempty"`
}

// persistedPoolConfig stores non-secret fields plus DPAPI-encrypted user-supplied OAuth secret.
type persistedPoolConfig struct {
	Enabled         bool   `json:"enabled"`
	Strategy        string `json:"strategy"`
	MaxRetries      int    `json:"maxRetries"`
	PersistTokens   bool   `json:"persistTokens"`
	ClientID        string `json:"clientId,omitempty"`
	ClientSecretEnc string `json:"clientSecretEnc,omitempty"`
}

// AntigravityPool manages AIStudio2API's own DPAPI-encrypted Antigravity OAuth accounts,
// token refreshes, round-robin/priority selection, and per-model cooldown tracking.
type AntigravityPool struct {
	configMu sync.Mutex
	mu       sync.Mutex
	dir             string
	cfg             PoolConfig
	userSecret      string // explicitly configured by user (encrypted via DPAPI on disk)
	entries         []*poolEntry
	pendingState    map[string]persistedAccountState
	rrIndex         int
	lastImportAt    time.Time
	lastImportError string
	rotations       atomic.Int64
	retries         atomic.Int64

	oauthClient      *http.Client
	checkClient      *http.Client
	checkURL         string
	quotaModelsURL   string
	quotaSummaryURL  string
	warmupURL        string
	oauthTokenURL    string
	oauthAuthURL     string
	oauthUserInfoURL string
	now              func() time.Time

	refreshMu       sync.Mutex
	refreshInFlight map[string]*refreshCall

	oauthLoginMu sync.Mutex
	oauthLogin   *pendingOAuthLogin

	autoPing       PoolAutoPingConfig
	autoPingCancel context.CancelFunc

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

// NewAntigravityPool loads standalone pool config, encrypted accounts, and cooldown state from dir.
func NewAntigravityPool(dir string) (*AntigravityPool, error) {
	p := &AntigravityPool{
		dir:              dir,
		cfg:              PoolConfig{}.WithDefaults(),
		oauthClient: &http.Client{
			Timeout: defaultPoolRefreshTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		checkURL:         defaultPoolCheckURL,
		oauthTokenURL:    defaultOAuthTokenURL,
		oauthAuthURL:     defaultOAuthAuthURL,
		oauthUserInfoURL: defaultOAuthUserInfoURL,
		now:              time.Now,
		refreshInFlight:  make(map[string]*refreshCall),
	}
	if dir != "" {
		p.loadConfig()
		p.loadAccounts()
		p.loadState()
		p.syncInactiveDefaults()
		p.loadSchedule()
		p.startAutoPingLoop()
	}
	return p, nil
}

// Close cancels any pending OAuth login and debounce timer, then flushes current pool state to disk.
func (p *AntigravityPool) Close() {
	p.stopAutoPingLoop()
	p.CancelOAuthLogin()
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

func (p *AntigravityPool) accountsPath() string {
	return filepath.Join(p.dir, poolAccountsFileName)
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
		Strategy:      p.cfg.Strategy,
		MaxRetries:    p.cfg.MaxRetries,
		PersistTokens: p.cfg.PersistTokens,
		ClientID:      p.cfg.ClientID,
	}
	secret := p.userSecret
	p.mu.Unlock()

	if secret != "" {
		secBytes := []byte(secret)
		cipher, err := protectPoolBytes(secBytes)
		clear(secBytes)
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

func (p *AntigravityPool) loadAccounts() {
	var store persistedPoolStore
	if err := LoadJSONFile(p.accountsPath(), &store); err != nil || len(store.Accounts) == 0 {
		return
	}
	persistTokens := p.cfg.PersistTokens
	now := p.now()
	entries := make([]*poolEntry, 0, len(store.Accounts))
	for _, rec := range store.Accounts {
		if strings.TrimSpace(rec.RefreshTokenEnc) == "" {
			continue
		}
		cipher, err := base64.StdEncoding.DecodeString(rec.RefreshTokenEnc)
		if err != nil {
			slog.Warn("mitm pool: invalid refreshTokenEnc", "account", rec.ID, "error", err)
			continue
		}
		plain, err := unprotectPoolBytes(cipher)
		if err != nil {
			slog.Warn("mitm pool: decrypt refreshToken failed", "account", rec.ID, "error", err)
			continue
		}
		rt := strings.TrimSpace(string(plain))
		clear(plain)
		if rt == "" {
			continue
		}
		e := &poolEntry{
			id:           rec.ID,
			email:        rec.Email,
			name:         rec.Name,
			priority:     rec.Priority,
			tier:         rec.Tier,
			projectID:    rec.ProjectID,
			sourceActive: rec.SourceActive,
			refreshToken: rt,
		}
		if persistTokens && rec.AccessTokenEnc != "" {
			if atCipher, err := base64.StdEncoding.DecodeString(rec.AccessTokenEnc); err == nil {
				if atPlain, err := unprotectPoolBytes(atCipher); err == nil {
					if exp, err := time.Parse(time.RFC3339, rec.ExpiresAt); err == nil && exp.After(now) {
						e.accessToken = strings.TrimSpace(string(atPlain))
						e.expiresAt = exp
					}
					clear(atPlain)
				}
			}
		}
		entries = append(entries, e)
	}
	p.entries = entries
}

func (p *AntigravityPool) saveAccounts() error {
	if p.dir == "" {
		return nil
	}
	p.persistMu.Lock()
	defer p.persistMu.Unlock()

	type accountSnapshot struct {
		id           string
		email        string
		name         string
		priority     int
		tier         string
		projectID    string
		sourceActive bool
		refreshToken string
		accessToken  string
		expiresAt    time.Time
	}

	p.mu.Lock()
	persistTokens := p.cfg.PersistTokens
	now := p.now()
	snaps := make([]accountSnapshot, 0, len(p.entries))
	for _, e := range p.entries {
		if strings.TrimSpace(e.refreshToken) == "" {
			continue
		}
		snaps = append(snaps, accountSnapshot{
			id:           e.id,
			email:        e.email,
			name:         e.name,
			priority:     e.priority,
			tier:         e.tier,
			projectID:    e.projectID,
			sourceActive: e.sourceActive,
			refreshToken: e.refreshToken,
			accessToken:  e.accessToken,
			expiresAt:    e.expiresAt,
		})
	}
	p.mu.Unlock()

	out := persistedPoolStore{Accounts: make([]persistedStoredAccount, 0, len(snaps))}
	for _, s := range snaps {
		rtBytes := []byte(s.refreshToken)
		rtCipher, err := protectPoolBytes(rtBytes)
		clear(rtBytes)
		if err != nil {
			return fmt.Errorf("mitm pool: encrypt refresh token for %s: %w", s.email, err)
		}
		rec := persistedStoredAccount{
			ID:              s.id,
			Email:           s.email,
			Name:            s.name,
			Priority:        s.priority,
			Tier:            s.tier,
			ProjectID:       s.projectID,
			SourceActive:    s.sourceActive,
			RefreshTokenEnc: base64.StdEncoding.EncodeToString(rtCipher),
		}
		if persistTokens && s.accessToken != "" && s.expiresAt.After(now) {
			atBytes := []byte(s.accessToken)
			atCipher, atErr := protectPoolBytes(atBytes)
			clear(atBytes)
			if atErr == nil && len(atCipher) > 0 {
				rec.AccessTokenEnc = base64.StdEncoding.EncodeToString(atCipher)
				rec.ExpiresAt = s.expiresAt.UTC().Format(time.RFC3339)
			}
		}
		out.Accounts = append(out.Accounts, rec)
	}

	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return fmt.Errorf("mitm pool: marshal accounts: %w", err)
	}
	return writeFileAtomic(p.accountsPath(), append(data, '\n'), 0o600)
}

func (p *AntigravityPool) loadState() {
	var st persistedPoolState
	if err := LoadJSONFile(p.statePath(), &st); err != nil || len(st.Accounts) == 0 {
		return
	}
	now := p.now()
	p.mu.Lock()
	defer p.mu.Unlock()
	persistTokens := p.cfg.PersistTokens
	byID := make(map[string]*poolEntry, len(p.entries))
	for _, e := range p.entries {
		byID[e.id] = e
	}
	for id, saved := range st.Accounts {
		if e, ok := byID[id]; ok {
			p.applySavedStateLocked(e, saved, now, persistTokens)
			continue
		}
		if p.pendingState == nil {
			p.pendingState = make(map[string]persistedAccountState)
		}
		p.pendingState[id] = saved
	}
}

func (p *AntigravityPool) applySavedStateLocked(e *poolEntry, saved persistedAccountState, now time.Time, persistTokens bool) {
	e.disabled = saved.Disabled
	e.disableReason = saved.DisableReason
	e.validationBlock = saved.ValidationBlock
	e.validationURL = saved.ValidationURL
	e.appealURL = saved.AppealURL
	if saved.LastWarmupAt != "" {
		if t, err := time.Parse(time.RFC3339, saved.LastWarmupAt); err == nil {
			e.lastWarmupAt = t
		}
	}
	e.lastWarmupModel = saved.LastWarmupModel
	if saved.Quota != nil {
		qCopy := *saved.Quota
		e.quota = &qCopy
	}
	e.lastError = saved.LastError
	e.lastErrorCode = saved.LastErrorCode
	if saved.LastErrorAt != "" {
		if t, err := time.Parse(time.RFC3339, saved.LastErrorAt); err == nil {
			e.lastErrorAt = t
		}
	}
	if saved.GlobalCooldown != "" {
		if t, err := time.Parse(time.RFC3339, saved.GlobalCooldown); err == nil && t.After(now) {
			e.globalCooldown = t
		}
	}
	for m, rawUntil := range saved.ModelCooldowns {
		if t, err := time.Parse(time.RFC3339, rawUntil); err == nil && t.After(now) {
			if e.modelCooldowns == nil {
				e.modelCooldowns = make(map[string]time.Time)
			}
			e.modelCooldowns[m] = t
		}
	}
	if !persistTokens || saved.AccessTokenEnc == "" || saved.ExpiresAt == "" {
		return
	}
	exp, err := time.Parse(time.RFC3339, saved.ExpiresAt)
	if err != nil || !exp.After(now) {
		return
	}
	cipher, err := base64.StdEncoding.DecodeString(saved.AccessTokenEnc)
	if err != nil {
		return
	}
	plain, err := unprotectPoolBytes(cipher)
	if err != nil {
		return
	}
	if e.accessToken == "" || exp.After(e.expiresAt) {
		e.accessToken = strings.TrimSpace(string(plain))
		e.expiresAt = exp
	}
	clear(plain)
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
		saved.ValidationBlock = e.validationBlock
		saved.ValidationURL = e.validationURL
		saved.AppealURL = e.appealURL
		if !e.lastWarmupAt.IsZero() {
			saved.LastWarmupAt = e.lastWarmupAt.UTC().Format(time.RFC3339)
		}
		saved.LastWarmupModel = e.lastWarmupModel
		if e.quota != nil {
			qCopy := *e.quota
			saved.Quota = &qCopy
		}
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
			atBytes := []byte(e.accessToken)
			cipher, err := protectPoolBytes(atBytes)
			clear(atBytes)
			if err != nil {
				slog.Warn("mitm pool: DPAPI encrypt accessToken failed", "account", e.id, "error", err)
			} else if len(cipher) > 0 {
				saved.AccessTokenEnc = base64.StdEncoding.EncodeToString(cipher)
				saved.ExpiresAt = e.expiresAt.UTC().Format(time.RFC3339)
			}
		}
		if saved.Disabled || !e.sourceActive || saved.ValidationBlock || saved.ValidationURL != "" || saved.AppealURL != "" || saved.LastWarmupAt != "" || saved.Quota != nil || saved.GlobalCooldown != "" || len(saved.ModelCooldowns) > 0 || saved.LastError != "" || saved.AccessTokenEnc != "" {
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

// Enabled reports whether standalone native account rotation is turned on.
func (p *AntigravityPool) Enabled() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg.Enabled
}

// HasOAuthSecret reports whether an OAuth client secret is currently available.
func (p *AntigravityPool) HasOAuthSecret() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.resolveClientSecretLocked() != ""
}

// SetOAuthClientSecret stores an explicit OAuth client secret in memory only (not written to disk).
func (p *AntigravityPool) SetOAuthClientSecret(secret string) {
	p.mu.Lock()
	p.userSecret = strings.TrimSpace(secret)
	p.mu.Unlock()
}

// UpdateConfig validates and persists updated pool settings.
func (p *AntigravityPool) UpdateConfig(next PoolConfig) (PoolStatus, error) {
	nextSecret := strings.TrimSpace(next.ClientSecret)
	next.ClientSecret = ""
	next = next.WithDefaults()

	p.configMu.Lock()
	defer p.configMu.Unlock()

	p.mu.Lock()
	prevCfg := p.cfg
	prevSecret := p.userSecret
	p.cfg = next
	if nextSecret != "" {
		p.userSecret = nextSecret
	}
	p.mu.Unlock()

	if err := p.saveConfig(); err != nil {
		p.mu.Lock()
		p.cfg = prevCfg
		p.userSecret = prevSecret
		p.mu.Unlock()
		return p.Status(), err
	}
	if prevCfg.PersistTokens && !next.PersistTokens {
		if err := p.saveAccounts(); err != nil {
			return p.Status(), fmt.Errorf("mitm pool: scrub cached tokens from accounts store: %w", err)
		}
		if err := p.persistNow(); err != nil {
			return p.Status(), fmt.Errorf("mitm pool: scrub cached tokens from state store: %w", err)
		}
	}
	return p.Status(), nil
}

// Status returns a redacted snapshot of the pool for admin API/UI responses.
func (p *AntigravityPool) Status() PoolStatus {
	p.oauthLoginMu.Lock()
	loginPending := p.oauthLogin != nil
	p.oauthLoginMu.Unlock()

	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	cfg := p.cfg
	hasSecret := p.resolveClientSecretLocked() != ""
	cfg.ClientSecret = ""

	st := PoolStatus{
		Config:            cfg,
		TotalAccounts:     len(p.entries),
		HasOAuthSecret:    hasSecret,
		OAuthLoginPending: loginPending,
		RotationsTotal:    p.rotations.Load(),
		RetriesTotal:      p.retries.Load(),
		LastImportError:   p.lastImportError,
		Accounts:          make([]PoolAccountView, 0, len(p.entries)),
	}
	if !p.lastImportAt.IsZero() {
		st.LastImportAt = p.lastImportAt.UTC().Format(time.RFC3339)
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
			ValidationURL:   e.validationURL,
			AppealURL:       e.appealURL,
			LastWarmupModel: e.lastWarmupModel,
		}
		if !e.lastWarmupAt.IsZero() {
			v.LastWarmupAt = e.lastWarmupAt.UTC().Format(time.RFC3339)
		}
		if e.quota != nil {
			qCopy := *e.quota
			v.Quota = &qCopy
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

// resolveClientSecretLocked checks user-supplied secret and environment variable.
func (p *AntigravityPool) resolveClientSecretLocked() string {
	if s := strings.TrimSpace(p.userSecret); s != "" {
		return s
	}
	return strings.TrimSpace(os.Getenv("ANTIGRAVITY_OAUTH_CLIENT_SECRET"))
}

// AddOrUpdateAccount inserts or updates a single account in AIStudio2API's standalone encrypted store.
func (p *AntigravityPool) AddOrUpdateAccount(in PoolAccountInput) (PoolStatus, error) {
	if _, err := p.upsertInputs([]PoolAccountInput{in}); err != nil {
		return p.Status(), err
	}
	return p.Status(), nil
}

// ImportAccountsJSON parses a JSON array or {"accounts":[...]} object and imports into the standalone store.
func (p *AntigravityPool) ImportAccountsJSON(raw []byte) (PoolImportResult, error) {
	inputs, err := parseAccountInputsJSON(raw)
	if err != nil {
		p.setImportError(err)
		return PoolImportResult{}, err
	}
	if len(inputs) == 0 {
		err := errors.New("mitm pool: no accounts found in JSON")
		p.setImportError(err)
		return PoolImportResult{}, err
	}
	return p.upsertInputs(inputs)
}

// ImportAccountsFromSQLite performs a one-time read-only import from a user-selected local SQLite file
// into AIStudio2API's own DPAPI-encrypted store. No ongoing link to the SQLite file is kept.
func (p *AntigravityPool) ImportAccountsFromSQLite(dbPath string) (PoolImportResult, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		err := errors.New("mitm pool: SQLite file path is required")
		p.setImportError(err)
		return PoolImportResult{}, err
	}
	resolvedPath, err := validateSQLiteSourcePath(dbPath)
	if err != nil {
		p.setImportError(err)
		return PoolImportResult{}, err
	}

	dsn := buildSQLiteReadOnlyURI(resolvedPath)
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		err = errors.New("mitm pool: failed to open SQLite file")
		p.setImportError(err)
		return PoolImportResult{}, err
	}
	defer db.Close()

	qctx, cancel := context.WithTimeout(context.Background(), maxSQLiteQueryTime)
	defer cancel()

	inputs, skipped, err := readAccountsFromGenericSQLite(qctx, db)
	if err != nil {
		p.setImportError(err)
		return PoolImportResult{}, err
	}
	if len(inputs) == 0 {
		err := errors.New("mitm pool: no Antigravity accounts with refreshToken found in SQLite file")
		p.setImportError(err)
		return PoolImportResult{}, err
	}
	res, err := p.upsertInputs(inputs)
	res.Skipped += skipped
	return res, err
}

func readAccountsFromGenericSQLite(ctx context.Context, db *sql.DB) ([]PoolAccountInput, int, error) {
	tables, err := listSQLiteTables(ctx, db)
	if err != nil {
		return nil, 0, fmt.Errorf("mitm pool: list sqlite tables: %w", err)
	}
	for _, tbl := range tables {
		if !safeSQLIdentRe.MatchString(tbl) {
			continue
		}
		cols, err := listSQLiteColumns(ctx, db, tbl)
		if err != nil {
			continue
		}
		colSet := make(map[string]bool, len(cols))
		for _, c := range cols {
			colSet[strings.ToLower(c)] = c != ""
		}
		// Layout A: table with JSON "data" column and optional "provider" filter.
		if colSet["data"] && (colSet["email"] || colSet["id"]) {
			inputs, skipped, ok, qErr := queryJSONDataTable(ctx, db, tbl, colSet)
			if qErr != nil {
				return nil, 0, qErr
			}
			if ok {
				return inputs, skipped, nil
			}
		}
		// Layout B: flat accounts table with refresh_token / refreshToken column.
		if colSet["refreshtoken"] || colSet["refresh_token"] {
			inputs, skipped, ok, qErr := queryFlatAccountsTable(ctx, db, tbl, cols)
			if qErr != nil {
				return nil, 0, qErr
			}
			if ok {
				return inputs, skipped, nil
			}
		}
	}
	return nil, 0, errors.New("mitm pool: SQLite file does not contain a supported accounts table")
}

func listSQLiteTables(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' ORDER BY name ASC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err == nil && name != "" {
			out = append(out, name)
		}
	}
	return out, rows.Err()
}

func listSQLiteColumns(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	if !safeSQLIdentRe.MatchString(table) {
		return nil, errors.New("invalid SQLite table identifier")
	}
	rows, err := db.QueryContext(ctx, `PRAGMA table_info("`+table+`")`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var cols []string
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			cols = append(cols, name)
		}
	}
	return cols, rows.Err()
}

func queryJSONDataTable(ctx context.Context, db *sql.DB, table string, colSet map[string]bool) ([]PoolAccountInput, int, bool, error) {
	if !safeSQLIdentRe.MatchString(table) {
		return nil, 0, false, errors.New("invalid SQLite table identifier")
	}
	idExpr := `''`
	if colSet["id"] {
		idExpr = `COALESCE("id", '')`
	}
	nameExpr := `''`
	if colSet["name"] {
		nameExpr = `COALESCE("name", '')`
	}
	emailExpr := `''`
	if colSet["email"] {
		emailExpr = `COALESCE("email", '')`
	}
	prioExpr := `0`
	if colSet["priority"] {
		prioExpr = `COALESCE("priority", 0)`
	}
	activeExpr := `1`
	if colSet["isactive"] {
		activeExpr = `COALESCE("isActive", 0)`
	}
	whereClause := ""
	if colSet["provider"] {
		whereClause = ` WHERE lower(COALESCE("provider", '')) = 'antigravity'`
	}
	q := fmt.Sprintf(`SELECT %s, %s, %s, %s, %s, COALESCE("data", '{}') FROM "%s"%s LIMIT %d`,
		idExpr, nameExpr, emailExpr, prioExpr, activeExpr, table, whereClause, maxSQLiteImportRows)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, 0, false, fmt.Errorf("mitm pool: query %s: %w", table, err)
	}
	defer rows.Close()

	var (
		out     []PoolAccountInput
		skipped int
		sawAny  bool
	)
	for rows.Next() {
		sawAny = true
		var id, name, email, rawData string
		var priority, activeInt int
		if err := rows.Scan(&id, &name, &email, &priority, &activeInt, &rawData); err != nil {
			skipped++
			continue
		}
		if len(rawData) > maxSQLiteJSONBytes {
			skipped++
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(rawData), &data); err != nil {
			skipped++
			continue
		}
		rt := firstStringField(data, "refreshToken", "refresh_token")
		if rt == "" {
			skipped++
			continue
		}
		active := activeInt != 0
		in := PoolAccountInput{
			ID:           id,
			Name:         name,
			Email:        email,
			Priority:     priority,
			SourceActive: &active,
			RefreshToken: rt,
			AccessToken:  firstStringField(data, "accessToken", "access_token"),
			ProjectID:    firstStringField(data, "projectId", "project_id"),
			ExpiresAt:    firstStringField(data, "expiresAt", "expires_at"),
			Tier:         extractNestedTier(data),
		}
		out = append(out, in)
	}
	if err := rows.Err(); err != nil {
		return nil, skipped, false, err
	}
	return out, skipped, sawAny || len(out) > 0 || colSet["provider"], nil
}

func queryFlatAccountsTable(ctx context.Context, db *sql.DB, table string, cols []string) ([]PoolAccountInput, int, bool, error) {
	if !safeSQLIdentRe.MatchString(table) {
		return nil, 0, false, errors.New("invalid SQLite table identifier")
	}
	colMap := make(map[string]string, len(cols))
	for _, c := range cols {
		colMap[strings.ToLower(c)] = c
	}
	pickCol := func(names ...string) string {
		for _, n := range names {
			if actual, ok := colMap[strings.ToLower(n)]; ok && safeSQLIdentRe.MatchString(actual) {
				return `COALESCE("` + actual + `", '')`
			}
		}
		return `''`
	}
	pickInt := func(names ...string) string {
		for _, n := range names {
			if actual, ok := colMap[strings.ToLower(n)]; ok && safeSQLIdentRe.MatchString(actual) {
				return `COALESCE("` + actual + `", 0)`
			}
		}
		return `0`
	}
	q := fmt.Sprintf(`SELECT %s, %s, %s, %s, %s, %s, %s, %s, %s, %s FROM "%s" LIMIT %d`,
		pickCol("id"),
		pickCol("name"),
		pickCol("email"),
		pickInt("priority"),
		pickInt("isActive", "is_active", "active"),
		pickCol("refreshToken", "refresh_token"),
		pickCol("accessToken", "access_token"),
		pickCol("projectId", "project_id"),
		pickCol("tier"),
		pickCol("expiresAt", "expires_at"),
		table,
		maxSQLiteImportRows,
	)
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, 0, false, fmt.Errorf("mitm pool: query %s: %w", table, err)
	}
	defer rows.Close()

	var (
		out     []PoolAccountInput
		skipped int
	)
	for rows.Next() {
		var id, name, email, rt, at, proj, tier, exp string
		var prio, activeInt int
		if err := rows.Scan(&id, &name, &email, &prio, &activeInt, &rt, &at, &proj, &tier, &exp); err != nil {
			skipped++
			continue
		}
		if strings.TrimSpace(rt) == "" {
			skipped++
			continue
		}
		active := activeInt != 0
		out = append(out, PoolAccountInput{
			ID:           id,
			Name:         name,
			Email:        email,
			Priority:     prio,
			SourceActive: &active,
			RefreshToken: rt,
			AccessToken:  at,
			ProjectID:    proj,
			Tier:         tier,
			ExpiresAt:    exp,
		})
	}
	return out, skipped, len(out) > 0, rows.Err()
}

func parseAccountInputsJSON(raw []byte) ([]PoolAccountInput, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("mitm pool: empty JSON payload")
	}
	var items []map[string]any
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("mitm pool: invalid JSON array: %w", err)
		}
	} else {
		var obj map[string]any
		if err := json.Unmarshal(trimmed, &obj); err != nil {
			return nil, fmt.Errorf("mitm pool: invalid JSON object: %w", err)
		}
		if arr, ok := obj["accounts"].([]any); ok {
			for _, v := range arr {
				if m, ok := v.(map[string]any); ok {
					items = append(items, m)
				}
			}
		} else {
			items = append(items, obj)
		}
	}

	if len(items) > maxJSONImportItems {
		return nil, fmt.Errorf("mitm pool: too many accounts in JSON (max %d)", maxJSONImportItems)
	}
	out := make([]PoolAccountInput, 0, len(items))
	for _, m := range items {
		rt := trimMax(firstStringField(m, "refreshToken", "refresh_token"), maxTokenFieldLen)
		if rt == "" {
			continue
		}
		var activePtr *bool
		if b, ok := m["sourceActive"].(bool); ok {
			v := b
			activePtr = &v
		} else if b, ok := m["isActive"].(bool); ok {
			v := b
			activePtr = &v
		}
		prio := 0
		if n, ok := m["priority"].(float64); ok {
			prio = int(n)
		}
		out = append(out, PoolAccountInput{
			ID:           trimMax(firstStringField(m, "id"), 128),
			Email:        trimMax(firstStringField(m, "email"), maxAccountFieldLen),
			Name:         trimMax(firstStringField(m, "name", "displayName"), maxAccountFieldLen),
			Priority:     prio,
			Tier:         trimMax(extractNestedTier(m), 64),
			ProjectID:    trimMax(firstStringField(m, "projectId", "project_id"), maxAccountFieldLen),
			SourceActive: activePtr,
			RefreshToken: rt,
			AccessToken:  trimMax(firstStringField(m, "accessToken", "access_token"), maxTokenFieldLen),
			ExpiresAt:    trimMax(firstStringField(m, "expiresAt", "expires_at"), 64),
		})
	}
	return out, nil
}

func firstStringField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

func extractNestedTier(m map[string]any) string {
	if s := firstStringField(m, "tier"); s != "" {
		return s
	}
	if sub, ok := m["providerSpecificData"].(map[string]any); ok {
		return firstStringField(sub, "tier", "plan")
	}
	if sub, ok := m["meta"].(map[string]any); ok {
		return firstStringField(sub, "tier", "plan")
	}
	return ""
}

func (p *AntigravityPool) upsertInputs(inputs []PoolAccountInput) (PoolImportResult, error) {
	res := PoolImportResult{}
	now := p.now()

	p.mu.Lock()
	byID := make(map[string]*poolEntry, len(p.entries))
	byEmail := make(map[string]*poolEntry, len(p.entries))
	for _, e := range p.entries {
		byID[e.id] = e
		if em := strings.ToLower(strings.TrimSpace(e.email)); em != "" {
			byEmail[em] = e
		}
	}

	for _, in := range inputs {
		rt := trimMax(in.RefreshToken, maxTokenFieldLen)
		if rt == "" {
			res.Skipped++
			continue
		}
		email := trimMax(in.Email, maxAccountFieldLen)
		name := trimMax(in.Name, maxAccountFieldLen)
		tier := trimMax(in.Tier, 64)
		projectID := trimMax(in.ProjectID, maxAccountFieldLen)
		accessToken := trimMax(in.AccessToken, maxTokenFieldLen)
		id := strings.TrimSpace(in.ID)
		if id != "" && !safeAccountID.MatchString(id) {
			id = "ag-" + sanitizeModelID(strings.ToLower(id))
		}
		if id == "" {
			if email != "" {
				id = "ag-" + sanitizeModelID(strings.ToLower(email))
			} else {
				id = fmt.Sprintf("ag-%d", now.UnixNano())
			}
		}
		var exp time.Time
		if s := strings.TrimSpace(in.ExpiresAt); s != "" {
			if t, err := time.Parse(time.RFC3339, s); err == nil {
				exp = t
			}
		}

		existing := byID[id]
		if existing == nil && email != "" {
			existing = byEmail[strings.ToLower(email)]
		}
		if existing != nil {
			sameRT := existing.refreshToken == rt
			existing.refreshToken = rt
			if email != "" {
				existing.email = email
			}
			if name != "" {
				existing.name = name
			}
			if in.Priority != 0 {
				existing.priority = in.Priority
			}
			if tier != "" {
				existing.tier = tier
			}
			if projectID != "" {
				existing.projectID = projectID
			}
		if in.SourceActive != nil {
			existing.sourceActive = *in.SourceActive
			if !*in.SourceActive && !existing.disabled {
				existing.disabled = true
				existing.disableReason = "source_inactive"
			}
		}
			if accessToken != "" && (!sameRT || exp.After(existing.expiresAt)) {
				existing.accessToken = accessToken
				existing.expiresAt = exp
			} else if !sameRT {
				existing.accessToken = ""
				existing.expiresAt = time.Time{}
			}
		if !sameRT {
				existing.disabled = false
				existing.disableReason = ""
				if in.SourceActive != nil && !*in.SourceActive {
					existing.disabled = true
					existing.disableReason = "source_inactive"
				}
				existing.validationBlock = false
				existing.lastError = ""
				existing.lastErrorCode = 0
				existing.globalCooldown = time.Time{}
				existing.modelCooldowns = nil
			}
			res.Updated++
			continue
		}

		active := true
		if in.SourceActive != nil {
			active = *in.SourceActive
		}
		entry := &poolEntry{
			id:           id,
			email:        email,
			name:         name,
			priority:     in.Priority,
			tier:         tier,
			projectID:    projectID,
			sourceActive: active,
			disabled:     !active,
			refreshToken: rt,
			accessToken:  accessToken,
			expiresAt:    exp,
		}
		if !active {
			entry.disableReason = "source_inactive"
		}
		if p.pendingState != nil {
			if saved, ok := p.pendingState[entry.id]; ok {
		p.applySavedStateLocked(entry, saved, now, p.cfg.PersistTokens)
		delete(p.pendingState, entry.id)
	}
		}
		p.entries = append(p.entries, entry)
		byID[entry.id] = entry
		if em := strings.ToLower(entry.email); em != "" {
			byEmail[em] = entry
		}
		res.Added++
	}
	res.Total = len(p.entries)
	p.lastImportAt = now
	p.lastImportError = ""
	p.mu.Unlock()

	if err := p.saveAccounts(); err != nil {
		p.setImportError(err)
		return res, err
	}
	p.schedulePersist()
	return res, nil
}

// RemoveAccount deletes one account from AIStudio2API's standalone pool store.
func (p *AntigravityPool) RemoveAccount(id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, nil
	}
	p.mu.Lock()
	idx := -1
	for i, e := range p.entries {
		if e.id == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.mu.Unlock()
		return false, nil
	}
	p.entries = append(p.entries[:idx], p.entries[idx+1:]...)
	if p.rrIndex >= len(p.entries) {
		p.rrIndex = 0
	}
	delete(p.pendingState, id)
	p.mu.Unlock()

	if err := p.saveAccounts(); err != nil {
		return true, fmt.Errorf("mitm pool: persist removal: %w", err)
	}
	p.schedulePersist()
	return true, nil
}

func (p *AntigravityPool) setImportError(err error) {
	p.mu.Lock()
	if err != nil {
		p.lastImportError = truncatePoolError(err.Error())
	} else {
		p.lastImportError = ""
	}
	p.mu.Unlock()
}

func buildSQLiteReadOnlyURI(dbPath string) string {
	slashPath := filepath.ToSlash(dbPath)
	if len(slashPath) >= 2 && slashPath[1] == ':' && ((slashPath[0] >= 'A' && slashPath[0] <= 'Z') || (slashPath[0] >= 'a' && slashPath[0] <= 'z')) {
		slashPath = "/" + slashPath
	}
	u := url.URL{
		Scheme:   "file",
		Path:     slashPath,
		RawQuery: "mode=ro&immutable=1",
	}
	return u.String()
}

func validateSQLiteSourcePath(dbPath string) (string, error) {
	if strings.HasPrefix(dbPath, `\\`) || strings.HasPrefix(dbPath, "//") {
		return "", errors.New("mitm pool: network/UNC SQLite paths are not allowed")
	}
	absPath, err := filepath.Abs(filepath.Clean(dbPath))
	if err != nil {
		return "", errors.New("mitm pool: invalid SQLite path")
	}
	if strings.HasPrefix(absPath, `\\`) || strings.HasPrefix(absPath, "//") {
		return "", errors.New("mitm pool: network/UNC SQLite paths are not allowed")
	}
	ext := strings.ToLower(filepath.Ext(absPath))
	if ext != ".sqlite" && ext != ".sqlite3" && ext != ".db" {
		return "", fmt.Errorf("mitm pool: SQLite path must end with .sqlite, .sqlite3, or .db (got %q)", ext)
	}
	linfo, err := os.Lstat(absPath)
	if err != nil {
		return "", errors.New("mitm pool: SQLite file does not exist or cannot be accessed")
	}
	if !linfo.Mode().IsRegular() {
		return "", errors.New("mitm pool: SQLite path must be a regular local file")
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return "", errors.New("mitm pool: cannot resolve SQLite file path")
	}
	if strings.HasPrefix(resolved, `\\`) || strings.HasPrefix(resolved, "//") {
		return "", errors.New("mitm pool: network/UNC SQLite targets are not allowed")
	}
	rinfo, err := os.Stat(resolved)
	if err != nil || !rinfo.Mode().IsRegular() {
		return "", errors.New("mitm pool: SQLite target must be a regular local file")
	}
	if rinfo.Size() > maxSQLiteFileBytes {
		return "", fmt.Errorf("mitm pool: SQLite file exceeds maximum size (%d MiB)", maxSQLiteFileBytes>>20)
	}
	return resolved, nil
}

// ResetAccount clears cooldowns, disable flag, and last error for one account ID (or all when id == "").
func (p *AntigravityPool) ResetAccount(id string) int {
	target := strings.TrimSpace(id)
	count := 0
	p.mu.Lock()
	for _, e := range p.entries {
		if target != "" && e.id != target {
			continue
		}
		e.disabled = false
		e.disableReason = ""
		e.validationBlock = false
		e.validationURL = ""
		e.appealURL = ""
		e.lastError = ""
		e.lastErrorCode = 0
		e.lastErrorAt = time.Time{}
		e.globalCooldown = time.Time{}
		e.modelCooldowns = nil
		count++
	}
	p.mu.Unlock()
	if count > 0 {
		p.schedulePersist()
	}
	return count
}

// SetAccountDisabled manually disables or re-enables an account in the rotation pool.
func (p *AntigravityPool) SetAccountDisabled(id string, disabled bool) bool {
	target := strings.TrimSpace(id)
	if target == "" {
		return false
	}
	found := false
	p.mu.Lock()
	for _, e := range p.entries {
		if e.id == target {
			e.disabled = disabled
			if disabled {
				e.disableReason = "manual"
			} else {
				e.disableReason = ""
				e.validationBlock = false
				e.globalCooldown = time.Time{}
				e.modelCooldowns = nil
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

// SetCheckClient overrides the HTTP client used by CheckAccounts (e.g. direct upstream DNS transport).
func (p *AntigravityPool) SetCheckClient(client *http.Client) {
	p.mu.Lock()
	p.checkClient = client
	p.mu.Unlock()
}

// CheckAccounts refreshes and probes one account (when id != "") or all accounts against loadCodeAssist.
func (p *AntigravityPool) CheckAccounts(ctx context.Context, id string) (PoolCheckResult, error) {
	targetID := strings.TrimSpace(id)
	p.mu.Lock()
	if p.resolveClientSecretLocked() == "" {
		p.mu.Unlock()
		return PoolCheckResult{}, errors.New("mitm pool: OAuth client secret not configured (set ANTIGRAVITY_OAUTH_CLIENT_SECRET or configure in Pool settings)")
	}
	var targets []*poolEntry
	for _, e := range p.entries {
		if targetID != "" && e.id != targetID {
			continue
		}
		targets = append(targets, e)
	}
	client := p.checkClient
	if client == nil {
		client = p.oauthClient
	}
	checkURL := p.checkURL
	if checkURL == "" {
		checkURL = defaultPoolCheckURL
	}
	p.mu.Unlock()

	if targetID != "" && len(targets) == 0 {
		return PoolCheckResult{}, fmt.Errorf("mitm pool: account %q not found", targetID)
	}
	if len(targets) == 0 {
		return PoolCheckResult{}, nil
	}

	var (
		mu  sync.Mutex
		res PoolCheckResult
		wg  sync.WaitGroup
	)
	sem := make(chan struct{}, defaultPoolCheckWorkers)
	for _, entry := range targets {
		select {
		case <-ctx.Done():
			wg.Wait()
			return res, ctx.Err()
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(e *poolEntry) {
			defer wg.Done()
			defer func() { <-sem }()
			status := p.checkSingleAccount(ctx, client, checkURL, e)
			mu.Lock()
			res.Checked++
			switch status {
			case "healthy":
				res.Healthy++
			case "disabled":
				res.Disabled++
			default:
				res.Errors++
			}
			mu.Unlock()
		}(entry)
	}
	wg.Wait()
	p.schedulePersist()
	return res, nil
}

func (p *AntigravityPool) checkSingleAccount(ctx context.Context, client *http.Client, checkURL string, entry *poolEntry) string {
	tok, err := p.ensureToken(ctx, entry, true)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "invalid_grant") {
			p.mu.Lock()
			entry.disabled = true
			entry.disableReason = "invalid_grant"
			entry.lastError = truncatePoolError(err.Error())
			entry.lastErrorAt = p.now()
			p.mu.Unlock()
			return "disabled"
		}
		p.mu.Lock()
		entry.lastError = truncatePoolError(err.Error())
		entry.lastErrorAt = p.now()
		p.mu.Unlock()
		return "error"
	}

	cctx, cancel := context.WithTimeout(ctx, defaultPoolCheckTimeout)
	defer cancel()
	payload := `{"metadata":{"ideType":"ANTIGRAVITY"}}`
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, checkURL, strings.NewReader(payload))
	if err != nil {
		return "error"
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "antigravity/1.0")

	resp, err := client.Do(req)
	if err != nil {
		p.mu.Lock()
		entry.failureCount++
		entry.lastError = truncatePoolError(err.Error())
		entry.lastErrorCode = 0
		entry.lastErrorAt = p.now()
		p.mu.Unlock()
		return "error"
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	now := p.now()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		proj, tierID := extractLoadCodeAssistMeta(body)
		p.mu.Lock()
		entry.disabled = false
		entry.disableReason = ""
		entry.validationBlock = false
		entry.validationURL = ""
		entry.appealURL = ""
		entry.lastError = ""
		entry.lastErrorCode = 0
		entry.lastErrorAt = time.Time{}
		entry.globalCooldown = time.Time{}
		entry.modelCooldowns = nil
		entry.successCount++
		entry.lastUsedAt = now
		if proj != "" {
			entry.projectID = proj
		}
		if tierID != "" {
			entry.tier = tierID
		}
		finalProj := entry.projectID
		p.mu.Unlock()
		// Best-effort quota fetch after healthy loadCodeAssist check.
		snap := p.fetchAccountQuota(ctx, client, tok, finalProj)
		if len(snap.Groups) > 0 || snap.Error != "" {
			p.mu.Lock()
			entry.quota = &snap
			p.mu.Unlock()
		}
		return "healthy"
	}

	info := parseGoogleErrorInfo(body, resp.StatusCode)
	p.mu.Lock()
	entry.failureCount++
	entry.lastError = truncatePoolError(info.Message)
	entry.lastErrorCode = resp.StatusCode
	entry.lastErrorAt = now
	if info.ValidationURL != "" {
		entry.validationURL = info.ValidationURL
	}
	if info.AppealURL != "" {
		entry.appealURL = info.AppealURL
	}
	status := "error"
	switch resp.StatusCode {
	case http.StatusForbidden:
		if info.IsVerify {
			entry.disabled = true
			entry.validationBlock = true
			entry.disableReason = "validation_blocked"
			status = "disabled"
		} else if info.IsToS {
			entry.disabled = true
			entry.disableReason = "tos_disabled"
			status = "disabled"
		}
	case http.StatusUnauthorized:
		entry.disabled = true
		entry.disableReason = "unauthorized"
		status = "disabled"
	}
	p.mu.Unlock()
	return status
}

func extractGoogleErrorMessage(body []byte, statusCode int) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && strings.TrimSpace(parsed.Error.Message) != "" {
		return fmt.Sprintf("HTTP %d: %s", statusCode, strings.TrimSpace(parsed.Error.Message))
	}
	return fmt.Sprintf("HTTP %d", statusCode)
}

// Acquire picks the next eligible account for model (excluding IDs already attempted in this request)
// and ensures a valid access token (refreshing via Google OAuth if expired).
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
		if e.disabled || e.validationBlock {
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
	if p.cfg.Strategy == StrategyHighestQuota {
		idxs := make([]int, n)
		for i := range idxs {
			idxs[i] = i
		}
		quotaScore := func(e *poolEntry) float64 {
			if e.quota == nil || len(e.quota.Groups) == 0 {
				return -1
			}
			if modelKey != "" {
				for _, g := range e.quota.Groups {
					if strings.EqualFold(g.Key, modelKey) || strings.Contains(strings.ToLower(g.Key), modelKey) {
						return g.RemainingPercentage
					}
				}
			}
			return e.quota.MinRemaining
		}
		sort.SliceStable(idxs, func(i, j int) bool {
			si, sj := quotaScore(p.entries[idxs[i]]), quotaScore(p.entries[idxs[j]])
			if si != sj {
				return si > sj
			}
			return p.entries[idxs[i]].priority < p.entries[idxs[j]].priority
		})
		for _, idx := range idxs {
			if isEligible(p.entries[idx]) {
				return p.entries[idx], nil
			}
		}
		return nil, errors.New("mitm pool: no eligible healthy accounts available")
	}

	if p.cfg.Strategy == StrategyLeastUsed {
		idxs := make([]int, n)
		for i := range idxs {
			idxs[i] = i
		}
		sort.SliceStable(idxs, func(i, j int) bool {
			ti, tj := p.entries[idxs[i]].lastUsedAt, p.entries[idxs[j]].lastUsedAt
			if !ti.Equal(tj) {
				return ti.Before(tj)
			}
			return p.entries[idxs[i]].priority < p.entries[idxs[j]].priority
		})
		for _, idx := range idxs {
			if isEligible(p.entries[idx]) {
				return p.entries[idx], nil
			}
		}
		return nil, errors.New("mitm pool: no eligible healthy accounts available")
	}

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

	start := p.rrIndex % n
	for offset := 0; offset < n; offset++ {
		idx := (start + offset) % n
		if isEligible(p.entries[idx]) {
			p.rrIndex = (idx + 1) % n
			return p.entries[idx], nil
		}
	}
	return nil, errors.New("mitm pool: all accounts are cooling down or disabled")
}

// ReportRetry increments the retry/failover counter for admin observability.
func (p *AntigravityPool) ReportRetry() {
	p.retries.Add(1)
}

// ReportSuccess records a healthy upstream call and clears stale errors on the account.
func (p *AntigravityPool) ReportSuccess(id, model string) {
	modelKey := strings.ToLower(strings.TrimSpace(model))
	p.mu.Lock()
	for _, e := range p.entries {
		if e.id == id {
			e.successCount++
			e.lastError = ""
			e.lastErrorCode = 0
			e.validationBlock = false
			if modelKey != "" && e.modelCooldowns != nil {
				delete(e.modelCooldowns, modelKey)
			}
			break
		}
	}
	p.mu.Unlock()
}

// ReportFailure classifies an upstream HTTP failure into per-model cooldown, global cooldown, or disable.
func (p *AntigravityPool) ReportFailure(id, model string, statusCode int, retryAfter time.Duration, msg string) {
	now := p.now()
	modelKey := strings.ToLower(strings.TrimSpace(model))
	shortMsg := truncatePoolError(msg)

	p.mu.Lock()
	for _, e := range p.entries {
		if e.id != id {
			continue
		}
		e.failureCount++
		e.lastError = shortMsg
		e.lastErrorCode = statusCode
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
				if strings.Contains(lower, "verify your account") || strings.Contains(lower, "validation_required") {
					e.validationBlock = true
					e.disableReason = "validation_required"
				} else if strings.Contains(lower, "terms of service") {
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
	var target *poolEntry
	for _, e := range p.entries {
		if e.id == entry.id {
			target = e
			break
		}
	}
	if target == nil {
		p.mu.Unlock()
		return "", errors.New("mitm pool: account removed during token refresh")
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
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && strings.TrimSpace(errBody.Error) != "" {
			return "", time.Time{}, fmt.Errorf("oauth refresh HTTP %d: %s", resp.StatusCode, truncatePoolError(errBody.Error))
		}
		return "", time.Time{}, fmt.Errorf("oauth refresh HTTP %d", resp.StatusCode)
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
		return "", time.Time{}, fmt.Errorf("oauth refresh %s", truncatePoolError(parsed.Error))
	}
	if strings.TrimSpace(parsed.AccessToken) == "" {
		return "", time.Time{}, errors.New("oauth refresh returned empty access_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	return parsed.AccessToken, p.now().Add(ttl), nil
}

// ParseRetryAfter parses an HTTP Retry-After header (seconds or HTTP-date).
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
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err != nil || obj == nil {
		return body
	}
	if _, exists := obj["project"]; !exists {
		return body
	}
	obj["project"] = projectID
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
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

func trimMax(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

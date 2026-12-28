package mitm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// AuthBypassLayers reports which Antigravity auth bypass layers are currently active.
type AuthBypassLayers struct {
	GoogleAccounts bool `json:"googleAccounts"`
	StateDB        bool `json:"stateDb"`
	Keyring        bool `json:"keyring"`
}

// AntigravityAuthBypassStatus describes whether a local antigravity-oauth-token file
// and companion bypass layers exist. Note: injected mock tokens only satisfy local
// format checks and do not grant real Google OAuth credentials.
type AntigravityAuthBypassStatus struct {
	Bypassed   bool             `json:"bypassed"`
	TokenPath  string           `json:"tokenPath"`
	Email      string           `json:"email,omitempty"`
	Method     string           `json:"method,omitempty"`
	UserScoped bool             `json:"userScoped"`
	Layers     AuthBypassLayers `json:"layers"`
}

// DefaultAntigravityDir resolves ~/.gemini/antigravity or %USERPROFILE%/.gemini/antigravity.
func DefaultAntigravityDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		if runtime.GOOS == "windows" {
			home = os.Getenv("USERPROFILE")
		} else {
			home = os.Getenv("HOME")
		}
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".gemini", "antigravity")
}

// DefaultAntigravityTokenPath returns the canonical path to antigravity-oauth-token.
func DefaultAntigravityTokenPath() string {
	dir := DefaultAntigravityDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "antigravity-oauth-token")
}

type oauthTokenPayload struct {
	Token struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token"`
		Expiry       string `json:"expiry"`
		ExpiresIn    int    `json:"expires_in"`
	} `json:"token"`
	AuthMethod   string `json:"auth_method"`
	Unified      bool   `json:"unified,omitempty"`
	IDTokenEmail string `json:"id_token_email"`
	IDToken      string `json:"id_token"`
	WriterID     string `json:"writer_id,omitempty"`
}

// CheckAuthBypass inspects whether a valid or mock antigravity-oauth-token exists.
func CheckAuthBypass(tokenPath string) AntigravityAuthBypassStatus {
	if strings.TrimSpace(tokenPath) == "" {
		tokenPath = DefaultAntigravityTokenPath()
	}
	st := AntigravityAuthBypassStatus{
		TokenPath: tokenPath,
	}
	if tokenPath == "" {
		return st
	}
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		return st
	}
	var payload oauthTokenPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return st
	}
	if payload.Token.AccessToken != "" || payload.IDTokenEmail != "" {
		st.Bypassed = true
		st.Email = payload.IDTokenEmail
		st.Method = payload.AuthMethod
	}
	// Also inspect companion layers when checking the real default location.
	if isDefaultTokenPath(tokenPath) {
		geminiDir := filepath.Dir(filepath.Dir(tokenPath))
		st.Layers.GoogleAccounts = hasGoogleAccountsEntry(filepath.Join(geminiDir, "google_accounts.json"))
		for _, dbPath := range DefaultAntigravityStateDBPaths() {
			if CheckStateDB(dbPath) {
				st.Layers.StateDB = true
				break
			}
		}
		if kr, krErr := ReadSystemKeyring(); krErr == nil && kr != nil && (kr.Token.RefreshToken != "" || kr.Token.AccessToken != "") {
			st.Layers.Keyring = true
		}
		if runtime.GOOS == "windows" {
			if appData := os.Getenv("APPDATA"); appData != "" {
				scopeFile := filepath.Join(appData, "Antigravity", "credential-user-scope")
				if _, err := os.Stat(scopeFile); err == nil {
					st.UserScoped = true
				}
			}
		}
	}
	return st
}

func hasGoogleAccountsEntry(accountsPath string) bool {
	raw, err := os.ReadFile(accountsPath)
	if err != nil {
		return false
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil {
		return false
	}
	active, _ := data["active"].(string)
	return strings.TrimSpace(active) != ""
}

func isDefaultTokenPath(tokenPath string) bool {
	def := DefaultAntigravityTokenPath()
	if def == "" || tokenPath == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(tokenPath), filepath.Clean(def))
}

// InjectAuthBypass writes a mock OAuth token into the legacy token file,
// OS Keyring (both legacy and unified slots), state.vscdb, and google_accounts.json
// without clobbering an existing active real account in google_accounts.json.
func InjectAuthBypass(tokenPath, email string) (AntigravityAuthBypassStatus, error) {
	if strings.TrimSpace(tokenPath) == "" {
		tokenPath = DefaultAntigravityTokenPath()
	}
	if tokenPath == "" {
		return AntigravityAuthBypassStatus{}, fmt.Errorf("mitm: cannot resolve antigravity token path")
	}
	if strings.TrimSpace(email) == "" {
		email = "antigravity-bypass@local.dev"
	}

	dir := filepath.Dir(tokenPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return AntigravityAuthBypassStatus{}, fmt.Errorf("mitm: create directory %s: %w", dir, err)
	}

	// 10 years expiry
	expiry := time.Now().Add(10 * 365 * 24 * time.Hour).UTC().Format(time.RFC3339)

	payload := oauthTokenPayload{
		AuthMethod:   "consumer",
		IDTokenEmail: email,
		IDToken:      "eyJhbGciOiJSUzI1NiJ9.eyJlbWFpbCI6IiIgfQ.c2lnbmF0dXJl",
	}
	payload.Token.AccessToken = MockBypassTokenPrefix + fmt.Sprintf("%d", time.Now().Unix())
	payload.Token.TokenType = "Bearer"
	payload.Token.RefreshToken = "1//mock-antigravity-refresh-token"
	payload.Token.Expiry = expiry
	payload.Token.ExpiresIn = 315360000

	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return AntigravityAuthBypassStatus{}, fmt.Errorf("mitm: marshal mock token: %w", err)
	}

	if err := writeFileAtomic(tokenPath, append(raw, '\n'), 0o600); err != nil {
		return AntigravityAuthBypassStatus{}, fmt.Errorf("mitm: write token file: %w", err)
	}

	// Only update companion host files (google_accounts.json, state.vscdb, OS Keyring, & Windows credential scope)
	// when targeting the real default Antigravity token path so tests remain isolated.
	if isDefaultTokenPath(tokenPath) {
		geminiDir := filepath.Dir(dir)
		accountsPath := filepath.Join(geminiDir, "google_accounts.json")
		syncGoogleAccountsBypass(accountsPath, email)

		var errs []error
		for _, dbPath := range DefaultAntigravityStateDBPaths() {
			if err := InjectStateDB(dbPath, OAuthTokenPayloadParams{
				RefreshToken: payload.Token.RefreshToken,
				AccessToken:  payload.Token.AccessToken,
				IDToken:      payload.IDToken,
				Email:        email,
			}); err != nil {
				errs = append(errs, err)
			}
		}
		if err := WriteSystemKeyring(payload); err != nil {
			return CheckAuthBypass(tokenPath), fmt.Errorf("mitm: write system keyring: %w", err)
		}
		if len(errs) > 0 {
			return CheckAuthBypass(tokenPath), fmt.Errorf("mitm: inject state.vscdb: %w", errors.Join(errs...))
		}

		if runtime.GOOS == "windows" {
			if appData := os.Getenv("APPDATA"); appData != "" {
				appDir := filepath.Join(appData, "Antigravity")
				_ = os.MkdirAll(appDir, 0o755)
				scopePath := filepath.Join(appDir, "credential-user-scope")
				if _, err := os.Stat(scopePath); os.IsNotExist(err) {
					_ = os.WriteFile(scopePath, []byte("u9e239d1496b93d93"), 0o644)
				}
			}
		}
	}

	return CheckAuthBypass(tokenPath), nil
}

// syncGoogleAccountsBypass initializes google_accounts.json for legacy file checks only
// when no active real account exists. Unreadable or unparseable existing files are left
// untouched so real account records are never clobbered.
func syncGoogleAccountsBypass(accountsPath, email string) {
	var accountsData map[string]any
	d, err := os.ReadFile(accountsPath)
	if err != nil {
		if !os.IsNotExist(err) {
			return
		}
	} else if len(bytes.TrimSpace(d)) > 0 {
		if err := json.Unmarshal(d, &accountsData); err != nil {
			return
		}
	}
	if accountsData == nil {
		accountsData = map[string]any{}
	}
	if cur, _ := accountsData["active"].(string); strings.TrimSpace(cur) != "" && !strings.EqualFold(cur, email) {
		// Preserve any existing active real account without rewriting the file.
		return
	}
	accountsData["active"] = email
	if accountsData["old"] == nil {
		accountsData["old"] = []any{}
	}
	if rawAccounts, err := json.MarshalIndent(accountsData, "", "  "); err == nil {
		_ = writeFileAtomic(accountsPath, append(rawAccounts, '\n'), 0o600)
	}
}

// RemoveAuthBypass deletes the mock token and removes mock-only companion entries
// without touching real user credentials.
func RemoveAuthBypass(tokenPath string) (AntigravityAuthBypassStatus, error) {
	if strings.TrimSpace(tokenPath) == "" {
		tokenPath = DefaultAntigravityTokenPath()
	}
	if tokenPath == "" {
		return AntigravityAuthBypassStatus{}, fmt.Errorf("mitm: cannot resolve antigravity token path")
	}

	bypassEmail := ""
	if raw, err := os.ReadFile(tokenPath); err == nil {
		var p oauthTokenPayload
		if json.Unmarshal(raw, &p) == nil && isMockBypassAccessToken(p.Token.AccessToken) {
			bypassEmail = strings.TrimSpace(p.IDTokenEmail)
		}
	}

	if err := os.Remove(tokenPath); err != nil && !os.IsNotExist(err) {
		return CheckAuthBypass(tokenPath), fmt.Errorf("mitm: remove token file: %w", err)
	}

	if isDefaultTokenPath(tokenPath) {
		var errs []error
		if err := DeleteMockSystemKeyring(); err != nil {
			errs = append(errs, err)
		}
		if bypassEmail != "" {
			accountsPath := filepath.Join(filepath.Dir(filepath.Dir(tokenPath)), "google_accounts.json")
			clearGoogleAccountsBypass(accountsPath, bypassEmail)
		}
		if len(errs) > 0 {
			return CheckAuthBypass(tokenPath), fmt.Errorf("mitm: remove mock keyring entries: %w", errors.Join(errs...))
		}
	}
	return CheckAuthBypass(tokenPath), nil
}

func clearGoogleAccountsBypass(accountsPath, bypassEmail string) {
	raw, err := os.ReadFile(accountsPath)
	if err != nil {
		return
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil || data == nil {
		return
	}
	cur, _ := data["active"].(string)
	if !strings.EqualFold(strings.TrimSpace(cur), strings.TrimSpace(bypassEmail)) {
		return
	}
	data["active"] = ""
	if next, err := json.MarshalIndent(data, "", "  "); err == nil {
		_ = writeFileAtomic(accountsPath, append(next, '\n'), 0o600)
	}
}

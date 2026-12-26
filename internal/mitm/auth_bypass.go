package mitm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// AntigravityAuthBypassStatus describes whether mock OAuth tokens exist to bypass login.
type AntigravityAuthBypassStatus struct {
	Bypassed   bool   `json:"bypassed"`
	TokenPath  string `json:"tokenPath"`
	Email      string `json:"email,omitempty"`
	Method     string `json:"method,omitempty"`
	UserScoped bool   `json:"userScoped"`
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
	IDTokenEmail string `json:"id_token_email"`
	IDToken      string `json:"id_token"`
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
	// Also check if credential-user-scope exists in AppData Roaming when inspecting default location.
	if runtime.GOOS == "windows" && isDefaultTokenPath(tokenPath) {
		if appData := os.Getenv("APPDATA"); appData != "" {
			scopeFile := filepath.Join(appData, "Antigravity", "credential-user-scope")
			if _, err := os.Stat(scopeFile); err == nil {
				st.UserScoped = true
			}
		}
	}
	return st
}

func isDefaultTokenPath(tokenPath string) bool {
	def := DefaultAntigravityTokenPath()
	if def == "" || tokenPath == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(tokenPath), filepath.Clean(def))
}

// InjectAuthBypass writes a standalone mock OAuth token and sets up onboarding/storage.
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
	payload.Token.AccessToken = "mock-antigravity-bypass-token-" + fmt.Sprintf("%d", time.Now().Unix())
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

	// Only update companion host files (google_accounts.json & Windows credential scope)
	// when targeting the real default Antigravity token path so tests remain isolated.
	if isDefaultTokenPath(tokenPath) {
		geminiDir := filepath.Dir(dir)
		accountsPath := filepath.Join(geminiDir, "google_accounts.json")
		var accountsData map[string]any
		if d, err := os.ReadFile(accountsPath); err == nil {
			_ = json.Unmarshal(d, &accountsData)
		}
		if accountsData == nil {
			accountsData = map[string]any{}
		}
		if cur, _ := accountsData["active"].(string); strings.TrimSpace(cur) == "" || strings.EqualFold(cur, email) {
			accountsData["active"] = email
		}
		if accountsData["old"] == nil {
			accountsData["old"] = []any{}
		}
		if rawAccounts, err := json.MarshalIndent(accountsData, "", "  "); err == nil {
			_ = writeFileAtomic(accountsPath, append(rawAccounts, '\n'), 0o644)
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

// RemoveAuthBypass deletes the mock token.
func RemoveAuthBypass(tokenPath string) (AntigravityAuthBypassStatus, error) {
	if strings.TrimSpace(tokenPath) == "" {
		tokenPath = DefaultAntigravityTokenPath()
	}
	if tokenPath == "" {
		return AntigravityAuthBypassStatus{}, fmt.Errorf("mitm: cannot resolve antigravity token path")
	}
	if err := os.Remove(tokenPath); err != nil && !os.IsNotExist(err) {
		return CheckAuthBypass(tokenPath), fmt.Errorf("mitm: remove token file: %w", err)
	}
	return CheckAuthBypass(tokenPath), nil
}

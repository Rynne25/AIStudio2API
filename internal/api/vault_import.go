package api

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
	"golang.org/x/crypto/pbkdf2"
)

const (
	vaultURLEnv       = "AISTUDIO2API_VAULT_URL"
	vaultSessionSalt  = "kho_2fa_session_salt_v1"
	vaultPBKDF2Iters  = 100_000
	vaultHTTPTimeout  = 15 * time.Second
	maxVaultBodyBytes = 16 << 20
	maxVaultAccounts  = 250
)

type vaultListRequest struct {
	BaseURL string `json:"baseUrl"`
	PIN     string `json:"pin"`
}

type vaultImportRequest struct {
	BaseURL  string   `json:"baseUrl"`
	PIN      string   `json:"pin"`
	Emails   []string `json:"emails"`
	Proxy    string   `json:"proxy"`
	Locale   string   `json:"locale"`
	Timezone string   `json:"timezone"`
}

type vaultAccountEntry struct {
	ID         string `json:"id"`
	Email      string `json:"email"`
	HasSession bool   `json:"hasSession"`
	CanDecrypt bool   `json:"canDecrypt"`
	Cookies    int    `json:"cookies"`
	Imported   bool   `json:"imported"`
	Note       string `json:"note,omitempty"`
}

type vaultRawAccount struct {
	ID           string `json:"id"`
	Email        string `json:"email"`
	Note         string `json:"note"`
	CustomFields []struct {
		Label string `json:"label"`
		Value string `json:"value"`
	} `json:"customFields"`
}

type chromiumBrowserEntry struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Root     string `json:"-"`
	Exists   bool   `json:"exists"`
	Profiles int    `json:"profiles"`
}

func normalizeVaultBaseURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv(vaultURLEnv))
	}
	if raw == "" {
		return "", errors.New("vault URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid vault URL: %w", err)
	}
	if u.User != nil {
		return "", errors.New("vault URL must not contain credentials")
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return "", errors.New("vault URL must use http or https")
	}
	if u.Host == "" {
		return "", errors.New("vault URL host is required")
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	if strings.EqualFold(u.Scheme, "http") && host != "127.0.0.1" && host != "localhost" && host != "::1" {
		return "", errors.New("remote vault URL must use https")
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/"), nil
}

func deriveVaultKey(pin string) []byte {
	return pbkdf2.Key([]byte(pin), []byte(vaultSessionSalt), vaultPBKDF2Iters, 32, sha256.New)
}

func decryptVaultSessionWithKey(encB64 string, key []byte) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encB64))
	if err != nil {
		return "", err
	}
	if len(raw) < 12+16 {
		return "", errors.New("session payload too short")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, raw[:12], raw[12:], nil)
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func decryptVaultSession(encB64, pin string) (string, error) {
	key := deriveVaultKey(pin)
	defer clear(key)
	return decryptVaultSessionWithKey(encB64, key)
}

func vaultLoopbackAllowed(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func fetchVaultAccounts(ctx context.Context, baseURL, pin string) ([]vaultRawAccount, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	// Remote vaults use the SSRF-hardened transport that blocks RFC1918, loopback, link-local,
	// and DNS-rebinding targets at connect time. Loopback HTTP is only permitted when explicitly
	// targeted (e.g. local vault server or test mock).
	transport := http.DefaultTransport
	if !vaultLoopbackAllowed(baseURL) {
		transport = remoteMediaTransport()
	}
	client := &http.Client{
		Jar:       jar,
		Timeout:   vaultHTTPTimeout,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	loginBody, _ := json.Marshal(map[string]string{"pin": pin})
	loginReq, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+"/api/auth/login", strings.NewReader(string(loginBody)))
	if err != nil {
		return nil, err
	}
	loginReq.Header.Set("Content-Type", "application/json")
	loginReq.Header.Set("User-Agent", "AIStudio2API-VaultImport/1.0")
	loginResp, err := client.Do(loginReq)
	if err != nil {
		slog.Warn("vault login connection failed", "error", err)
		return nil, errors.New("could not connect to vault server")
	}
	rawLogin, _ := io.ReadAll(io.LimitReader(loginResp.Body, 64<<10))
	_ = loginResp.Body.Close()
	if loginResp.StatusCode < 200 || loginResp.StatusCode >= 300 {
		return nil, fmt.Errorf("vault login failed (HTTP %d)", loginResp.StatusCode)
	}
	var loginResult struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(rawLogin, &loginResult); err != nil || !loginResult.OK {
		return nil, errors.New("vault PIN rejected")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/accounts", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "AIStudio2API-VaultImport/1.0")
	resp, err := client.Do(req)
	if err != nil {
		slog.Warn("vault accounts fetch failed", "error", err)
		return nil, errors.New("could not list vault accounts")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxVaultBodyBytes))
	_ = resp.Body.Close()
	if err != nil {
		return nil, errors.New("failed to read vault response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("vault accounts HTTP %d", resp.StatusCode)
	}
	var wrapped struct {
		Accounts []vaultRawAccount `json:"accounts"`
	}
	if err := json.Unmarshal(raw, &wrapped); err == nil && wrapped.Accounts != nil {
		return wrapped.Accounts, nil
	}
	var list []vaultRawAccount
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, errors.New("invalid vault response format")
	}
	return list, nil
}

func vaultSessionField(acc vaultRawAccount) string {
	for _, f := range acc.CustomFields {
		if strings.EqualFold(strings.TrimSpace(f.Label), "session_state") && strings.TrimSpace(f.Value) != "" {
			return strings.TrimSpace(f.Value)
		}
	}
	return ""
}

func (s *server) existingAccountEmails(ctx context.Context) map[string]bool {
	out := make(map[string]bool)
	if s.config.Admin == nil {
		return out
	}
	list, err := s.config.Admin.Accounts(ctx)
	if err != nil {
		return out
	}
	for _, a := range list {
		if em := strings.ToLower(strings.TrimSpace(a.Label)); em != "" {
			out[em] = true
		}
	}
	return out
}

func (s *server) handleVaultDiscover(w http.ResponseWriter, r *http.Request) {
	var input vaultListRequest
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if strings.TrimSpace(input.PIN) == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "PIN is required")
		return
	}
	baseURL, err := normalizeVaultBaseURL(input.BaseURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_vault_url", err.Error())
		return
	}
	rawAccounts, err := fetchVaultAccounts(r.Context(), baseURL, input.PIN)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "vault_error", err.Error())
		return
	}
	existing := s.existingAccountEmails(r.Context())
	if len(rawAccounts) > maxVaultAccounts {
		rawAccounts = rawAccounts[:maxVaultAccounts]
	}
	vaultKey := deriveVaultKey(input.PIN)
	defer clear(vaultKey)
	entries := make([]vaultAccountEntry, 0, len(rawAccounts))
	for _, acc := range rawAccounts {
		email := strings.TrimSpace(acc.Email)
		if email == "" {
			continue
		}
		entry := vaultAccountEntry{
			ID:       acc.ID,
			Email:    email,
			Imported: existing[strings.ToLower(email)],
			Note:     strings.TrimSpace(acc.Note),
		}
		if enc := vaultSessionField(acc); enc != "" {
			entry.HasSession = true
			if plain, decErr := decryptVaultSessionWithKey(enc, vaultKey); decErr == nil {
				if state, parseErr := aistudio.ParseCookieText(plain); parseErr == nil {
					entry.CanDecrypt = true
					entry.Cookies = len(state.Cookies)
				}
			}
		}
		entries = append(entries, entry)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"baseUrl":  baseURL,
		"accounts": entries,
		"browsers": detectChromiumBrowsers(),
	})
}

func (s *server) handleVaultImport(w http.ResponseWriter, r *http.Request) {
	var input vaultImportRequest
	if err := decodeJSON(r, &input); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if strings.TrimSpace(input.PIN) == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "PIN is required")
		return
	}
	baseURL, err := normalizeVaultBaseURL(input.BaseURL)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_vault_url", err.Error())
		return
	}
	want := make(map[string]bool, len(input.Emails))
	for _, em := range input.Emails {
		if k := strings.ToLower(strings.TrimSpace(em)); k != "" {
			want[k] = true
		}
	}
	if len(want) == 0 {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "at least one email is required")
		return
	}
	rawAccounts, err := fetchVaultAccounts(r.Context(), baseURL, input.PIN)
	if err != nil {
		writeAdminError(w, http.StatusBadGateway, "vault_error", err.Error())
		return
	}
	type selectedItem struct {
		email string
		plain string
	}
	if len(rawAccounts) > maxVaultAccounts {
		rawAccounts = rawAccounts[:maxVaultAccounts]
	}
	vaultKey := deriveVaultKey(input.PIN)
	defer clear(vaultKey)
	var items []selectedItem
	for _, acc := range rawAccounts {
		em := strings.TrimSpace(acc.Email)
		if !want[strings.ToLower(em)] {
			continue
		}
		enc := vaultSessionField(acc)
		if enc == "" {
			continue
		}
		plain, decErr := decryptVaultSessionWithKey(enc, vaultKey)
		if decErr != nil {
			continue
		}
		items = append(items, selectedItem{email: em, plain: plain})
	}
	if len(items) == 0 {
		writeAdminError(w, http.StatusBadRequest, "vault_no_sessions", "no decryptable session_state found for selected accounts")
		return
	}

	task := AccountTask{Kind: "cookies", Items: make([]AccountTaskItem, len(items))}
	for i, it := range items {
		task.Items[i] = AccountTaskItem{Label: it.email, State: "pending"}
	}
	s.startAccountTask(w, r, task, func(ctx context.Context, update accountTaskUpdate) {
		runAccountTaskItems(ctx, update, len(items), func(ctx context.Context, index int) (AdminAccount, error) {
			it := items[index]
			state, parseErr := aistudio.ParseCookieText(it.plain)
			if parseErr != nil {
				return AdminAccount{}, parseErr
			}
			return s.config.Admin.ImportAccountState(ctx, AccountStateInput{
				Label:        it.email,
				Proxy:        input.Proxy,
				Locale:       input.Locale,
				Timezone:     input.Timezone,
				StorageState: state,
			})
		})
	})
}

func (s *server) handleChromiumBrowsers(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"browsers": detectChromiumBrowsers()})
}

func detectChromiumBrowsers() []chromiumBrowserEntry {
	var candidates []chromiumBrowserEntry
	switch runtime.GOOS {
	case "windows":
		lad := strings.TrimSpace(os.Getenv("LOCALAPPDATA"))
		ad := strings.TrimSpace(os.Getenv("APPDATA"))
		if lad != "" {
			candidates = append(candidates,
				chromiumBrowserEntry{ID: "chrome", Name: "Google Chrome", Root: filepath.Join(lad, "Google", "Chrome", "User Data")},
				chromiumBrowserEntry{ID: "edge", Name: "Microsoft Edge", Root: filepath.Join(lad, "Microsoft", "Edge", "User Data")},
				chromiumBrowserEntry{ID: "brave", Name: "Brave Browser", Root: filepath.Join(lad, "BraveSoftware", "Brave-Browser", "User Data")},
				chromiumBrowserEntry{ID: "coccoc", Name: "Cốc Cốc", Root: filepath.Join(lad, "CocCoc", "Browser", "User Data")},
				chromiumBrowserEntry{ID: "vivaldi", Name: "Vivaldi", Root: filepath.Join(lad, "Vivaldi", "User Data")},
				chromiumBrowserEntry{ID: "helium", Name: "Chromium", Root: filepath.Join(lad, "Chromium", "User Data")},
			)
		}
		if ad != "" {
			candidates = append(candidates,
				chromiumBrowserEntry{ID: "opera", Name: "Opera", Root: filepath.Join(ad, "Opera Software", "Opera Stable")},
			)
		}
	case "darwin":
		home, _ := os.UserHomeDir()
		appSup := filepath.Join(home, "Library", "Application Support")
		candidates = append(candidates,
			chromiumBrowserEntry{ID: "chrome", Name: "Google Chrome", Root: filepath.Join(appSup, "Google", "Chrome")},
			chromiumBrowserEntry{ID: "edge", Name: "Microsoft Edge", Root: filepath.Join(appSup, "Microsoft Edge")},
			chromiumBrowserEntry{ID: "brave", Name: "Brave Browser", Root: filepath.Join(appSup, "BraveSoftware", "Brave-Browser")},
			chromiumBrowserEntry{ID: "vivaldi", Name: "Vivaldi", Root: filepath.Join(appSup, "Vivaldi")},
		)
	default:
		home, _ := os.UserHomeDir()
		cfg := filepath.Join(home, ".config")
		candidates = append(candidates,
			chromiumBrowserEntry{ID: "chrome", Name: "Google Chrome", Root: filepath.Join(cfg, "google-chrome")},
			chromiumBrowserEntry{ID: "edge", Name: "Microsoft Edge", Root: filepath.Join(cfg, "microsoft-edge")},
			chromiumBrowserEntry{ID: "brave", Name: "Brave Browser", Root: filepath.Join(cfg, "BraveSoftware", "Brave-Browser")},
			chromiumBrowserEntry{ID: "chromium", Name: "Chromium", Root: filepath.Join(cfg, "chromium")},
		)
	}
	for i := range candidates {
		lsPath := filepath.Join(candidates[i].Root, "Local State")
		raw, err := os.ReadFile(lsPath)
		if err != nil {
			continue
		}
		candidates[i].Exists = true
		var parsed struct {
			Profile struct {
				InfoCache map[string]json.RawMessage `json:"info_cache"`
			} `json:"profile"`
		}
		if json.Unmarshal(raw, &parsed) == nil {
			candidates[i].Profiles = len(parsed.Profile.InfoCache)
		}
	}
	return candidates
}

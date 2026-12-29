package mitm

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultOAuthLoginTimeout = 3 * time.Minute
	defaultOAuthScopes       = "https://www.googleapis.com/auth/cloud-platform https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/userinfo.profile"
)

// OAuthStartResult contains the Google authorization URL to open in a browser.
type OAuthStartResult struct {
	AuthURL     string `json:"authUrl"`
	RedirectURI string `json:"redirectUri"`
	ExpiresAt   string `json:"expiresAt"`
}

type pendingOAuthLogin struct {
	server *http.Server
	cancel context.CancelFunc
	state  string
}

// StartOAuthLogin begins a loopback PKCE Google OAuth flow owned directly by AIStudio2API.
// When the user completes consent, the account is stored encrypted in the standalone pool.
func (p *AntigravityPool) StartOAuthLogin(parentCtx context.Context) (OAuthStartResult, error) {
	p.mu.Lock()
	clientID := p.cfg.ClientID
	clientSecret := p.resolveClientSecretLocked()
	authURL := p.oauthAuthURL
	tokenURL := p.oauthTokenURL
	userInfoURL := p.oauthUserInfoURL
	httpClient := p.oauthClient
	p.mu.Unlock()

	if strings.TrimSpace(clientSecret) == "" {
		return OAuthStartResult{}, errors.New("mitm pool: OAuth client secret is required before starting Google login")
	}

	p.CancelOAuthLogin()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return OAuthStartResult{}, fmt.Errorf("mitm pool: listen oauth callback: %w", err)
	}
	boundAddr := ln.Addr().String()
	redirectURI := "http://" + boundAddr + "/oauth2callback"

	state, err := randomURLToken(24)
	if err != nil {
		_ = ln.Close()
		return OAuthStartResult{}, err
	}
	verifier, err := randomURLToken(32)
	if err != nil {
		_ = ln.Close()
		return OAuthStartResult{}, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	loginCtx, cancel := context.WithTimeout(context.WithoutCancel(parentCtx), defaultOAuthLoginTimeout)
	expiresAt := p.now().Add(defaultOAuthLoginTimeout)

	mux := http.NewServeMux()
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	pending := &pendingOAuthLogin{
		server: srv,
		cancel: cancel,
		state:  state,
	}

	var (
		cleanupOnce sync.Once
		handled     atomic.Bool
	)
	cleanup := func() {
		cleanupOnce.Do(func() {
			p.oauthLoginMu.Lock()
			if p.oauthLogin == pending {
				p.oauthLogin = nil
			}
			p.oauthLoginMu.Unlock()
			cancel()
			shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = srv.Shutdown(shutdownCtx)
			shutdownCancel()
		})
	}

	writePlainErr := func(w http.ResponseWriter, code int, msg string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, msg)
	}

	mux.HandleFunc("/oauth2callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writePlainErr(w, http.StatusMethodNotAllowed, "Method not allowed.")
			return
		}
		if r.Host != boundAddr {
			writePlainErr(w, http.StatusForbidden, "Invalid Host header.")
			return
		}
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			writePlainErr(w, http.StatusBadRequest, "Invalid OAuth state. Please retry from AIStudio2API.")
			return
		}
		if !handled.CompareAndSwap(false, true) {
			writePlainErr(w, http.StatusConflict, "OAuth callback already processed.")
			return
		}
		defer func() { go cleanup() }()

		if errParam := strings.TrimSpace(q.Get("error")); errParam != "" {
			writePlainErr(w, http.StatusBadRequest, "Google OAuth failed: "+truncatePoolError(errParam))
			return
		}
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			writePlainErr(w, http.StatusBadRequest, "Missing authorization code.")
			return
		}

		tok, rt, ttl, err := p.exchangeOAuthCode(loginCtx, httpClient, tokenURL, clientID, clientSecret, redirectURI, code, verifier)
		if err != nil {
			slog.Warn("mitm pool: oauth token exchange failed", "error", err)
			p.setImportError(errors.New("mitm pool: Google OAuth token exchange failed"))
			writePlainErr(w, http.StatusBadGateway, "Google OAuth token exchange failed. Check server logs and try again.")
			return
		}
		email, name := fetchOAuthUserInfo(loginCtx, httpClient, userInfoURL, tok)
		if email == "" {
			err := errors.New("mitm pool: Google OAuth succeeded but email could not be determined")
			p.setImportError(err)
			writePlainErr(w, http.StatusBadGateway, "Could not fetch Google account email. Please ensure userinfo.email scope is granted.")
			return
		}
		if rt == "" {
			err := errors.New("Google OAuth did not return a refresh_token (try revoking previous grant or re-authenticating with prompt=consent)")
			p.setImportError(err)
			writePlainErr(w, http.StatusBadGateway, err.Error())
			return
		}
		active := true
		_, err = p.AddOrUpdateAccount(PoolAccountInput{
			Email:        email,
			Name:         name,
			SourceActive: &active,
			RefreshToken: rt,
			AccessToken:  tok,
			ExpiresAt:    p.now().Add(ttl).UTC().Format(time.RFC3339),
		})
		if err != nil {
			p.setImportError(err)
			writePlainErr(w, http.StatusInternalServerError, "Failed to save account to standalone pool.")
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, "<!doctype html><html><body style=\"font-family:sans-serif;padding:24px\"><h3>AIStudio2API</h3><p>Google account "+html.EscapeString(email)+" connected. You can close this tab.</p></body></html>")
	})

	u, err := url.Parse(authURL)
	if err != nil {
		cancel()
		_ = ln.Close()
		return OAuthStartResult{}, err
	}
	q := u.Query()
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("scope", defaultOAuthScopes)
	q.Set("access_type", "offline")
	q.Set("prompt", "consent select_account")
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()

	p.oauthLoginMu.Lock()
	p.oauthLogin = pending
	p.oauthLoginMu.Unlock()

	go func() {
		_ = srv.Serve(ln)
	}()
	go func() {
		<-loginCtx.Done()
		cleanup()
	}()

	return OAuthStartResult{
		AuthURL:     u.String(),
		RedirectURI: redirectURI,
		ExpiresAt:   expiresAt.UTC().Format(time.RFC3339),
	}, nil
}

// CancelOAuthLogin aborts any active loopback OAuth flow.
func (p *AntigravityPool) CancelOAuthLogin() {
	p.oauthLoginMu.Lock()
	pending := p.oauthLogin
	p.oauthLogin = nil
	p.oauthLoginMu.Unlock()
	if pending != nil {
		pending.cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = pending.server.Shutdown(shutdownCtx)
		shutdownCancel()
	}
}

func (p *AntigravityPool) exchangeOAuthCode(ctx context.Context, client *http.Client, tokenURL, clientID, clientSecret, redirectURI, code, verifier string) (accessToken, refreshToken string, ttl time.Duration, err error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("code_verifier", verifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return "", "", 0, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", "", 0, err
	}
	if resp.StatusCode != http.StatusOK {
		return "", "", 0, fmt.Errorf("oauth code exchange HTTP %d", resp.StatusCode)
	}
	var parsed struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Error        string `json:"error"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", "", 0, err
	}
	if parsed.Error != "" {
		return "", "", 0, fmt.Errorf("oauth exchange %s", truncatePoolError(parsed.Error))
	}
	ttl = time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = time.Hour
	}
	return strings.TrimSpace(parsed.AccessToken), strings.TrimSpace(parsed.RefreshToken), ttl, nil
}

func fetchOAuthUserInfo(ctx context.Context, client *http.Client, userInfoURL, accessToken string) (email, name string) {
	if strings.TrimSpace(accessToken) == "" || strings.TrimSpace(userInfoURL) == "" {
		return "", ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoURL, nil)
	if err != nil {
		return "", ""
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := client.Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", ""
	}
	var info struct {
		Email string `json:"email"`
		Name  string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&info); err != nil {
		return "", ""
	}
	return strings.TrimSpace(info.Email), strings.TrimSpace(info.Name)
}

func randomURLToken(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

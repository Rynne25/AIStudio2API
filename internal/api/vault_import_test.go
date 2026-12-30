package api

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/crypto/pbkdf2"
)

func encryptTestVaultSession(t *testing.T, plaintext, pin string) string {
	t.Helper()
	key := pbkdf2.Key([]byte(pin), []byte(vaultSessionSalt), vaultPBKDF2Iters, 32, sha256.New)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatalf("NewGCM: %v", err)
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	ct := gcm.Seal(nonce, nonce, []byte(plaintext), nil)
	return base64.StdEncoding.EncodeToString(ct)
}

func TestVaultDecryptAndURLValidation(t *testing.T) {
	sample := `{"cookies":[{"name":"__Secure-1PSID","value":"abc","domain":".google.com","path":"/"}]}`
	enc := encryptTestVaultSession(t, sample, "123456")
	got, err := decryptVaultSession(enc, "123456")
	if err != nil || got != sample {
		t.Fatalf("decryptVaultSession mismatch: got=%q err=%v", got, err)
	}
	if _, err := decryptVaultSession(enc, "wrong-pin"); err == nil {
		t.Fatalf("expected decrypt error for wrong PIN")
	}

	if _, err := normalizeVaultBaseURL(""); err == nil {
		t.Fatalf("expected empty vault URL to be rejected when %s is unset", vaultURLEnv)
	}
	t.Setenv(vaultURLEnv, "https://vault.example.com/")
	if u, err := normalizeVaultBaseURL(""); err != nil || u != "https://vault.example.com" {
		t.Fatalf("env vault URL mismatch: %q %v", u, err)
	}
	if _, err := normalizeVaultBaseURL("https://user:pass@vault.example.com"); err == nil {
		t.Fatalf("expected credentialed URL to be rejected")
	}
	if _, err := normalizeVaultBaseURL("http://example.com"); err == nil {
		t.Fatalf("expected remote http URL to be rejected")
	}
	if u, err := normalizeVaultBaseURL("http://127.0.0.1:8787/"); err != nil || u != "http://127.0.0.1:8787" {
		t.Fatalf("expected loopback http allowed, got %q %v", u, err)
	}
}

func TestVaultDiscoverHandler(t *testing.T) {
	sample := `{"cookies":[{"name":"__Secure-1PSID","value":"abc","domain":".google.com","path":"/"},{"name":"SAPISID","value":"def","domain":".google.com","path":"/"},{"name":"__Secure-1PAPISID","value":"ghi","domain":".google.com","path":"/"},{"name":"__Secure-3PAPISID","value":"jkl","domain":".google.com","path":"/"}]}`
	enc := encryptTestVaultSession(t, sample, "9999")
	mockVault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/login":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["pin"] != "9999" {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"ok":false}`))
				return
			}
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/accounts":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"accounts": []map[string]any{
					{
						"id":    "acc-1",
						"email": "test@gmail.com",
						"customFields": []map[string]string{
							{"label": "session_state", "value": enc},
						},
					},
					{
						"id":           "acc-2",
						"email":        "empty@gmail.com",
						"customFields": []map[string]string{},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockVault.Close()

	accounts, err := fetchVaultAccounts(context.Background(), mockVault.URL, "9999")
	if err != nil || len(accounts) != 2 {
		t.Fatalf("fetchVaultAccounts unexpected: len=%d err=%v", len(accounts), err)
	}

	s := &server{}
	req := httptest.NewRequest(http.MethodPost, "/api/accounts/import/vault/discover", bytes.NewBufferString(`{"baseUrl":"`+mockVault.URL+`","pin":"9999"}`))
	rec := httptest.NewRecorder()
	s.handleVaultDiscover(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var parsed struct {
		Accounts []vaultAccountEntry `json:"accounts"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if len(parsed.Accounts) != 2 || !parsed.Accounts[0].CanDecrypt || parsed.Accounts[0].Cookies != 4 || parsed.Accounts[1].HasSession {
		t.Fatalf("unexpected discover result: %+v", parsed.Accounts)
	}
	if !vaultLoopbackAllowed(mockVault.URL) {
		t.Fatalf("expected mock loopback vault to be allowed")
	}
	if vaultLoopbackAllowed("https://vault.example.com") {
		t.Fatalf("expected remote vault to use SSRF-hardened transport")
	}
}

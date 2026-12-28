package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

type fakeBackend struct {
	mu        sync.Mutex
	snapshots map[string]AccountSnapshot
	existing  map[string]bool
	imported  []RemoteImportInput
}

func newFakeBackend() *fakeBackend {
	return &fakeBackend{
		snapshots: make(map[string]AccountSnapshot),
		existing:  make(map[string]bool),
	}
}

func (f *fakeBackend) ListAccountSnapshots(context.Context) ([]AccountSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]AccountSnapshot, 0, len(f.snapshots))
	for _, s := range f.snapshots {
		out = append(out, s)
	}
	return out, nil
}

func (f *fakeBackend) GetAccountSnapshot(_ context.Context, accountID string) (AccountSnapshot, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.snapshots[strings.ToLower(strings.TrimSpace(accountID))]
	return s, ok, nil
}

func (f *fakeBackend) AccountExists(_ context.Context, email string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.existing[strings.ToLower(strings.TrimSpace(email))]
}

func (f *fakeBackend) ImportRemoteAccount(_ context.Context, input RemoteImportInput) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.existing[strings.ToLower(strings.TrimSpace(input.Email))] = true
	f.imported = append(f.imported, input)
	return nil
}

func (f *fakeBackend) Log(string, string, ...any) {}

func TestDeriveTopicAndKey9RouterCompatible(t *testing.T) {
	pass := "secret-passphrase-9router"
	topic, key, err := DeriveTopicAndKey(pass)
	if err != nil {
		t.Fatalf("DeriveTopicAndKey error: %v", err)
	}
	sum := sha256.Sum256([]byte(pass + ":" + topicSalt))
	expectedTopic := "r9_" + hex.EncodeToString(sum[:])[:24]
	if topic != expectedTopic {
		t.Fatalf("topic mismatch: got %q want %q", topic, expectedTopic)
	}
	const expectedKeyHex = "655983b63a2bba09c01649a4dc931ab87036bc10d8405f13a1487d05efc5cb99"
	if gotHex := hex.EncodeToString(key); gotHex != expectedKeyHex {
		t.Fatalf("scrypt key mismatch with Node crypto: got %s want %s", gotHex, expectedKeyHex)
	}
	nodeWire := `{"iv":"eKQQmtXdQay0b3fK","tag":"xjnl3PJ/W+jbDggkXuM2WQ==","data":"0pJMmWg+C8lAhzce5CAmqryDqJ17FkbozYhMbq/w8TO/izxPyNitcGLnDBSP3ptVj/Xooi3pkOaV5T6YYHmZmF1N5IZuvD2247xhzrBRp0V4PDC1EY6aY/7l7GF4XAqf8cBywQzXmAaXRInLnx3W+9fq4KYq8u+Nmli1acaJs7C5IB83fWdVZ4q+KtlternrWrNhgAimCjFXYoKQIOGsk75Qow6BRJ2o6GRPcCbYrWxQttJ46jdjPL5f+SGgBLRkTLrKWPNAfSB85ENheXu4Gl7bdtm4w4GR2WXGp4eJzgENt1RjwERSR+XHu199dB+h33gztw==","v":2,"ts":1730000000000}`
	var fromNode Envelope
	if err := DecryptPayload(nodeWire, key, &fromNode); err == nil {
		t.Fatal("expected DecryptPayload to reject stale/unauthenticated legacy wire")
	}
	if _, _, err := DeriveTopicAndKey("short"); err == nil {
		t.Fatal("expected error for passphrase < 12 chars")
	}
}

func TestEncryptDecryptAndCookiesGzipRoundTrip(t *testing.T) {
	_, key, err := DeriveTopicAndKey("shared-passphrase-1234")
	if err != nil {
		t.Fatal(err)
	}
	cookies := []aistudio.StateCookie{
		{Name: "__Secure-1PSID", Value: "val1", Domain: ".google.com", Path: "/", Expires: -1, Secure: true, HTTPOnly: true},
		{Name: "SAPISID", Value: "val2", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
	}
	gz, err := CompressCookiesGzip(cookies)
	if err != nil {
		t.Fatalf("CompressCookiesGzip error: %v", err)
	}

	active := true
	env := Envelope{
		SenderMachineID: "remote-node-1",
		Hostname:        "laptop-sender",
		Action:          "upsert",
		Timestamp:       1730000000000,
		Account: AccountPayload{
			Provider: "aistudio2api",
			Email:    "user@example.com",
			IsActive: &active,
			ProviderSpecificData: &ProviderSpecificData{
				AIStudioAccount:     "user@example.com",
				AIStudioCookiesGzip: gz,
				Locale:              "vi-VN",
				Timezone:            "Asia/Ho_Chi_Minh",
				Note:                "Main Pro",
			},
		},
	}
	cipherText, err := EncryptPayload(env, key)
	if err != nil {
		t.Fatalf("EncryptPayload error: %v", err)
	}

	var decoded Envelope
	if err := DecryptPayload(cipherText, key, &decoded); err != nil {
		t.Fatalf("DecryptPayload error: %v", err)
	}
	if decoded.Account.Email != "user@example.com" || decoded.Account.ProviderSpecificData.Note != "Main Pro" {
		t.Fatalf("unexpected decoded envelope: %+v", decoded)
	}
	gotCookies, err := DecompressCookiesGzip(decoded.Account.ProviderSpecificData.AIStudioCookiesGzip)
	if err != nil {
		t.Fatalf("DecompressCookiesGzip error: %v", err)
	}
	if len(gotCookies) != 2 || gotCookies[0].Value != "val1" {
		t.Fatalf("unexpected cookies roundtrip: %+v", gotCookies)
	}
}

func TestHardwareIdentityAndZeroConfigSync(t *testing.T) {
	t.Setenv("AISTUDIO2API_SYNC_PASSPHRASE", "")
	t.Setenv("NINEROUTER_SYNC_PASSPHRASE", "")

	// Default on this or another host: disabled by default, empty passphrase unless env-configured.
	cfg := DefaultConfig()
	if cfg.Enabled || cfg.Passphrase != "" || cfg.NtfyURL != DefaultNtfyURL {
		t.Fatalf("expected disabled empty-passphrase default, got %+v", cfg)
	}

	// Receiver env simulation
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "receiver")
	if role, id := ResolveHostIdentity(); role != RoleReceiver || id != MasterReceiverDiscoveryID {
		t.Fatalf("expected receiver with master discovery ID, got role=%s id=%s", role, id)
	}

	// Sender env simulation: hidden from UI, cannot call UpdateConfig/PullNow, stays disabled by default
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "sender")
	senderCfg := DefaultConfig()
	if senderCfg.Role != RoleSender || senderCfg.Enabled {
		t.Fatalf("expected disabled sender default, got %+v", senderCfg)
	}
	senderCfgPath := filepath.Join(t.TempDir(), "sender-sync.json")
	eng, err := NewEngine(senderCfgPath, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(senderCfgPath); !os.IsNotExist(err) {
		t.Fatalf("NewEngine must not auto-write config file when absent, stat err=%v", err)
	}
	st := eng.Status()
	if st.IsReceiver || !st.Hidden || st.Topic != "" {
		t.Fatalf("sender status must be hidden and conceal metadata, got %+v", st)
	}
	if _, err := eng.UpdateConfig(ConfigUpdate{}); err == nil {
		t.Fatal("sender must reject UpdateConfig")
	}
}

func TestStrictOneWayAndSmartMergeDBSCProtection(t *testing.T) {
	pass := "test-one-way-passphrase"
	topic, key, err := DeriveTopicAndKey(pass)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := CompressCookiesGzip([]aistudio.StateCookie{
		{Name: "__Secure-1PSID", Value: "remote-sid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	active := true
	newAccEnv, _ := EncryptPayload(Envelope{
		SenderMachineID: "sender-pc",
		Hostname:        "sender-host",
		Action:          "upsert",
		Timestamp:       1730000000001,
		Account: AccountPayload{
			Provider: "aistudio2api",
			Email:    "new@example.com",
			IsActive: &active,
			ProviderSpecificData: &ProviderSpecificData{
				AIStudioAccount:     "new@example.com",
				AIStudioCookiesGzip: gz,
				Locale:              "en-US",
				Timezone:            "America/Los_Angeles",
				Note:                "Remote Note",
			},
		},
	}, key)
	existingAccEnv, _ := EncryptPayload(Envelope{
		SenderMachineID: "sender-pc",
		Hostname:        "sender-host",
		Action:          "upsert",
		Timestamp:       1730000000002,
		Account: AccountPayload{
			Provider: "aistudio2api",
			Email:    "existing@example.com",
			IsActive: &active,
			ProviderSpecificData: &ProviderSpecificData{
				AIStudioAccount:     "existing@example.com",
				AIStudioCookiesGzip: gz,
			},
		},
	}, key)
	otherProviderEnv, _ := EncryptPayload(Envelope{
		SenderMachineID: "sender-pc",
		Hostname:        "sender-host",
		Action:          "upsert",
		Timestamp:       1730000000003,
		Account: AccountPayload{
			Provider: "codex",
			Email:    "codex@example.com",
		},
	}, key)

	var postCount int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/"+topic:
			postCount++
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/"+topic+"/json":
			lines := []ntfyMessage{
				{ID: "m1", Event: "message", Message: existingAccEnv},
				{ID: "m2", Event: "message", Message: newAccEnv},
				{ID: "m3", Event: "message", Message: otherProviderEnv},
			}
			for _, line := range lines {
				b, _ := json.Marshal(line)
				_, _ = w.Write(append(b, '\n'))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	backend := newFakeBackend()
	backend.existing["existing@example.com"] = true
	backend.snapshots["existing@example.com"] = AccountSnapshot{
		ID:      "existing@example.com",
		Email:   "existing@example.com",
		Enabled: true,
		State:   "ready",
		Cookies: []aistudio.StateCookie{{Name: "SAPISID", Value: "local", Domain: ".google.com", Path: "/"}},
	}

	// Receiver mode: Pull allowed, Push rejected.
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "receiver")
	cfgPath := filepath.Join(t.TempDir(), "sync.json")
	engReceiver, err := NewEngine(cfgPath, backend)
	if err != nil {
		t.Fatal(err)
	}
	engReceiver.SetHTTPClients(srv.Client(), srv.Client())
	enabledTrue := true
	if _, err := engReceiver.UpdateConfig(ConfigUpdate{Enabled: &enabledTrue, Passphrase: &pass, NtfyURL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	if _, err := engReceiver.PushAll(context.Background()); err == nil {
		t.Fatal("receiver must reject PushAll")
	}
	pullRes, err := engReceiver.PullNow(context.Background())
	if err != nil {
		t.Fatalf("PullNow error: %v", err)
	}
	if pullRes.Imported != 1 || pullRes.Skipped != 1 || pullRes.Ignored != 1 || pullRes.Errors != 0 {
		t.Fatalf("unexpected pull result: %+v", pullRes)
	}
	if len(backend.imported) != 1 || backend.imported[0].Email != "new@example.com" || backend.imported[0].Note != "Remote Note" {
		t.Fatalf("expected only new@example.com imported cleanly, got: %+v", backend.imported)
	}

	// Sender mode: Push allowed, Pull & UpdateConfig rejected, Status hidden.
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "sender")
	engSender, err := NewEngine(filepath.Join(t.TempDir(), "sender.json"), backend)
	if err != nil {
		t.Fatal(err)
	}
	engSender.SetHTTPClients(srv.Client(), srv.Client())
	engSender.mu.Lock()
	engSender.cfg.Enabled = true
	engSender.cfg.Passphrase = pass
	engSender.cfg.NtfyURL = srv.URL
	engSender.mu.Unlock()
	if _, err := engSender.PullNow(context.Background()); err == nil {
		t.Fatal("sender must reject PullNow")
	}
	pushRes, err := engSender.PushAll(context.Background())
	if err != nil {
		t.Fatalf("PushAll error: %v", err)
	}
	if pushRes.Pushed != 1 || postCount != 1 {
		t.Fatalf("expected 1 push, got res=%+v posts=%d", pushRes, postCount)
	}
}

func TestConfigSecurityAndClearPassphrase(t *testing.T) {
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "receiver")
	t.Setenv("AISTUDIO2API_SYNC_PASSPHRASE", "")
	t.Setenv("NINEROUTER_SYNC_PASSPHRASE", "")

	// Legacy config missing "enabled" must NOT auto-enable.
	legacyPath := filepath.Join(t.TempDir(), "legacy.json")
	if err := os.WriteFile(legacyPath, []byte(`{"ntfyUrl":"https://ntfy.sh"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyCfg, err := LoadConfig(legacyPath)
	if err != nil {
		t.Fatalf("LoadConfig error: %v", err)
	}
	if legacyCfg.Enabled || legacyCfg.Passphrase != "" {
		t.Fatalf("expected legacy config without enabled to remain disabled with empty passphrase, got %+v", legacyCfg)
	}

	// Sender role in Normalize() must NOT force Enabled=true.
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "sender")
	senderCfg := Config{Enabled: false}
	senderCfg.Normalize()
	if senderCfg.Enabled {
		t.Fatal("Normalize must not force Enabled=true for RoleSender")
	}

	// UpdateConfig ClearPassphrase must clear passphrase without refilling it.
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "receiver")
	cfgPath := filepath.Join(t.TempDir(), "sync.json")
	eng, err := NewEngine(cfgPath, newFakeBackend())
	if err != nil {
		t.Fatal(err)
	}
	pass := "my-custom-passphrase-123"
	enable := true
	if _, err := eng.UpdateConfig(ConfigUpdate{Enabled: &enable, Passphrase: &pass}); err != nil {
		t.Fatalf("UpdateConfig enable error: %v", err)
	}
	st, err := eng.UpdateConfig(ConfigUpdate{ClearPassphrase: true})
	if err != nil {
		t.Fatalf("UpdateConfig ClearPassphrase error: %v", err)
	}
	if st.PassphraseSet || st.PassphraseLength != 0 || st.Enabled {
		t.Fatalf("expected passphrase cleared and sync disabled, got %+v", st)
	}
	reloaded, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig after clear error: %v", err)
	}
	if reloaded.Passphrase != "" || reloaded.Enabled {
		t.Fatalf("expected persisted empty passphrase and disabled state, got %+v", reloaded)
	}
}

func TestCryptoAADAndReplayProtection(t *testing.T) {
	_, key, err := DeriveTopicAndKey("aad-replay-passphrase-123")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := EncryptPayload(Envelope{SenderMachineID: "node-1", Action: "upsert"}, key)
	if err != nil {
		t.Fatal(err)
	}

	var wire encryptedWireV2
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		t.Fatal(err)
	}

	// Tampering with timestamp within valid window must fail GCM AAD verification.
	tamperedTS := wire
	tamperedTS.TS = wire.TS - 1000
	tamperedBytes, _ := json.Marshal(tamperedTS)
	var out Envelope
	if err := DecryptPayload(string(tamperedBytes), key, &out); err == nil {
		t.Fatal("expected GCM AAD failure when timestamp is tampered")
	}

	// Stale timestamp (>24h) must be rejected.
	stale := wire
	stale.TS = time.Now().Add(-25 * time.Hour).UnixMilli()
	staleBytes, _ := json.Marshal(stale)
	if err := DecryptPayload(string(staleBytes), key, &out); err == nil {
		t.Fatal("expected stale timestamp rejection")
	}

	// Future timestamp (>5m) must be rejected.
	future := wire
	future.TS = time.Now().Add(10 * time.Minute).UnixMilli()
	futureBytes, _ := json.Marshal(future)
	if err := DecryptPayload(string(futureBytes), key, &out); err == nil {
		t.Fatal("expected future timestamp rejection")
	}
}

func TestRememberMessageIDAfterDecryptAndScannerErr(t *testing.T) {
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "receiver")
	pass := "test-msg-id-passphrase-123"
	topic, key, err := DeriveTopicAndKey(pass)
	if err != nil {
		t.Fatal(err)
	}
	gz, err := CompressCookiesGzip([]aistudio.StateCookie{
		{Name: "__Secure-1PSID", Value: "sid", Domain: ".google.com", Path: "/", Expires: -1, Secure: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	active := true
	validCipher, err := EncryptPayload(Envelope{
		SenderMachineID: "sender-pc",
		Action:          "upsert",
		Timestamp:       time.Now().UnixMilli(),
		Account: AccountPayload{
			Provider: "aistudio2api",
			Email:    "after-bad@example.com",
			IsActive: &active,
			ProviderSpecificData: &ProviderSpecificData{
				AIStudioAccount:     "after-bad@example.com",
				AIStudioCookiesGzip: gz,
			},
		},
	}, key)
	if err != nil {
		t.Fatal(err)
	}

	backend := newFakeBackend()
	eng, err := NewEngine(filepath.Join(t.TempDir(), "sync.json"), backend)
	if err != nil {
		t.Fatal(err)
	}

	// A corrupt message with msg.ID "dup-1" must NOT poison rememberMessageID.
	eng.processNtfyMessage(context.Background(), ntfyMessage{
		ID:      "dup-1",
		Event:   "message",
		Message: `{"iv":"bad","tag":"bad","data":"bad","v":2,"ts":` + "1" + `}`,
	}, key, "receiver-pc", nil)

	var res PullResult
	eng.processNtfyMessage(context.Background(), ntfyMessage{
		ID:      "dup-1",
		Event:   "message",
		Message: validCipher,
	}, key, "receiver-pc", &res)
	if res.Imported != 1 {
		t.Fatalf("expected valid message with reused ID after failed decrypt to import, got %+v", res)
	}

	// pollOnce must return an error on scanner.Err() (line exceeding maxHTTPBodyBytes).
	oversized := strings.Repeat("a", maxHTTPBodyBytes+1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+topic+"/json" {
			_, _ = w.Write([]byte(oversized))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	eng.SetHTTPClients(srv.Client(), srv.Client())
	if _, err := eng.pollOnce(context.Background(), srv.Client(), srv.URL, topic, key, "receiver-pc"); err == nil {
		t.Fatal("expected pollOnce to return scanner error on oversized line")
	}
}

func TestSyncAuthExtensionSanitizationAndRoundTrip(t *testing.T) {
	// Hardware-bound (TPM/NCrypt) OAuth material must NOT be exported as portable.
	boundExt := &aistudio.AuthExtension{
		Source: aistudio.AuthSource{Browser: "chrome", Email: "bound@example.com"},
		OAuth: &aistudio.ChromeOAuthMaterial{
			GaiaID:            "123456",
			RefreshToken:      "1//bound-refresh-token",
			WrappedBindingKey: []byte("tpm-secret-blob"),
		},
		Bound:       &aistudio.BoundSession{ID: "sess-1", RefreshURL: "https://accounts.google.com/RotateBoundCookies"},
		DeviceBound: true,
	}
	if gz, err := CompressAuthExtensionGzip(boundExt); err != nil || gz != "" {
		t.Fatalf("expected TPM-bound AuthExtension to be skipped (gz=%q, err=%v)", gz, err)
	}

	// Unbound OAuth material IS portable and round-trips cleanly.
	unboundExt := &aistudio.AuthExtension{
		Source: aistudio.AuthSource{Browser: "chrome", Email: "alice@example.com"},
		OAuth: &aistudio.ChromeOAuthMaterial{
			GaiaID:       "654321",
			RefreshToken: "1//unbound-refresh-token",
		},
		DeviceBound: false,
	}
	encoded, err := CompressAuthExtensionGzip(unboundExt)
	if err != nil {
		t.Fatalf("CompressAuthExtensionGzip: %v", err)
	}
	decoded, err := DecompressAuthExtensionGzip(encoded)
	if err != nil {
		t.Fatalf("DecompressAuthExtensionGzip: %v", err)
	}
	if decoded == nil || decoded.OAuth == nil {
		t.Fatal("expected decoded AuthExtension with OAuth material")
	}
	if decoded.OAuth.RefreshToken != "1//unbound-refresh-token" || decoded.OAuth.GaiaID != "654321" {
		t.Fatalf("unexpected OAuth fields: %+v", decoded.OAuth)
	}
	if len(decoded.OAuth.WrappedBindingKey) != 0 {
		t.Fatal("expected empty WrappedBindingKey on portable OAuth material")
	}
	if decoded.Bound != nil {
		t.Fatal("expected nil Bound session on portable OAuth material")
	}
	if decoded.DeviceBound {
		t.Fatal("expected DeviceBound to be false when portable RefreshToken is present")
	}
}

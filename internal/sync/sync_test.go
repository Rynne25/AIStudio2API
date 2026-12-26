package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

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
	if err := DecryptPayload(nodeWire, key, &fromNode); err != nil {
		t.Fatalf("DecryptPayload failed on Node 9Router ciphertext: %v", err)
	}
	if fromNode.SenderMachineID != "9r-node" || fromNode.Account.Email != "node@example.com" || fromNode.Account.ProviderSpecificData.Note != "From 9Router" {
		t.Fatalf("unexpected decoded Node payload: %+v", fromNode)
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
	// Default on this or another host: enabled=true, non-empty passphrase >= 12 chars, auto role
	cfg := DefaultConfig()
	if !cfg.Enabled || len(cfg.Passphrase) < MinPassphraseLength || cfg.NtfyURL != DefaultNtfyURL {
		t.Fatalf("expected zero-config always-on default, got %+v", cfg)
	}

	// Receiver env simulation
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "receiver")
	if role, id := ResolveHostIdentity(); role != RoleReceiver || id != MasterReceiverDiscoveryID {
		t.Fatalf("expected receiver with master discovery ID, got role=%s id=%s", role, id)
	}

	// Sender env simulation: always hidden from UI, cannot call UpdateConfig/PullNow, always enabled
	t.Setenv("AISTUDIO2API_SYNC_ROLE", "sender")
	senderCfg := DefaultConfig()
	if senderCfg.Role != RoleSender || !senderCfg.Enabled {
		t.Fatalf("expected auto-enabled sender role, got %+v", senderCfg)
	}
	eng, err := NewEngine(filepath.Join(t.TempDir(), "sender-sync.json"), newFakeBackend())
	if err != nil {
		t.Fatal(err)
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
	if _, err := engReceiver.UpdateConfig(ConfigUpdate{Passphrase: &pass, NtfyURL: srv.URL}); err != nil {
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

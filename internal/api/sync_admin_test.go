package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	syncpkg "github.com/Mag1cFall/AIStudio2API/internal/sync"
)

type stubSyncAdmin struct {
	status syncpkg.Status
}

func (s *stubSyncAdmin) Status(context.Context) syncpkg.Status {
	return s.status
}

func (s *stubSyncAdmin) UpdateConfig(_ context.Context, cfg syncpkg.ConfigUpdate) (syncpkg.Status, error) {
	if cfg.Role != syncpkg.RoleOff && (cfg.Passphrase == nil || len(*cfg.Passphrase) < syncpkg.MinPassphraseLength) && !s.status.PassphraseSet {
		return syncpkg.Status{}, errors.New("passphrase too short")
	}
	s.status.Role = cfg.Role
	s.status.Active = cfg.Role != syncpkg.RoleOff
	if cfg.NtfyURL != "" {
		s.status.NtfyURL = cfg.NtfyURL
	}
	if cfg.Passphrase != nil && len(*cfg.Passphrase) >= syncpkg.MinPassphraseLength {
		s.status.PassphraseSet = true
		s.status.PassphraseLength = len(*cfg.Passphrase)
	}
	return s.status, nil
}

func (s *stubSyncAdmin) PullNow(context.Context) (syncpkg.PullResult, error) {
	if s.status.Role != syncpkg.RoleReceiver {
		return syncpkg.PullResult{}, errors.New("receiver only")
	}
	return syncpkg.PullResult{Fetched: 2, Imported: 1, Skipped: 1}, nil
}

func (s *stubSyncAdmin) PushAll(context.Context) (syncpkg.PushResult, error) {
	if s.status.Role != syncpkg.RoleSender {
		return syncpkg.PushResult{}, errors.New("sender only")
	}
	return syncpkg.PushResult{Pushed: 3}, nil
}

func TestSyncAdminEndpoints(t *testing.T) {
	stub := &stubSyncAdmin{
		status: syncpkg.Status{
			Role:      syncpkg.RoleOff,
			MachineID: "test-machine",
			NtfyURL:   syncpkg.DefaultNtfyURL,
			Devices:   []syncpkg.TrackedDevice{},
			Events:    []syncpkg.SyncEvent{},
		},
	}
	s := &server{config: Config{Sync: stub}}
	mux := http.NewServeMux()
	s.registerSync(mux)

	req := httptest.NewRequest(http.MethodGet, "/api/sync/status", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/sync/status got %d", rec.Code)
	}

	body := bytes.NewBufferString(`{"role":"receiver","passphrase":"my-shared-passphrase"}`)
	req = httptest.NewRequest(http.MethodPut, "/api/sync/config", body)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/sync/config got %d: %s", rec.Code, rec.Body.String())
	}
	var updated syncpkg.Status
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Role != syncpkg.RoleReceiver || !updated.PassphraseSet {
		t.Fatalf("unexpected updated status: %+v", updated)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/sync/push", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("POST /api/sync/push while receiver must fail with 400, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/api/sync/pull", nil)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/sync/pull got %d: %s", rec.Code, rec.Body.String())
	}
}

package api

import (
	"context"
	"net/http"

	syncpkg "github.com/Mag1cFall/AIStudio2API/internal/sync"
)

// SyncAdmin exposes encrypted remote account sync controls to the admin API.
type SyncAdmin interface {
	Status(ctx context.Context) syncpkg.Status
	UpdateConfig(ctx context.Context, cfg syncpkg.ConfigUpdate) (syncpkg.Status, error)
	PullNow(ctx context.Context) (syncpkg.PullResult, error)
	PushAll(ctx context.Context) (syncpkg.PushResult, error)
}

func (s *server) registerSync(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/sync/status", s.handleSyncStatus)
	mux.HandleFunc("PUT /api/sync/config", s.handleSyncConfigUpdate)
	mux.HandleFunc("POST /api/sync/pull", s.handleSyncPull)
	mux.HandleFunc("POST /api/sync/push", s.handleSyncPush)
}

func (s *server) syncAdmin(w http.ResponseWriter) SyncAdmin {
	if s.config.Sync == nil {
		writeAdminError(w, http.StatusServiceUnavailable, "sync_unavailable", "remote sync service is not initialized")
		return nil
	}
	return s.config.Sync
}

func (s *server) handleSyncStatus(w http.ResponseWriter, r *http.Request) {
	sc := s.syncAdmin(w)
	if sc == nil {
		return
	}
	writeJSON(w, http.StatusOK, sc.Status(r.Context()))
}

func (s *server) handleSyncConfigUpdate(w http.ResponseWriter, r *http.Request) {
	sc := s.syncAdmin(w)
	if sc == nil {
		return
	}
	var update syncpkg.ConfigUpdate
	if err := decodeJSON(r, &update); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	status, err := sc.UpdateConfig(r.Context(), update)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_sync_config", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (s *server) handleSyncPull(w http.ResponseWriter, r *http.Request) {
	sc := s.syncAdmin(w)
	if sc == nil {
		return
	}
	res, err := sc.PullNow(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "sync_pull_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *server) handleSyncPush(w http.ResponseWriter, r *http.Request) {
	sc := s.syncAdmin(w)
	if sc == nil {
		return
	}
	res, err := sc.PushAll(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "sync_push_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

package api

import (
	"net/http"
	"strings"

	"github.com/Mag1cFall/AIStudio2API/internal/mitm"
)

func (s *server) handleAntigravityModels(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	snap, err := ag.Models(r.Context())
	if err != nil {
		writeAdminError(w, http.StatusInternalServerError, "models_load_failed", err.Error())
		return
	}
	if snap.CustomModels == nil {
		snap.CustomModels = []mitm.CustomModel{}
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *server) handleAntigravityUpsertModel(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	var model mitm.CustomModel
	if err := decodeJSON(r, &model); err != nil {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	snap, err := ag.UpsertModel(r.Context(), model)
	if err != nil {
		writeAdminError(w, http.StatusBadRequest, "model_save_failed", err.Error())
		return
	}
	if snap.CustomModels == nil {
		snap.CustomModels = []mitm.CustomModel{}
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *server) handleAntigravityDeleteModel(w http.ResponseWriter, r *http.Request) {
	ag := s.antigravityAdmin(w)
	if ag == nil {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		writeAdminError(w, http.StatusBadRequest, "invalid_request", "model id is required")
		return
	}
	snap, err := ag.DeleteModel(r.Context(), id)
	if err != nil {
		status := http.StatusBadRequest
		if strings.Contains(err.Error(), "not found") {
			status = http.StatusNotFound
		}
		writeAdminError(w, status, "model_delete_failed", err.Error())
		return
	}
	if snap.CustomModels == nil {
		snap.CustomModels = []mitm.CustomModel{}
	}
	writeJSON(w, http.StatusOK, snap)
}

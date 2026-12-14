package adminapi

import (
	"fmt"
	"net/http"

	"github.com/moooyo/goby/internal/core/identity"
)

const playbackBufferingAuditAction = "playback.buffering_update"

// PlaybackBufferingResponse is returned by GET and PUT /admin/v1/playback/buffering.
type PlaybackBufferingResponse struct {
	Enabled bool `json:"enabled"`
}

// UpdatePlaybackBufferingRequest is the JSON payload for PUT /admin/v1/playback/buffering.
type UpdatePlaybackBufferingRequest struct {
	Enabled *bool `json:"enabled"`
}

func (h *Handler) handleGetPlaybackBuffering(w http.ResponseWriter, _ *http.Request, _ identity.Principal) {
	if h.bufferingPolicy == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playback buffering policy unavailable")
		return
	}
	writeJSON(w, http.StatusOK, PlaybackBufferingResponse{
		Enabled: h.bufferingPolicy.Enabled(),
	})
}

func (h *Handler) handlePutPlaybackBuffering(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.bufferingPolicy == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playback buffering policy unavailable")
		h.audit(w, r, principal, playbackBufferingAuditAction, "playback:buffering", http.StatusServiceUnavailable)
		return
	}

	var req UpdatePlaybackBufferingRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid playback buffering payload")
		h.audit(w, r, principal, playbackBufferingAuditAction, "playback:buffering", http.StatusBadRequest)
		return
	}
	if req.Enabled == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "enabled boolean field is required")
		h.audit(w, r, principal, playbackBufferingAuditAction, "playback:buffering", http.StatusBadRequest)
		return
	}

	target := fmt.Sprintf("playback:buffering:enabled=%t", *req.Enabled)
	if err := h.bufferingPolicy.SetEnabled(r.Context(), *req.Enabled); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update playback buffering policy")
		h.audit(w, r, principal, playbackBufferingAuditAction, target, http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, PlaybackBufferingResponse{
		Enabled: h.bufferingPolicy.Enabled(),
	})
	h.audit(w, r, principal, playbackBufferingAuditAction, target, http.StatusOK)
}

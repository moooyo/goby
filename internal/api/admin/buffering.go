package adminapi

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playstate"
)

const playbackBufferingAuditAction = "playback.buffering_update"

// UpdatePlaybackBufferingRequest is the JSON payload for PUT /admin/v1/playback/buffering.
type UpdatePlaybackBufferingRequest struct {
	Enabled              *bool `json:"enabled"`
	MaxParallelDownloads int   `json:"max_parallel_downloads"`
}

func (h *Handler) handleGetPlaybackBuffering(w http.ResponseWriter, _ *http.Request, _ identity.Principal) {
	if h.bufferingPolicy == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "playback buffering policy unavailable")
		return
	}
	writeJSON(w, http.StatusOK, h.bufferingPolicy.Settings())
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

	settings := playstate.BufferingSettings{Enabled: *req.Enabled, MaxParallelDownloads: req.MaxParallelDownloads}
	target := fmt.Sprintf("playback:buffering:enabled=%t:max=%d", settings.Enabled, settings.MaxParallelDownloads)
	if err := h.bufferingPolicy.Update(r.Context(), settings); err != nil {
		if errors.Is(err, playstate.ErrInvalidBufferingLimit) {
			writeError(w, http.StatusBadRequest, "invalid_request", "max_parallel_downloads must be an integer between 2 and 4")
			h.audit(w, r, principal, playbackBufferingAuditAction, target, http.StatusBadRequest)
			return
		}
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to update playback buffering policy")
		h.audit(w, r, principal, playbackBufferingAuditAction, target, http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, h.bufferingPolicy.Settings())
	h.audit(w, r, principal, playbackBufferingAuditAction, target, http.StatusOK)
}

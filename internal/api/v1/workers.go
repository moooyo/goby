package apiv1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/kernel/workerwire"
)

// WorkerAckResponse confirms remote worker registration or heartbeat persistence.
type WorkerAckResponse struct {
	Status   string `json:"status"`
	WorkerID string `json:"worker_id"`
}

func (h *Handler) handleWorkerRegister(w http.ResponseWriter, r *http.Request) {
	h.handleWorkerUpsert(w, r)
}

func (h *Handler) handleWorkerHeartbeat(w http.ResponseWriter, r *http.Request) {
	h.handleWorkerUpsert(w, r)
}

func (h *Handler) handleWorkerUpsert(w http.ResponseWriter, r *http.Request) {
	if h.workers == nil || h.workerAuth == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "worker control plane unavailable")
		return
	}
	raw, err := readBoundedBody(w, r, maxWorkerBodyBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	verifiedWorkerID, err := h.workerAuth.VerifyRequest(r, sha256Hex(raw), h.now().UTC())
	if err != nil {
		writeWorkerAuthError(w, err)
		return
	}

	var req workerwire.RegisterRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid worker payload")
		return
	}
	req.WorkerID = strings.TrimSpace(req.WorkerID)
	if req.WorkerID == "" {
		req.WorkerID = verifiedWorkerID
	}
	if req.WorkerID != verifiedWorkerID {
		writeError(w, http.StatusForbidden, "worker_id_mismatch", "payload worker_id does not match authenticated header")
		return
	}

	if err := h.workers.RegisterFromWire(r.Context(), req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, WorkerAckResponse{
		Status:   "ok",
		WorkerID: req.WorkerID,
	})
}

func (h *Handler) handleWorkerDelete(w http.ResponseWriter, r *http.Request) {
	if h.workers == nil || h.workerAuth == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "worker control plane unavailable")
		return
	}
	raw, err := readBoundedBody(w, r, maxWorkerBodyBytes)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	verifiedWorkerID, err := h.workerAuth.VerifyRequest(r, sha256Hex(raw), h.now().UTC())
	if err != nil {
		writeWorkerAuthError(w, err)
		return
	}

	pathWorkerID := strings.TrimSpace(r.PathValue("workerId"))
	if pathWorkerID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "workerId is required")
		return
	}
	if pathWorkerID != verifiedWorkerID {
		writeError(w, http.StatusForbidden, "worker_id_mismatch", "path workerId does not match authenticated header")
		return
	}

	if err := h.workers.Delete(r.Context(), pathWorkerID); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete worker")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func readBoundedBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	return io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func writeWorkerAuthError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workerwire.ErrClockSkew):
		writeError(w, http.StatusUnauthorized, "clock_skew", "worker request timestamp outside allowed skew window")
	case errors.Is(err, workerwire.ErrReplayDetected):
		writeError(w, http.StatusUnauthorized, "replay_detected", "worker request nonce replay detected")
	default:
		writeError(w, http.StatusUnauthorized, "unauthorized", "invalid worker HMAC signature")
	}
}

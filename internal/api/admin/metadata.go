package adminapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/metacodec"
)

// UpdateMetadataRequest is the payload for PUT /admin/v1/items/{itemId}/metadata.
type UpdateMetadataRequest struct {
	Metadata   metacodec.CanonicalMetadata `json:"metadata"`
	LockFields []string                    `json:"lock_fields,omitempty"`
}

func (h *Handler) handleGetMetadata(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	doc, err := h.metadata.GetMetadata(r.Context(), itemID)
	if err != nil {
		writeMetadataError(w, err)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handleUpdateMetadata(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		h.audit(w, r, principal, "metadata.update", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "metadata.update", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)
	var req UpdateMetadataRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid metadata update payload")
		h.audit(w, r, principal, "metadata.update", target, http.StatusBadRequest)
		return
	}
	if req.Metadata.Format == "" {
		req.Metadata.Format = metacodec.FormatTag
	}
	if req.Metadata.Version == 0 {
		req.Metadata.Version = metacodec.FormatVersion
	}
	if err := req.Metadata.Validate(); err != nil {
		status := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.update", target, status)
		return
	}
	doc, err := h.metadata.UpdateMetadata(r.Context(), itemID, req.Metadata, req.LockFields)
	if err != nil {
		status := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.update", target, status)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
	h.audit(w, r, principal, "metadata.update", target, http.StatusOK)
}

func (h *Handler) handleImportMetadata(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		h.audit(w, r, principal, "metadata.import", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "metadata.import", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)
	format := normalizeMetadataFormat(r.URL.Query().Get("format"))
	var body io.Reader = bytes.NewReader(nil)
	if r.Body != nil {
		body = io.LimitReader(r.Body, maxImportBodyBytes)
	}
	doc, err := h.metadata.ImportMetadata(r.Context(), itemID, format, body)
	if err != nil {
		status := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.import", target, status)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
	h.audit(w, r, principal, "metadata.import", target, http.StatusOK)
}

func (h *Handler) handleExportMetadata(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		h.audit(w, r, principal, "metadata.export", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "metadata.export", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)
	format := normalizeMetadataFormat(r.URL.Query().Get("format"))
	var buf bytes.Buffer
	ct, err := h.metadata.ExportMetadata(r.Context(), itemID, format, &buf)
	if err != nil {
		status := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.export", target, status)
		return
	}
	if strings.TrimSpace(ct) == "" {
		ct = defaultExportContentType(format)
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	h.audit(w, r, principal, "metadata.export", target, http.StatusOK)
}

func normalizeMetadataFormat(raw string) string {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		return "goby"
	}
	return f
}

func defaultExportContentType(format string) string {
	switch format {
	case "emby_nfo":
		return "application/xml; charset=utf-8"
	default:
		// Both "goby" and "plex" codecs encode JSON documents.
		return "application/json; charset=utf-8"
	}
}

func writeMetadataError(w http.ResponseWriter, err error) int {
	switch {
	case errors.Is(err, ErrMetadataNotFound), errors.Is(err, catalog.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "item metadata not found")
		return http.StatusNotFound
	case errors.Is(err, metacodec.ErrPayloadTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", err.Error())
		return http.StatusRequestEntityTooLarge
	case errors.Is(err, metacodec.ErrUnknownCodec),
		errors.Is(err, metacodec.ErrInvalidFormat),
		errors.Is(err, metacodec.ErrUnsupportedVersion),
		errors.Is(err, metacodec.ErrEmptyPayload):
		writeError(w, http.StatusBadRequest, "invalid_metadata", err.Error())
		return http.StatusBadRequest
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "metadata operation failed")
		return http.StatusInternalServerError
	}
}

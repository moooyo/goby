package adminapi

import (
	"bytes"
	"errors"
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

func (h *Handler) handleUpdateMetadata(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	var req UpdateMetadataRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid metadata update payload")
		return
	}
	if req.Metadata.Format == "" {
		req.Metadata.Format = metacodec.FormatTag
	}
	if req.Metadata.Version == 0 {
		req.Metadata.Version = metacodec.FormatVersion
	}
	if err := req.Metadata.Validate(); err != nil {
		writeMetadataError(w, err)
		return
	}
	doc, err := h.metadata.UpdateMetadata(r.Context(), itemID, req.Metadata, req.LockFields)
	if err != nil {
		writeMetadataError(w, err)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handleImportMetadata(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	format := normalizeMetadataFormat(r.URL.Query().Get("format"))
	var body io.Reader = bytes.NewReader(nil)
	if r.Body != nil {
		body = io.LimitReader(r.Body, maxImportBodyBytes)
	}
	doc, err := h.metadata.ImportMetadata(r.Context(), itemID, format, body)
	if err != nil {
		writeMetadataError(w, err)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
}

func (h *Handler) handleExportMetadata(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	format := normalizeMetadataFormat(r.URL.Query().Get("format"))
	var buf bytes.Buffer
	ct, err := h.metadata.ExportMetadata(r.Context(), itemID, format, &buf)
	if err != nil {
		writeMetadataError(w, err)
		return
	}
	if strings.TrimSpace(ct) == "" {
		ct = defaultExportContentType(format)
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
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
	case "emby_nfo", "plex":
		return "application/xml; charset=utf-8"
	default:
		return "application/json; charset=utf-8"
	}
}

func writeMetadataError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrMetadataNotFound), errors.Is(err, catalog.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "item metadata not found")
	case errors.Is(err, metacodec.ErrPayloadTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", err.Error())
	case errors.Is(err, metacodec.ErrUnknownCodec),
		errors.Is(err, metacodec.ErrInvalidFormat),
		errors.Is(err, metacodec.ErrUnsupportedVersion),
		errors.Is(err, metacodec.ErrEmptyPayload):
		writeError(w, http.StatusBadRequest, "invalid_metadata", err.Error())
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", "metadata operation failed")
	}
}

package adminapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/jobs"
	"github.com/moooyo/goby/internal/kernel/metacodec"
	"github.com/moooyo/goby/internal/platform/blob"
)

// UpdateMetadataRequest is the payload for PUT /admin/v1/items/{itemId}/metadata.
type UpdateMetadataRequest struct {
	Metadata   metacodec.CanonicalMetadata `json:"metadata"`
	LockFields []string                    `json:"lock_fields,omitempty"`
}

// ExportLibraryMetadataRequest is the optional payload for
// POST /admin/v1/libraries/{libraryId}/metadata/export.
type ExportLibraryMetadataRequest struct {
	Codec string `json:"codec,omitempty"`
}

// ExportLibraryMetadataResponse is returned by
// POST /admin/v1/libraries/{libraryId}/metadata/export.
type ExportLibraryMetadataResponse struct {
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	LibraryID int64  `json:"library_id"`
	Codec     string `json:"codec"`
	Enqueued  bool   `json:"enqueued"`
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

func (h *Handler) handleEnqueueLibraryMetadataExport(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.jobs == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "job runner unavailable")
		h.audit(w, r, principal, "metadata.library_export", "", http.StatusServiceUnavailable)
		return
	}
	libraryID, ok := parsePositiveID(r.PathValue("libraryId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid libraryId")
		h.audit(w, r, principal, "metadata.library_export", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("library:%d", libraryID)

	var req ExportLibraryMetadataRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid metadata export payload")
		h.audit(w, r, principal, "metadata.library_export", target, http.StatusBadRequest)
		return
	}
	rawCodec := strings.TrimSpace(req.Codec)
	if rawCodec == "" {
		rawCodec = strings.TrimSpace(r.URL.Query().Get("codec"))
	}
	if rawCodec == "" {
		rawCodec = strings.TrimSpace(r.URL.Query().Get("format"))
	}
	codec := normalizeMetadataFormat(rawCodec)
	if !isSupportedLibraryExportCodec(codec) {
		writeError(w, http.StatusBadRequest, "invalid_metadata", fmt.Sprintf("unsupported metadata export codec %q", codec))
		h.audit(w, r, principal, "metadata.library_export", target, http.StatusBadRequest)
		return
	}

	jobID, inserted, err := h.jobs.Enqueue(r.Context(), jobs.EnqueueRequest{
		Kind:        jobs.KindMetadataExport,
		ResourceKey: fmt.Sprintf("library:%d:codec:%s", libraryID, codec),
		Priority:    90,
		Payload: map[string]any{
			"library_id": libraryID,
			"codec":      codec,
		},
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to enqueue metadata export")
		h.audit(w, r, principal, "metadata.library_export", target, http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusAccepted, ExportLibraryMetadataResponse{
		JobID:     jobID,
		Kind:      jobs.KindMetadataExport,
		LibraryID: libraryID,
		Codec:     codec,
		Enqueued:  inserted,
	})
	h.audit(w, r, principal, "metadata.library_export", target, http.StatusAccepted)
}

func (h *Handler) handleDownloadMetadataExport(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.exportBlobs == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "export blob store unavailable")
		h.audit(w, r, principal, "metadata.export_download", "", http.StatusServiceUnavailable)
		return
	}
	blobKey := strings.TrimSpace(r.PathValue("blobKey"))
	if !blob.IsValidKey(blobKey) {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid export blobKey")
		h.audit(w, r, principal, "metadata.export_download", "", http.StatusBadRequest)
		return
	}
	target := "blob:" + blobKey

	rc, size, err := h.exportBlobs.Get(r.Context(), blobKey)
	if err != nil {
		switch {
		case errors.Is(err, blob.ErrNotFound):
			writeError(w, http.StatusNotFound, "not_found", "metadata export archive not found")
			h.audit(w, r, principal, "metadata.export_download", target, http.StatusNotFound)
		case errors.Is(err, blob.ErrInvalidKey):
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid export blobKey")
			h.audit(w, r, principal, "metadata.export_download", target, http.StatusBadRequest)
		default:
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to read metadata export archive")
			h.audit(w, r, principal, "metadata.export_download", target, http.StatusInternalServerError)
		}
		return
	}
	defer func() { _ = rc.Close() }()

	filename := fmt.Sprintf("goby-metadata-export-%s.tar.gz", blobKey[:12])
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "private, no-store")
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, rc)
	h.audit(w, r, principal, "metadata.export_download", target, http.StatusOK)
}

func isSupportedLibraryExportCodec(codec string) bool {
	switch codec {
	case "goby", "emby_nfo", "plex":
		return true
	default:
		return false
	}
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

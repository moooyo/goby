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

// MetadataProvidersResponse is returned by GET /admin/v1/metadata/providers.
type MetadataProvidersResponse struct {
	Providers []string `json:"providers"`
}

// MetadataSearchResponse is returned by GET /admin/v1/metadata/search.
type MetadataSearchResponse struct {
	Candidates []MetadataCandidate `json:"candidates"`
}

// ScrapeMetadataRequest is the payload for POST /admin/v1/items/{itemId}/metadata/scrape.
type ScrapeMetadataRequest struct {
	Provider   string `json:"provider"`
	ExternalID string `json:"external_id"`
	UnlockAll  bool   `json:"unlock_all,omitempty"`
}

// UnlockMetadataFieldsRequest is the payload for POST /admin/v1/items/{itemId}/metadata/unlock.
type UnlockMetadataFieldsRequest struct {
	Fields    []string `json:"fields,omitempty"`
	UnlockAll bool     `json:"unlock_all,omitempty"`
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

func (h *Handler) handleListMetadataProviders(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		return
	}
	providers := h.metadata.ListMetadataProviders(r.Context())
	if providers == nil {
		providers = []string{}
	}
	writeJSON(w, http.StatusOK, MetadataProvidersResponse{Providers: providers})
}

func (h *Handler) handleSearchMetadata(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		return
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "query parameter q is required")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	if kind != "" && !metacodec.ValidKind(kind) {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("invalid kind %q", kind))
		return
	}
	var year int
	if rawYear := strings.TrimSpace(r.URL.Query().Get("year")); rawYear != "" {
		parsed, err := strconv.Atoi(rawYear)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid year parameter")
			return
		}
		year = parsed
	}
	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	language := strings.TrimSpace(r.URL.Query().Get("language"))

	candidates, err := h.metadata.SearchMetadata(r.Context(), provider, MetadataSearchRequest{
		Query:    q,
		Kind:     kind,
		Year:     year,
		Language: language,
	})
	if err != nil {
		writeMetadataError(w, err)
		return
	}
	if candidates == nil {
		candidates = []MetadataCandidate{}
	}
	writeJSON(w, http.StatusOK, MetadataSearchResponse{Candidates: candidates})
}

func (h *Handler) handleScrapeMetadata(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		h.audit(w, r, principal, "metadata.scrape", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "metadata.scrape", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)
	var req ScrapeMetadataRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid metadata scrape payload")
		h.audit(w, r, principal, "metadata.scrape", target, http.StatusBadRequest)
		return
	}
	provider := strings.TrimSpace(req.Provider)
	externalID := strings.TrimSpace(req.ExternalID)
	if provider == "" || externalID == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "provider and external_id are required")
		h.audit(w, r, principal, "metadata.scrape", target, http.StatusBadRequest)
		return
	}
	doc, err := h.metadata.ScrapeMetadata(r.Context(), itemID, provider, externalID, req.UnlockAll)
	if err != nil {
		status := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.scrape", target, status)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
	h.audit(w, r, principal, "metadata.scrape", target, http.StatusOK)
}

func (h *Handler) handleUnlockMetadataFields(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		h.audit(w, r, principal, "metadata.unlock", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "metadata.unlock", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)
	var req UnlockMetadataFieldsRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid metadata unlock payload")
		h.audit(w, r, principal, "metadata.unlock", target, http.StatusBadRequest)
		return
	}
	cleanFields := make([]string, 0, len(req.Fields))
	for _, f := range req.Fields {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			cleanFields = append(cleanFields, trimmed)
		}
	}
	if !req.UnlockAll && len(cleanFields) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "fields must be non-empty unless unlock_all is true")
		h.audit(w, r, principal, "metadata.unlock", target, http.StatusBadRequest)
		return
	}
	doc, err := h.metadata.UnlockMetadataFields(r.Context(), itemID, cleanFields, req.UnlockAll)
	if err != nil {
		status := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.unlock", target, status)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
	h.audit(w, r, principal, "metadata.unlock", target, http.StatusOK)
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

func (h *Handler) handleUploadItemArtwork(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		h.audit(w, r, principal, "metadata.artwork_upload", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "metadata.artwork_upload", "", http.StatusBadRequest)
		return
	}
	slot := strings.ToLower(strings.TrimSpace(r.PathValue("slot")))
	target := fmt.Sprintf("item:%d:artwork:%s", itemID, slot)
	if !isSupportedArtworkSlot(slot) {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("unsupported artwork slot %q", slot))
		h.audit(w, r, principal, "metadata.artwork_upload", target, http.StatusBadRequest)
		return
	}

	data, status, errCode, errMsg := readArtworkUploadBody(w, r)
	if status != 0 {
		writeError(w, status, errCode, errMsg)
		h.audit(w, r, principal, "metadata.artwork_upload", target, status)
		return
	}

	doc, err := h.metadata.UploadItemArtwork(r.Context(), itemID, slot, data)
	if err != nil {
		errStatus := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.artwork_upload", target, errStatus)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
	h.audit(w, r, principal, "metadata.artwork_upload", target, http.StatusOK)
}

func (h *Handler) handleDeleteItemArtwork(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.metadata == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "metadata service unavailable")
		h.audit(w, r, principal, "metadata.artwork_delete", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "metadata.artwork_delete", "", http.StatusBadRequest)
		return
	}
	slot := strings.ToLower(strings.TrimSpace(r.PathValue("slot")))
	target := fmt.Sprintf("item:%d:artwork:%s", itemID, slot)
	if !isSupportedArtworkSlot(slot) {
		writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("unsupported artwork slot %q", slot))
		h.audit(w, r, principal, "metadata.artwork_delete", target, http.StatusBadRequest)
		return
	}

	doc, err := h.metadata.DeleteItemArtwork(r.Context(), itemID, slot)
	if err != nil {
		errStatus := writeMetadataError(w, err)
		h.audit(w, r, principal, "metadata.artwork_delete", target, errStatus)
		return
	}
	if doc.LockedFields == nil {
		doc.LockedFields = []string{}
	}
	writeJSON(w, http.StatusOK, doc)
	h.audit(w, r, principal, "metadata.artwork_delete", target, http.StatusOK)
}

func readArtworkUploadBody(w http.ResponseWriter, r *http.Request) ([]byte, int, string, string) {
	if r.Body == nil {
		return nil, http.StatusBadRequest, "invalid_image", "artwork image payload is required"
	}
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, maxArtworkUploadBytes+(64<<10))
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "artwork image exceeds 32 MiB limit"
			}
			return nil, http.StatusBadRequest, "invalid_request", "invalid multipart artwork payload"
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			return nil, http.StatusBadRequest, "invalid_request", "multipart field \"file\" is required"
		}
		defer func() { _ = file.Close() }()
		data, err := io.ReadAll(io.LimitReader(file, maxArtworkUploadBytes+1))
		if err != nil {
			return nil, http.StatusBadRequest, "invalid_request", "failed to read artwork upload"
		}
		if int64(len(data)) > maxArtworkUploadBytes {
			return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "artwork image exceeds 32 MiB limit"
		}
		if len(data) == 0 {
			return nil, http.StatusBadRequest, "invalid_image", "artwork image payload is empty"
		}
		return data, 0, "", ""
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, maxArtworkUploadBytes+1))
	if err != nil {
		return nil, http.StatusBadRequest, "invalid_request", "failed to read artwork upload"
	}
	if int64(len(data)) > maxArtworkUploadBytes {
		return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "artwork image exceeds 32 MiB limit"
	}
	if len(data) == 0 {
		return nil, http.StatusBadRequest, "invalid_image", "artwork image payload is empty"
	}
	return data, 0, "", ""
}

func isSupportedArtworkSlot(slot string) bool {
	switch slot {
	case "poster", "backdrop", "logo", "thumb", "banner", "clearart":
		return true
	default:
		return false
	}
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
	case errors.Is(err, ErrUnknownMetadataProvider):
		writeError(w, http.StatusBadRequest, "unknown_provider", err.Error())
		return http.StatusBadRequest
	case errors.Is(err, ErrInvalidArtworkSlot):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return http.StatusBadRequest
	case errors.Is(err, ErrInvalidArtworkImage):
		writeError(w, http.StatusBadRequest, "invalid_image", err.Error())
		return http.StatusBadRequest
	case errors.Is(err, ErrArtworkTooLarge), errors.Is(err, metacodec.ErrPayloadTooLarge):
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

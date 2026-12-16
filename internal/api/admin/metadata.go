package adminapi

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/metadata"
	"github.com/moooyo/goby/internal/kernel/metacodec"
)

func toMetadataDocument(stored metadata.StoredMetadata) MetadataDocument {
	locks := stored.LockedFields
	if locks == nil {
		locks = []string{}
	}
	return MetadataDocument{
		ItemID:       stored.ItemID,
		Metadata:     stored.Canonical,
		LockedFields: locks,
	}
}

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

func (h *Handler) handleListMetadataProviders(_ http.ResponseWriter, _ *http.Request, _ identity.Principal, _ httpedge.NoBody) (MetadataProvidersResponse, error) {
	if h.metadata == nil {
		return MetadataProvidersResponse{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	providers := h.metadata.ProviderNames()
	if providers == nil {
		providers = []string{}
	}
	return MetadataProvidersResponse{Providers: providers}, nil
}

func (h *Handler) handleSearchMetadata(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (MetadataSearchResponse, error) {
	if h.metadata == nil {
		return MetadataSearchResponse{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		return MetadataSearchResponse{}, httpedge.BadRequest("query parameter q is required")
	}
	kind := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("kind")))
	if kind != "" && !metacodec.ValidKind(kind) {
		return MetadataSearchResponse{}, httpedge.BadRequest(fmt.Sprintf("invalid kind %q", kind))
	}
	var year int
	if rawYear := strings.TrimSpace(r.URL.Query().Get("year")); rawYear != "" {
		parsed, err := strconv.Atoi(rawYear)
		if err != nil || parsed < 0 {
			return MetadataSearchResponse{}, httpedge.BadRequest("invalid year parameter")
		}
		year = parsed
	}
	provider := strings.TrimSpace(r.URL.Query().Get("provider"))
	language := strings.TrimSpace(r.URL.Query().Get("language"))

	candidates, err := h.metadata.SearchProviders(r.Context(), provider, MetadataSearchRequest{
		Query:    q,
		Kind:     kind,
		Year:     year,
		Language: language,
	})
	if err != nil {
		return MetadataSearchResponse{}, err
	}
	if candidates == nil {
		candidates = []MetadataCandidate{}
	}
	return MetadataSearchResponse{Candidates: candidates}, nil
}

func (h *Handler) handleScrapeMetadata(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req ScrapeMetadataRequest, audit *httpedge.AuditScope) (MetadataDocument, error) {
	if h.metadata == nil {
		return MetadataDocument{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return MetadataDocument{}, httpedge.BadRequest("invalid itemId")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", itemID))
	provider := strings.TrimSpace(req.Provider)
	externalID := strings.TrimSpace(req.ExternalID)
	if provider == "" || externalID == "" {
		return MetadataDocument{}, httpedge.BadRequest("provider and external_id are required")
	}
	canon, locks, err := h.metadata.ReidentifyItem(r.Context(), itemID, provider, externalID, req.UnlockAll)
	if err != nil {
		return MetadataDocument{}, err
	}
	if locks == nil {
		locks = []string{}
	}
	return MetadataDocument{
		ItemID:       itemID,
		Metadata:     canon,
		LockedFields: locks,
	}, nil
}

func (h *Handler) handleUnlockMetadataFields(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req UnlockMetadataFieldsRequest, audit *httpedge.AuditScope) (MetadataDocument, error) {
	if h.metadata == nil {
		return MetadataDocument{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return MetadataDocument{}, httpedge.BadRequest("invalid itemId")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", itemID))
	cleanFields := make([]string, 0, len(req.Fields))
	for _, f := range req.Fields {
		if trimmed := strings.TrimSpace(f); trimmed != "" {
			cleanFields = append(cleanFields, trimmed)
		}
	}
	if !req.UnlockAll && len(cleanFields) == 0 {
		return MetadataDocument{}, httpedge.BadRequest("fields must be non-empty unless unlock_all is true")
	}
	var (
		stored metadata.StoredMetadata
		err    error
	)
	if req.UnlockAll {
		stored, err = h.metadata.UnlockAllFields(r.Context(), itemID)
	} else {
		stored, err = h.metadata.UnlockFields(r.Context(), itemID, cleanFields)
	}
	if err != nil {
		return MetadataDocument{}, err
	}
	return toMetadataDocument(stored), nil
}

func (h *Handler) handleGetMetadata(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (MetadataDocument, error) {
	if h.metadata == nil {
		return MetadataDocument{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return MetadataDocument{}, httpedge.BadRequest("invalid itemId")
	}
	stored, err := h.metadata.Get(r.Context(), itemID)
	if err != nil {
		return MetadataDocument{}, err
	}
	return toMetadataDocument(stored), nil
}

func (h *Handler) handleUpdateMetadata(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req UpdateMetadataRequest, audit *httpedge.AuditScope) (MetadataDocument, error) {
	if h.metadata == nil {
		return MetadataDocument{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return MetadataDocument{}, httpedge.BadRequest("invalid itemId")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", itemID))
	if req.Metadata.Format == "" {
		req.Metadata.Format = metacodec.FormatTag
	}
	if req.Metadata.Version == 0 {
		req.Metadata.Version = metacodec.FormatVersion
	}
	if err := req.Metadata.Validate(); err != nil {
		return MetadataDocument{}, err
	}
	stored, err := h.metadata.UpdateManual(r.Context(), itemID, req.Metadata, req.LockFields)
	if err != nil {
		return MetadataDocument{}, err
	}
	return toMetadataDocument(stored), nil
}

func (h *Handler) handleImportMetadata(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (MetadataDocument, error) {
	if h.metadata == nil {
		return MetadataDocument{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return MetadataDocument{}, httpedge.BadRequest("invalid itemId")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", itemID))
	format := normalizeMetadataFormat(r.URL.Query().Get("format"))
	var body io.Reader = bytes.NewReader(nil)
	if r.Body != nil {
		body = io.LimitReader(r.Body, maxImportBodyBytes)
	}
	stored, err := h.metadata.ImportReader(r.Context(), itemID, format, body)
	if err != nil {
		return MetadataDocument{}, err
	}
	return toMetadataDocument(stored), nil
}

func (h *Handler) handleUploadItemArtwork(w http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (MetadataDocument, error) {
	if h.metadata == nil {
		return MetadataDocument{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return MetadataDocument{}, httpedge.BadRequest("invalid itemId")
	}
	slot := strings.ToLower(strings.TrimSpace(r.PathValue("slot")))
	audit.SetTarget(fmt.Sprintf("item:%d:artwork:%s", itemID, slot))
	if !isSupportedArtworkSlot(slot) {
		return MetadataDocument{}, httpedge.BadRequest(fmt.Sprintf("unsupported artwork slot %q", slot))
	}

	data, apiErr := readArtworkUploadBody(w, r)
	if apiErr != nil {
		return MetadataDocument{}, apiErr
	}

	stored, err := h.metadata.UploadArtwork(r.Context(), itemID, slot, data)
	if err != nil {
		return MetadataDocument{}, err
	}
	return toMetadataDocument(stored), nil
}

func (h *Handler) handleDeleteItemArtwork(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (MetadataDocument, error) {
	if h.metadata == nil {
		return MetadataDocument{}, httpedge.ServiceUnavailable("metadata service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return MetadataDocument{}, httpedge.BadRequest("invalid itemId")
	}
	slot := strings.ToLower(strings.TrimSpace(r.PathValue("slot")))
	audit.SetTarget(fmt.Sprintf("item:%d:artwork:%s", itemID, slot))
	if !isSupportedArtworkSlot(slot) {
		return MetadataDocument{}, httpedge.BadRequest(fmt.Sprintf("unsupported artwork slot %q", slot))
	}

	stored, err := h.metadata.DeleteArtwork(r.Context(), itemID, slot)
	if err != nil {
		return MetadataDocument{}, err
	}
	return toMetadataDocument(stored), nil
}

func readArtworkUploadBody(w http.ResponseWriter, r *http.Request) ([]byte, *httpedge.APIError) {
	if r.Body == nil {
		return nil, httpedge.NewError(http.StatusBadRequest, "invalid_image", "artwork image payload is required")
	}
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if strings.HasPrefix(ct, "multipart/form-data") {
		r.Body = http.MaxBytesReader(w, r.Body, maxArtworkUploadBytes+(64<<10))
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			var maxErr *http.MaxBytesError
			if errors.As(err, &maxErr) {
				return nil, httpedge.NewError(http.StatusRequestEntityTooLarge, "payload_too_large", "artwork image exceeds 32 MiB limit")
			}
			return nil, httpedge.BadRequest("invalid multipart artwork payload")
		}
		if r.MultipartForm != nil {
			defer func() { _ = r.MultipartForm.RemoveAll() }()
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			return nil, httpedge.BadRequest("multipart field \"file\" is required")
		}
		defer func() { _ = file.Close() }()
		data, err := io.ReadAll(io.LimitReader(file, maxArtworkUploadBytes+1))
		if err != nil {
			return nil, httpedge.BadRequest("failed to read artwork upload")
		}
		if int64(len(data)) > maxArtworkUploadBytes {
			return nil, httpedge.NewError(http.StatusRequestEntityTooLarge, "payload_too_large", "artwork image exceeds 32 MiB limit")
		}
		if len(data) == 0 {
			return nil, httpedge.NewError(http.StatusBadRequest, "invalid_image", "artwork image payload is empty")
		}
		return data, nil
	}

	data, err := io.ReadAll(io.LimitReader(r.Body, maxArtworkUploadBytes+1))
	if err != nil {
		return nil, httpedge.BadRequest("failed to read artwork upload")
	}
	if int64(len(data)) > maxArtworkUploadBytes {
		return nil, httpedge.NewError(http.StatusRequestEntityTooLarge, "payload_too_large", "artwork image exceeds 32 MiB limit")
	}
	if len(data) == 0 {
		return nil, httpedge.NewError(http.StatusBadRequest, "invalid_image", "artwork image payload is empty")
	}
	return data, nil
}

func isSupportedArtworkSlot(slot string) bool {
	switch slot {
	case "poster", "backdrop", "logo", "thumb", "banner", "clearart":
		return true
	default:
		return false
	}
}

func normalizeMetadataFormat(raw string) string {
	f := strings.ToLower(strings.TrimSpace(raw))
	if f == "" {
		return "emby_nfo"
	}
	return f
}

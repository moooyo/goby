package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/catalog/diagnostics"
	"github.com/moooyo/goby/internal/core/identity"
)

const (
	defaultMediaDiagnosticsLimit = 50
	maxMediaDiagnosticsLimit     = 200
	defaultReprobeLibraryLimit   = 500
	maxReprobeLibraryLimit       = 2000
)

var (
	// ErrDiagnosticTargetNotFound indicates the target asset, library, or catalog item does not exist.
	ErrDiagnosticTargetNotFound = errors.New("adminapi: diagnostic target not found")
	// ErrInvalidMediaDiagnosticsRequest indicates an invalid diagnostics filter or reprobe scope.
	ErrInvalidMediaDiagnosticsRequest = errors.New("adminapi: invalid media diagnostics request")
)

// MediaDiagnosticsSummary aggregates library or server-wide media health counts.
type MediaDiagnosticsSummary struct {
	UnmatchedItems      int `json:"unmatched_items"`
	MissingArtworkItems int `json:"missing_artwork_items"`
	ProbeFailedAssets   int `json:"probe_failed_assets"`
	ProbePendingAssets  int `json:"probe_pending_assets"`
	MissingAssets       int `json:"missing_assets"`
	OrphanAssets        int `json:"orphan_assets"`
	DuplicateGroups     int `json:"duplicate_groups"`
}

// MediaDiagnosticEntry describes one catalog item or media asset flagged by diagnostics.
type MediaDiagnosticEntry struct {
	ItemID          int64     `json:"item_id,omitempty"`
	LibraryID       int64     `json:"library_id"`
	LibraryName     string    `json:"library_name"`
	Kind            string    `json:"kind,omitempty"`
	Title           string    `json:"title,omitempty"`
	ReleaseYear     int       `json:"release_year,omitempty"`
	AssetID         int64     `json:"asset_id,omitempty"`
	VersionID       int64     `json:"version_id,omitempty"`
	RelPath         string    `json:"rel_path,omitempty"`
	Status          string    `json:"status,omitempty"`
	ProbeSource     string    `json:"probe_source,omitempty"`
	DurationMS      int64     `json:"duration_ms,omitempty"`
	FileSize        int64     `json:"file_size,omitempty"`
	HasPoster       bool      `json:"has_poster"`
	HasOverview     bool      `json:"has_overview"`
	ExternalIDCount int       `json:"external_id_count"`
	Issues          []string  `json:"issues"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// MediaDuplicateItem describes one catalog item participating in a duplicate group.
type MediaDuplicateItem struct {
	ItemID       int64  `json:"item_id"`
	Title        string `json:"title"`
	ReleaseYear  int    `json:"release_year,omitempty"`
	VersionCount int    `json:"version_count"`
	AssetCount   int    `json:"asset_count"`
	RelPath      string `json:"rel_path,omitempty"`
	HasPoster    bool   `json:"has_poster"`
}

// MediaDuplicateGroup describes two or more active catalog items that appear to represent the same work.
type MediaDuplicateGroup struct {
	MatchType   string               `json:"match_type"`
	MatchKey    string               `json:"match_key"`
	LibraryID   int64                `json:"library_id"`
	LibraryName string               `json:"library_name"`
	Kind        string               `json:"kind"`
	Items       []MediaDuplicateItem `json:"items"`
}

// MediaDiagnosticsFilter parameterizes GET /admin/v1/diagnostics/media.
type MediaDiagnosticsFilter struct {
	LibraryID int64
	Category  string
	Kind      string
	Query     string
	Limit     int
	Offset    int
}

// MediaDiagnosticsReport is returned by GET /admin/v1/diagnostics/media.
type MediaDiagnosticsReport struct {
	Summary    MediaDiagnosticsSummary `json:"summary"`
	Category   string                  `json:"category"`
	Total      int                     `json:"total"`
	Limit      int                     `json:"limit"`
	Offset     int                     `json:"offset"`
	Items      []MediaDiagnosticEntry  `json:"items"`
	Duplicates []MediaDuplicateGroup   `json:"duplicates"`
}

// ReprobeAssetResponse is returned by POST /admin/v1/assets/{assetId}/reprobe (202 Accepted).
type ReprobeAssetResponse struct {
	AssetID   int64  `json:"asset_id"`
	LibraryID int64  `json:"library_id"`
	RelPath   string `json:"rel_path"`
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	Enqueued  bool   `json:"enqueued"`
}

// ReprobeLibraryRequest is the optional JSON payload for POST /admin/v1/libraries/{libraryId}/reprobe.
type ReprobeLibraryRequest struct {
	Scope string `json:"scope,omitempty"`
	Limit int    `json:"limit,omitempty"`
}

// ReprobeLibraryResponse is returned by POST /admin/v1/libraries/{libraryId}/reprobe (202 Accepted).
type ReprobeLibraryResponse struct {
	LibraryID     int64  `json:"library_id"`
	Scope         string `json:"scope"`
	MatchedAssets int    `json:"matched_assets"`
	JobsEnqueued  int    `json:"jobs_enqueued"`
	Kind          string `json:"kind"`
}

// RescrapeItemResponse is returned by POST /admin/v1/items/{itemId}/rescrape (202 Accepted).
type RescrapeItemResponse struct {
	ItemID    int64  `json:"item_id"`
	LibraryID int64  `json:"library_id"`
	RelPath   string `json:"rel_path,omitempty"`
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	Enqueued  bool   `json:"enqueued"`
}

// ReimportSidecarsResponse is returned by POST /admin/v1/items/{itemId}/reimport-sidecars (202 Accepted).
type ReimportSidecarsResponse struct {
	ItemID    int64  `json:"item_id"`
	LibraryID int64  `json:"library_id"`
	RelPath   string `json:"rel_path,omitempty"`
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	Enqueued  bool   `json:"enqueued"`
}

// MediaDiagnosticsAdmin abstracts media health inspection, probe retry, online
// item rescrape, and explicit local sidecar re-import orchestration without
// coupling adminapi to SQL or concrete storage implementations.
type MediaDiagnosticsAdmin interface {
	QueryMediaDiagnostics(ctx context.Context, filter MediaDiagnosticsFilter) (MediaDiagnosticsReport, error)
	ReprobeAsset(ctx context.Context, assetID int64) (ReprobeAssetResponse, error)
	ReprobeLibrary(ctx context.Context, libraryID int64, scope string, limit int) (ReprobeLibraryResponse, error)
	RescrapeItem(ctx context.Context, itemID int64) (RescrapeItemResponse, error)
	ReimportItemSidecars(ctx context.Context, itemID int64) (ReimportSidecarsResponse, error)
}

func (h *Handler) handleMediaDiagnostics(w http.ResponseWriter, r *http.Request, _ identity.Principal) {
	if h.mediaDiagnostics == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media diagnostics unavailable")
		return
	}

	q := r.URL.Query()

	var libraryID int64
	if rawLib := strings.TrimSpace(q.Get("library_id")); rawLib != "" {
		parsed, ok := parsePositiveID(rawLib)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request", "library_id must be a positive integer")
			return
		}
		libraryID = parsed
	}

	category, ok := diagnostics.NormalizeDiagnosticsCategory(q.Get("category"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"category must be one of unmatched|missing_artwork|probe_failed|probe_pending|missing_files|duplicates")
		return
	}

	kind, ok := diagnostics.NormalizeDiagnosticsKind(q.Get("kind"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request",
			"kind must be one of movie|series|season|episode|album|track|other")
		return
	}

	limit := defaultMediaDiagnosticsLimit
	if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "limit must be a positive integer")
			return
		}
		limit = parsed
	}
	if limit > maxMediaDiagnosticsLimit {
		limit = maxMediaDiagnosticsLimit
	}

	offset := 0
	if rawOffset := strings.TrimSpace(q.Get("offset")); rawOffset != "" {
		parsed, err := strconv.Atoi(rawOffset)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request", "offset must be a non-negative integer")
			return
		}
		offset = parsed
	}

	report, err := h.mediaDiagnostics.QueryMediaDiagnostics(r.Context(), MediaDiagnosticsFilter{
		LibraryID: libraryID,
		Category:  category,
		Kind:      kind,
		Query:     strings.TrimSpace(q.Get("q")),
		Limit:     limit,
		Offset:    offset,
	})
	if err != nil {
		writeMediaDiagnosticsError(w, err, "failed to query media diagnostics")
		return
	}

	if report.Category == "" {
		report.Category = category
	}
	if report.Limit == 0 {
		report.Limit = limit
	}
	if report.Items == nil {
		report.Items = []MediaDiagnosticEntry{}
	}
	for i := range report.Items {
		if report.Items[i].Issues == nil {
			report.Items[i].Issues = []string{}
		}
	}
	if report.Duplicates == nil {
		report.Duplicates = []MediaDuplicateGroup{}
	}
	for i := range report.Duplicates {
		if report.Duplicates[i].Items == nil {
			report.Duplicates[i].Items = []MediaDuplicateItem{}
		}
	}

	writeJSON(w, http.StatusOK, report)
}

func (h *Handler) handleReprobeAsset(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.mediaDiagnostics == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media diagnostics unavailable")
		h.audit(w, r, principal, "asset.reprobe", "", http.StatusServiceUnavailable)
		return
	}
	assetID, ok := parsePositiveID(r.PathValue("assetId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid assetId")
		h.audit(w, r, principal, "asset.reprobe", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("asset:%d", assetID)

	resp, err := h.mediaDiagnostics.ReprobeAsset(r.Context(), assetID)
	if err != nil {
		status := writeMediaDiagnosticsError(w, err, "failed to enqueue asset reprobe")
		h.audit(w, r, principal, "asset.reprobe", target, status)
		return
	}

	writeJSON(w, http.StatusAccepted, resp)
	h.audit(w, r, principal, "asset.reprobe", target, http.StatusAccepted)
}

func (h *Handler) handleReprobeLibrary(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.mediaDiagnostics == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media diagnostics unavailable")
		h.audit(w, r, principal, "library.reprobe", "", http.StatusServiceUnavailable)
		return
	}
	libraryID, ok := parsePositiveID(r.PathValue("libraryId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid libraryId")
		h.audit(w, r, principal, "library.reprobe", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("library:%d", libraryID)

	var req ReprobeLibraryRequest
	if err := decodeJSONBody(w, r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid library reprobe payload")
		h.audit(w, r, principal, "library.reprobe", target, http.StatusBadRequest)
		return
	}

	rawScope := strings.TrimSpace(req.Scope)
	if rawScope == "" {
		rawScope = strings.TrimSpace(r.URL.Query().Get("scope"))
	}
	scope, ok := diagnostics.NormalizeReprobeScope(rawScope)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "scope must be one of failed|pending|all")
		h.audit(w, r, principal, "library.reprobe", target, http.StatusBadRequest)
		return
	}

	limit := req.Limit
	if limit < 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "limit must be a positive integer")
		h.audit(w, r, principal, "library.reprobe", target, http.StatusBadRequest)
		return
	}
	if limit == 0 {
		if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
			parsed, err := strconv.Atoi(rawLimit)
			if err != nil || parsed <= 0 {
				writeError(w, http.StatusBadRequest, "invalid_request", "limit must be a positive integer")
				h.audit(w, r, principal, "library.reprobe", target, http.StatusBadRequest)
				return
			}
			limit = parsed
		} else {
			limit = defaultReprobeLibraryLimit
		}
	}
	if limit > maxReprobeLibraryLimit {
		limit = maxReprobeLibraryLimit
	}

	resp, err := h.mediaDiagnostics.ReprobeLibrary(r.Context(), libraryID, scope, limit)
	if err != nil {
		status := writeMediaDiagnosticsError(w, err, "failed to enqueue library reprobe")
		h.audit(w, r, principal, "library.reprobe", target, status)
		return
	}

	writeJSON(w, http.StatusAccepted, resp)
	h.audit(w, r, principal, "library.reprobe", target, http.StatusAccepted)
}

func (h *Handler) handleRescrapeItem(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.mediaDiagnostics == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media diagnostics unavailable")
		h.audit(w, r, principal, "item.rescrape", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "item.rescrape", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)

	resp, err := h.mediaDiagnostics.RescrapeItem(r.Context(), itemID)
	if err != nil {
		status := writeMediaDiagnosticsError(w, err, "failed to enqueue item rescrape")
		h.audit(w, r, principal, "item.rescrape", target, status)
		return
	}

	writeJSON(w, http.StatusAccepted, resp)
	h.audit(w, r, principal, "item.rescrape", target, http.StatusAccepted)
}

func (h *Handler) handleReimportItemSidecars(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.mediaDiagnostics == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "media diagnostics unavailable")
		h.audit(w, r, principal, "item.reimport_sidecars", "", http.StatusServiceUnavailable)
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		h.audit(w, r, principal, "item.reimport_sidecars", "", http.StatusBadRequest)
		return
	}
	target := fmt.Sprintf("item:%d", itemID)

	resp, err := h.mediaDiagnostics.ReimportItemSidecars(r.Context(), itemID)
	if err != nil {
		status := writeMediaDiagnosticsError(w, err, "failed to enqueue local sidecar re-import")
		h.audit(w, r, principal, "item.reimport_sidecars", target, status)
		return
	}

	writeJSON(w, http.StatusAccepted, resp)
	h.audit(w, r, principal, "item.reimport_sidecars", target, http.StatusAccepted)
}

func writeMediaDiagnosticsError(w http.ResponseWriter, err error, fallbackMsg string) int {
	switch {
	case errors.Is(err, ErrDiagnosticTargetNotFound), errors.Is(err, catalog.ErrNotFound):
		writeError(w, http.StatusNotFound, "not_found", "requested media diagnostic target not found")
		return http.StatusNotFound
	case errors.Is(err, ErrInvalidMediaDiagnosticsRequest), errors.Is(err, diagnostics.ErrInvalidDiagnosticsFilter):
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return http.StatusBadRequest
	default:
		writeError(w, http.StatusInternalServerError, "internal_error", fallbackMsg)
		return http.StatusInternalServerError
	}
}

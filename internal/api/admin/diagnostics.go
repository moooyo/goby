package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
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

// Re-export diagnostics DTOs so adminapi shares the canonical wire types
// without duplicating structs or copy adapters.
type (
	MediaDiagnosticsSummary = diagnostics.MediaDiagnosticsSummary
	MediaDiagnosticEntry    = diagnostics.MediaDiagnosticEntry
	MediaDuplicateItem      = diagnostics.MediaDuplicateItem
	MediaDuplicateGroup     = diagnostics.MediaDuplicateGroup
	MediaDiagnosticsFilter  = diagnostics.MediaDiagnosticsFilter
	MediaDiagnosticsReport  = diagnostics.MediaDiagnosticsReport
)

// AssetJobEnqueueResponse is returned by the asset reprobe and analysis endpoints.
type AssetJobEnqueueResponse struct {
	AssetID   int64  `json:"asset_id"`
	LibraryID int64  `json:"library_id"`
	RelPath   string `json:"rel_path"`
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	Enqueued  bool   `json:"enqueued"`
}

// ReprobeAssetResponse describes a queued asset probe.
type ReprobeAssetResponse = AssetJobEnqueueResponse

// ReprobeLibraryRequest is the optional JSON payload for POST /admin/v1/libraries/{libraryId}/reprobe.
type ReprobeLibraryRequest struct {
	Scope        string `json:"scope,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	AfterAssetID int64  `json:"after_asset_id,omitempty"`
}

// ReprobeLibraryResponse is returned by POST /admin/v1/libraries/{libraryId}/reprobe (202 Accepted).
type ReprobeLibraryResponse struct {
	LibraryID        int64  `json:"library_id"`
	Scope            string `json:"scope"`
	MatchedAssets    int    `json:"matched_assets"`
	JobsEnqueued     int    `json:"jobs_enqueued"`
	Kind             string `json:"kind"`
	NextAfterAssetID int64  `json:"next_after_asset_id,omitempty"`
}

// ItemJobEnqueueResponse is returned by item-scoped background job enqueue
// endpoints (POST /admin/v1/items/{itemId}/rescrape and /reimport-sidecars).
type ItemJobEnqueueResponse struct {
	ItemID    int64  `json:"item_id"`
	LibraryID int64  `json:"library_id"`
	RelPath   string `json:"rel_path,omitempty"`
	JobID     int64  `json:"job_id"`
	Kind      string `json:"kind"`
	Enqueued  bool   `json:"enqueued"`
}

// RescrapeItemResponse is returned by POST /admin/v1/items/{itemId}/rescrape (202 Accepted).
type RescrapeItemResponse = ItemJobEnqueueResponse

// ReimportSidecarsResponse is returned by POST /admin/v1/items/{itemId}/reimport-sidecars (202 Accepted).
type ReimportSidecarsResponse = ItemJobEnqueueResponse

// MediaDiagnosticsAdmin abstracts media health inspection, probe retry, online
// item rescrape, and explicit local sidecar re-import orchestration without
// coupling adminapi to SQL or concrete storage implementations.
type MediaDiagnosticsAdmin interface {
	QueryMediaDiagnostics(ctx context.Context, filter MediaDiagnosticsFilter) (MediaDiagnosticsReport, error)
	AnalyzeAsset(ctx context.Context, assetID int64) (AssetJobEnqueueResponse, error)
	ReprobeAsset(ctx context.Context, assetID int64) (ReprobeAssetResponse, error)
	ReprobeLibrary(ctx context.Context, libraryID int64, scope string, limit int) (ReprobeLibraryResponse, error)
	RescrapeItem(ctx context.Context, itemID int64) (RescrapeItemResponse, error)
	ReimportItemSidecars(ctx context.Context, itemID int64) (ReimportSidecarsResponse, error)
}

// CursorReprobeDiagnosticsAdmin is an optional extension of MediaDiagnosticsAdmin
// supporting keyset cursor pagination via afterAssetID for library reprobe.
type CursorReprobeDiagnosticsAdmin interface {
	ReprobeLibraryAfter(ctx context.Context, libraryID int64, scope string, afterAssetID int64, limit int) (ReprobeLibraryResponse, error)
}

func (h *Handler) handleMediaDiagnostics(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody) (MediaDiagnosticsReport, error) {
	if h.mediaDiagnostics == nil {
		return MediaDiagnosticsReport{}, httpedge.ServiceUnavailable("media diagnostics unavailable")
	}

	q := r.URL.Query()

	var libraryID int64
	if rawLib := strings.TrimSpace(q.Get("library_id")); rawLib != "" {
		parsed, ok := httpedge.ParsePositiveID(rawLib)
		if !ok {
			return MediaDiagnosticsReport{}, httpedge.BadRequest("library_id must be a positive integer")
		}
		libraryID = parsed
	}

	category, ok := diagnostics.NormalizeDiagnosticsCategory(q.Get("category"))
	if !ok {
		return MediaDiagnosticsReport{}, httpedge.BadRequest("category must be one of unmatched|missing_artwork|probe_failed|probe_pending|missing_files|duplicates")
	}

	kind, ok := diagnostics.NormalizeDiagnosticsKind(q.Get("kind"))
	if !ok {
		return MediaDiagnosticsReport{}, httpedge.BadRequest("kind must be one of movie|series|season|episode|album|track|other")
	}

	limit, ok := httpedge.ParseIntQuery(r, "limit", defaultMediaDiagnosticsLimit, 0, maxMediaDiagnosticsLimit)
	if !ok || limit <= 0 {
		return MediaDiagnosticsReport{}, httpedge.BadRequest("limit must be a positive integer")
	}

	offset, ok := httpedge.ParseIntQuery(r, "offset", 0, -1, 0)
	if !ok || offset < 0 {
		return MediaDiagnosticsReport{}, httpedge.BadRequest("offset must be a non-negative integer")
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
		return MediaDiagnosticsReport{}, err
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
	return report, nil
}

func (h *Handler) handleAnalyzeAsset(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (AssetJobEnqueueResponse, error) {
	if h.mediaDiagnostics == nil {
		return AssetJobEnqueueResponse{}, httpedge.ServiceUnavailable("media analysis unavailable")
	}
	assetID, ok := httpedge.ParsePositiveID(r.PathValue("assetId"))
	if !ok {
		return AssetJobEnqueueResponse{}, httpedge.BadRequest("invalid assetId")
	}
	audit.SetTarget(fmt.Sprintf("asset:%d", assetID))
	return h.mediaDiagnostics.AnalyzeAsset(r.Context(), assetID)
}

func (h *Handler) handleReprobeAsset(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (ReprobeAssetResponse, error) {
	if h.mediaDiagnostics == nil {
		return ReprobeAssetResponse{}, httpedge.ServiceUnavailable("media diagnostics unavailable")
	}
	assetID, ok := httpedge.ParsePositiveID(r.PathValue("assetId"))
	if !ok {
		return ReprobeAssetResponse{}, httpedge.BadRequest("invalid assetId")
	}
	audit.SetTarget(fmt.Sprintf("asset:%d", assetID))
	return h.mediaDiagnostics.ReprobeAsset(r.Context(), assetID)
}

func (h *Handler) handleReprobeLibrary(_ http.ResponseWriter, r *http.Request, _ identity.Principal, req ReprobeLibraryRequest, audit *httpedge.AuditScope) (ReprobeLibraryResponse, error) {
	if h.mediaDiagnostics == nil {
		return ReprobeLibraryResponse{}, httpedge.ServiceUnavailable("media diagnostics unavailable")
	}
	libraryID, ok := httpedge.ParsePositiveID(r.PathValue("libraryId"))
	if !ok {
		return ReprobeLibraryResponse{}, httpedge.BadRequest("invalid libraryId")
	}
	audit.SetTarget(fmt.Sprintf("library:%d", libraryID))

	rawScope := strings.TrimSpace(req.Scope)
	if rawScope == "" {
		rawScope = strings.TrimSpace(r.URL.Query().Get("scope"))
	}
	scope, ok := diagnostics.NormalizeReprobeScope(rawScope)
	if !ok {
		return ReprobeLibraryResponse{}, httpedge.BadRequest("scope must be one of failed|pending|all")
	}

	limit := req.Limit
	if limit < 0 {
		return ReprobeLibraryResponse{}, httpedge.BadRequest("limit must be a positive integer")
	}
	if limit == 0 {
		var ok bool
		limit, ok = httpedge.ParseIntQuery(r, "limit", defaultReprobeLibraryLimit, 0, maxReprobeLibraryLimit)
		if !ok || limit <= 0 {
			return ReprobeLibraryResponse{}, httpedge.BadRequest("limit must be a positive integer")
		}
	} else if limit > maxReprobeLibraryLimit {
		limit = maxReprobeLibraryLimit
	}

	afterAssetID := req.AfterAssetID
	if afterAssetID < 0 {
		return ReprobeLibraryResponse{}, httpedge.BadRequest("after_asset_id must be a non-negative integer")
	}
	if afterAssetID == 0 {
		if rawAfter := strings.TrimSpace(r.URL.Query().Get("after_asset_id")); rawAfter != "" {
			parsed, err := strconv.ParseInt(rawAfter, 10, 64)
			if err != nil || parsed < 0 {
				return ReprobeLibraryResponse{}, httpedge.BadRequest("after_asset_id must be a non-negative integer")
			}
			afterAssetID = parsed
		}
	}

	if cursorAdmin, ok := h.mediaDiagnostics.(CursorReprobeDiagnosticsAdmin); ok {
		return cursorAdmin.ReprobeLibraryAfter(r.Context(), libraryID, scope, afterAssetID, limit)
	}
	if afterAssetID > 0 {
		return ReprobeLibraryResponse{}, httpedge.BadRequest("after_asset_id is not supported")
	}
	return h.mediaDiagnostics.ReprobeLibrary(r.Context(), libraryID, scope, limit)
}

func (h *Handler) handleRescrapeItem(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (RescrapeItemResponse, error) {
	if h.mediaDiagnostics == nil {
		return RescrapeItemResponse{}, httpedge.ServiceUnavailable("media diagnostics unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return RescrapeItemResponse{}, httpedge.BadRequest("invalid itemId")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", itemID))
	return h.mediaDiagnostics.RescrapeItem(r.Context(), itemID)
}

func (h *Handler) handleReimportItemSidecars(_ http.ResponseWriter, r *http.Request, _ identity.Principal, _ httpedge.NoBody, audit *httpedge.AuditScope) (ReimportSidecarsResponse, error) {
	if h.mediaDiagnostics == nil {
		return ReimportSidecarsResponse{}, httpedge.ServiceUnavailable("media diagnostics unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return ReimportSidecarsResponse{}, httpedge.BadRequest("invalid itemId")
	}
	audit.SetTarget(fmt.Sprintf("item:%d", itemID))
	return h.mediaDiagnostics.ReimportItemSidecars(r.Context(), itemID)
}

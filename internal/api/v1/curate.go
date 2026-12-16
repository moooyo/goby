package apiv1

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

const (
	maxTextSubtitleUploadBytes = 4 << 20  // 4 MiB raw text subtitle (.srt/.vtt/.ass/.ssa)
	maxPgsSubtitleUploadBytes  = 10 << 20 // 10 MiB raw Blu-ray PGS (.sup)
	maxSubtitleRequestBytes    = 16 << 20 // 16 MiB JSON wrapper for base64 payload
)

// ManualMarkerKind enumerates editable marker kinds for manual calibration.
type ManualMarkerKind string

// ExternalSubtitleUpload carries validated admin-uploaded external subtitle data.
type ExternalSubtitleUpload struct {
	Codec     string
	Language  string
	Title     string
	IsDefault bool
	IsForced  bool
	Data      []byte
}

// MediaCurator persists admin-only manual marker calibrations and external
// subtitle uploads, invalidating item detail caches and emitting catalog deltas.
type MediaCurator interface {
	UpsertManualMarker(ctx context.Context, itemID, libraryID, assetID int64, marker catalog.MediaMarker) (catalog.MediaMarker, error)
	DeleteMarker(ctx context.Context, itemID, libraryID, assetID int64, kind string) error
	AddExternalSubtitle(ctx context.Context, itemID, libraryID, assetID int64, upload ExternalSubtitleUpload) (catalog.MediaStream, error)
}

// UpsertMarkerRequest defines the JSON payload for PUT /api/v1/items/{itemId}/markers.
type UpsertMarkerRequest struct {
	AssetID int64            `json:"asset_id,omitempty"`
	Kind    ManualMarkerKind `json:"kind"`
	StartMS int64            `json:"start_ms"`
	EndMS   int64            `json:"end_ms"`
	Title   string           `json:"title,omitempty"`
}

// UploadExternalSubtitleRequest defines the JSON payload for POST /api/v1/items/{itemId}/subtitles.
type UploadExternalSubtitleRequest struct {
	AssetID       int64  `json:"asset_id,omitempty"`
	Codec         string `json:"codec"`
	Language      string `json:"language,omitempty"`
	Title         string `json:"title,omitempty"`
	IsDefault     bool   `json:"is_default,omitempty"`
	IsForced      bool   `json:"is_forced,omitempty"`
	ContentBase64 string `json:"content_base64"`
}

func (h *Handler) handleUpsertMarker(_ http.ResponseWriter, r *http.Request, principal identity.Principal, req UpsertMarkerRequest) (catalog.MediaMarker, error) {
	if h.catalog == nil || h.curator == nil {
		return catalog.MediaMarker{}, httpedge.ServiceUnavailable("curation service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return catalog.MediaMarker{}, httpedge.BadRequest("invalid itemId")
	}
	kind := strings.ToLower(strings.TrimSpace(string(req.Kind)))
	switch kind {
	case "intro", "credits", "recap":
	default:
		return catalog.MediaMarker{}, httpedge.BadRequest("kind must be intro, credits, or recap")
	}
	if req.StartMS < 0 || req.EndMS <= req.StartMS {
		return catalog.MediaMarker{}, httpedge.BadRequest("end_ms must be greater than start_ms (>= 0)")
	}

	detail, err := h.catalog.GetDetailStatic(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		return catalog.MediaMarker{}, err
	}
	asset, found := selectDownloadAsset(detail, 0, req.AssetID)
	if !found {
		return catalog.MediaMarker{}, httpedge.NotFound("no media asset found for item")
	}

	saved, err := h.curator.UpsertManualMarker(r.Context(), detail.ID, detail.LibraryID, asset.ID, catalog.MediaMarker{
		AssetID: asset.ID,
		Kind:    kind,
		StartMS: req.StartMS,
		EndMS:   req.EndMS,
		Title:   strings.TrimSpace(req.Title),
		Source:  "manual",
	})
	if err != nil {
		return catalog.MediaMarker{}, httpedge.InternalError("failed to save manual marker")
	}
	return saved, nil
}

func (h *Handler) handleDeleteMarker(_ http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (httpedge.NoBody, error) {
	if h.catalog == nil || h.curator == nil {
		return httpedge.NoBody{}, httpedge.ServiceUnavailable("curation service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return httpedge.NoBody{}, httpedge.BadRequest("invalid itemId")
	}
	kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
	switch kind {
	case "intro", "credits", "recap":
	default:
		return httpedge.NoBody{}, httpedge.BadRequest("kind must be intro, credits, or recap")
	}

	var requestedAssetID int64
	if raw := strings.TrimSpace(r.URL.Query().Get("asset_id")); raw != "" {
		id, valid := httpedge.ParsePositiveID(raw)
		if !valid {
			return httpedge.NoBody{}, httpedge.BadRequest("invalid asset_id parameter")
		}
		requestedAssetID = id
	}

	detail, err := h.catalog.GetDetailStatic(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		return httpedge.NoBody{}, err
	}
	asset, found := selectDownloadAsset(detail, 0, requestedAssetID)
	if !found {
		return httpedge.NoBody{}, httpedge.NotFound("no media asset found for item")
	}

	if err := h.curator.DeleteMarker(r.Context(), detail.ID, detail.LibraryID, asset.ID, kind); err != nil {
		return httpedge.NoBody{}, httpedge.InternalError("failed to delete marker")
	}
	return httpedge.NoBody{}, nil
}

func (h *Handler) handleUploadExternalSubtitle(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (catalog.MediaStream, error) {
	if h.catalog == nil || h.curator == nil {
		return catalog.MediaStream{}, httpedge.ServiceUnavailable("curation service unavailable")
	}
	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return catalog.MediaStream{}, httpedge.BadRequest("invalid itemId")
	}

	// Custom 16 MiB body cap for base64-encoded PGS subtitle uploads.
	limited := http.MaxBytesReader(w, r.Body, maxSubtitleRequestBytes)
	bodyBytes, err := io.ReadAll(limited)
	if err != nil {
		return catalog.MediaStream{}, httpedge.NewError(http.StatusRequestEntityTooLarge, "payload_too_large", "subtitle upload payload too large")
	}
	var req UploadExternalSubtitleRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		return catalog.MediaStream{}, httpedge.BadRequest("invalid subtitle upload JSON payload")
	}

	codec, ok := normalizeSubtitleUploadCodec(req.Codec)
	if !ok {
		return catalog.MediaStream{}, httpedge.BadRequest("unsupported subtitle codec (supported: srt, vtt, ass, ssa, pgs, sup)")
	}

	rawBase64 := strings.TrimSpace(req.ContentBase64)
	if rawBase64 == "" {
		return catalog.MediaStream{}, httpedge.BadRequest("content_base64 is required")
	}
	data, err := base64.StdEncoding.DecodeString(rawBase64)
	if err != nil || len(data) == 0 {
		return catalog.MediaStream{}, httpedge.BadRequest("content_base64 must be valid non-empty base64")
	}

	maxSize := maxTextSubtitleUploadBytes
	if codec == "pgs" {
		maxSize = maxPgsSubtitleUploadBytes
	}
	if len(data) > maxSize {
		return catalog.MediaStream{}, httpedge.NewError(http.StatusRequestEntityTooLarge, "payload_too_large", "subtitle file exceeds maximum allowed size")
	}

	detail, err := h.catalog.GetDetailStatic(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		return catalog.MediaStream{}, err
	}
	asset, found := selectDownloadAsset(detail, 0, req.AssetID)
	if !found {
		return catalog.MediaStream{}, httpedge.NotFound("no media asset found for item")
	}

	stream, err := h.curator.AddExternalSubtitle(r.Context(), detail.ID, detail.LibraryID, asset.ID, ExternalSubtitleUpload{
		Codec:     codec,
		Language:  strings.ToLower(strings.TrimSpace(req.Language)),
		Title:     strings.TrimSpace(req.Title),
		IsDefault: req.IsDefault,
		IsForced:  req.IsForced,
		Data:      data,
	})
	if err != nil {
		return catalog.MediaStream{}, httpedge.InternalError("failed to store external subtitle")
	}
	return stream, nil
}

func normalizeSubtitleUploadCodec(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), ".")) {
	case "srt", "subrip":
		return "srt", true
	case "vtt", "webvtt":
		return "vtt", true
	case "ass":
		return "ass", true
	case "ssa":
		return "ssa", true
	case "pgs", "sup", "pgssub", "hdmv_pgs_subtitle":
		return "pgs", true
	default:
		return "", false
	}
}

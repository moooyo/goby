package apiv1

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
)

const (
	maxTextSubtitleUploadBytes = 4 << 20  // 4 MiB raw text subtitle (.srt/.vtt/.ass/.ssa)
	maxPgsSubtitleUploadBytes  = 10 << 20 // 10 MiB raw Blu-ray PGS (.sup)
	maxSubtitleRequestBytes    = 16 << 20 // 16 MiB JSON wrapper for base64 payload
)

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
	AssetID int64  `json:"asset_id,omitempty"`
	Kind    string `json:"kind"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
	Title   string `json:"title,omitempty"`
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

func (h *Handler) handleUpsertMarker(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil || h.curator == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "curation service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	var req UpsertMarkerRequest
	if err := decodeJSONBody(w, r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid marker payload")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	switch kind {
	case "intro", "credits", "recap":
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "kind must be intro, credits, or recap")
		return
	}
	if req.StartMS < 0 || req.EndMS <= req.StartMS {
		writeError(w, http.StatusBadRequest, "invalid_request", "end_ms must be greater than start_ms (>= 0)")
		return
	}

	detail, err := h.catalog.GetDetailStatic(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	asset, found := selectDownloadAsset(detail, 0, req.AssetID)
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "no media asset found for item")
		return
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
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to save manual marker")
		return
	}
	writeJSON(w, http.StatusOK, saved)
}

func (h *Handler) handleDeleteMarker(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil || h.curator == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "curation service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}
	kind := strings.ToLower(strings.TrimSpace(r.PathValue("kind")))
	switch kind {
	case "intro", "credits", "recap":
	default:
		writeError(w, http.StatusBadRequest, "invalid_request", "kind must be intro, credits, or recap")
		return
	}

	var requestedAssetID int64
	if raw := strings.TrimSpace(r.URL.Query().Get("asset_id")); raw != "" {
		id, valid := parsePositiveID(raw)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid asset_id parameter")
			return
		}
		requestedAssetID = id
	}

	detail, err := h.catalog.GetDetailStatic(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	asset, found := selectDownloadAsset(detail, 0, requestedAssetID)
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "no media asset found for item")
		return
	}

	if err := h.curator.DeleteMarker(r.Context(), detail.ID, detail.LibraryID, asset.ID, kind); err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete marker")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleUploadExternalSubtitle(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil || h.curator == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "curation service unavailable")
		return
	}
	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}

	limited := http.MaxBytesReader(w, r.Body, maxSubtitleRequestBytes)
	bodyBytes, err := io.ReadAll(limited)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "subtitle upload payload too large")
		return
	}
	var req UploadExternalSubtitleRequest
	if err := json.Unmarshal(bodyBytes, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid subtitle upload JSON payload")
		return
	}

	codec, ok := normalizeSubtitleUploadCodec(req.Codec)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "unsupported subtitle codec (supported: srt, vtt, ass, ssa, pgs, sup)")
		return
	}

	rawBase64 := strings.TrimSpace(req.ContentBase64)
	if rawBase64 == "" {
		writeError(w, http.StatusBadRequest, "invalid_request", "content_base64 is required")
		return
	}
	data, err := base64.StdEncoding.DecodeString(rawBase64)
	if err != nil || len(data) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "content_base64 must be valid non-empty base64")
		return
	}

	maxSize := maxTextSubtitleUploadBytes
	if codec == "pgs" {
		maxSize = maxPgsSubtitleUploadBytes
	}
	if len(data) > maxSize {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "subtitle file exceeds maximum allowed size")
		return
	}

	detail, err := h.catalog.GetDetailStatic(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}
	asset, found := selectDownloadAsset(detail, 0, req.AssetID)
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "no media asset found for item")
		return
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
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to store external subtitle")
		return
	}
	writeJSON(w, http.StatusCreated, stream)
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

package apiv1

import (
	"net/http"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/api/httpedge"
	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/core/playback"
)

// ItemDownloadResponse returns short-lived signed original-file URLs for
// an authorized attachment download or explicit external playback.
type ItemDownloadResponse struct {
	ItemID      int64  `json:"item_id"`
	AssetID     int64  `json:"asset_id"`
	Filename    string `json:"filename"`
	FileSize    int64  `json:"file_size"`
	Container   string `json:"container,omitempty"`
	DownloadURL string `json:"download_url"`
	PlaybackURL string `json:"playback_url"`
	ExpiresInMS int64  `json:"expires_in_ms"`
}

func (h *Handler) handleItemDownload(w http.ResponseWriter, r *http.Request, principal identity.Principal, _ httpedge.NoBody) (ItemDownloadResponse, error) {
	w.Header().Set("Cache-Control", "private, no-store")
	if h.catalog == nil || h.mediaPlane == nil {
		return ItemDownloadResponse{}, httpedge.ServiceUnavailable("download service unavailable")
	}
	if !principal.User.AllowDownload {
		return ItemDownloadResponse{}, httpedge.NewError(http.StatusForbidden, "download_forbidden", "download permission is not enabled for this account")
	}

	itemID, ok := httpedge.ParsePositiveID(r.PathValue("itemId"))
	if !ok {
		return ItemDownloadResponse{}, httpedge.BadRequest("invalid itemId")
	}

	var requestedAssetID, requestedVersionID int64
	if raw := strings.TrimSpace(r.URL.Query().Get("asset_id")); raw != "" {
		id, valid := httpedge.ParsePositiveID(raw)
		if !valid {
			return ItemDownloadResponse{}, httpedge.BadRequest("invalid asset_id parameter")
		}
		requestedAssetID = id
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("version_id")); raw != "" {
		id, valid := httpedge.ParsePositiveID(raw)
		if !valid {
			return ItemDownloadResponse{}, httpedge.BadRequest("invalid version_id parameter")
		}
		requestedVersionID = id
	}

	detail, err := h.catalog.PlaybackSources(r.Context(), userAccessFromPrincipal(principal), itemID)
	if err != nil {
		return ItemDownloadResponse{}, err
	}

	asset, found := selectDownloadAsset(detail, requestedVersionID, requestedAssetID)
	if !found {
		return ItemDownloadResponse{}, httpedge.NotFound("no downloadable media asset found for item")
	}

	ttl := h.ticketTTL
	claims := playback.BuildDownloadClaims(principal, detail.LibraryID, asset)
	downloadURL, playbackURL, err := h.mediaPlane.SignedOriginalURLs(asset.ID, claims, ttl)
	if err != nil {
		return ItemDownloadResponse{}, httpedge.InternalError("failed to sign download URL")
	}

	filename := path.Base(asset.RelPath)
	if filename == "" || filename == "." || filename == "/" {
		filename = detail.Title
	}
	return ItemDownloadResponse{
		ItemID:      detail.ID,
		AssetID:     asset.ID,
		Filename:    filename,
		FileSize:    asset.FileSize,
		Container:   asset.Container,
		DownloadURL: downloadURL,
		PlaybackURL: playbackURL,
		ExpiresInMS: ttl.Milliseconds(),
	}, nil
}

func selectDownloadAsset(detail *catalog.ItemDetail, versionID, assetID int64) (catalog.MediaAsset, bool) {
	if detail == nil || len(detail.Versions) == 0 {
		return catalog.MediaAsset{}, false
	}
	isUsable := func(a catalog.MediaAsset) bool {
		return a.ID > 0 && a.Status != "missing"
	}
	if assetID > 0 {
		for _, v := range detail.Versions {
			for _, a := range v.Assets {
				if a.ID == assetID && isUsable(a) {
					return a, true
				}
			}
		}
		return catalog.MediaAsset{}, false
	}
	if versionID > 0 {
		for _, v := range detail.Versions {
			if v.ID == versionID {
				for _, a := range v.Assets {
					if isUsable(a) {
						return a, true
					}
				}
			}
		}
		return catalog.MediaAsset{}, false
	}
	for _, v := range detail.Versions {
		if v.IsDefault {
			for _, a := range v.Assets {
				if isUsable(a) {
					return a, true
				}
			}
		}
	}
	for _, v := range detail.Versions {
		for _, a := range v.Assets {
			if isUsable(a) {
				return a, true
			}
		}
	}
	return catalog.MediaAsset{}, false
}

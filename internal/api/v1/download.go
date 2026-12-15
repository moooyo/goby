package apiv1

import (
	"net/http"
	"path"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/kernel/ticket"
)

// ItemDownloadResponse returns a short-lived signed attachment download URL
// for an authorized original media asset.
type ItemDownloadResponse struct {
	ItemID      int64  `json:"item_id"`
	AssetID     int64  `json:"asset_id"`
	Filename    string `json:"filename"`
	FileSize    int64  `json:"file_size"`
	Container   string `json:"container,omitempty"`
	DownloadURL string `json:"download_url"`
	ExpiresInMS int64  `json:"expires_in_ms"`
}

func (h *Handler) handleItemDownload(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if h.catalog == nil || h.mediaPlane == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "download service unavailable")
		return
	}
	if !principal.User.AllowDownload {
		writeError(w, http.StatusForbidden, "download_forbidden", "download permission is not enabled for this account")
		return
	}

	itemID, ok := parsePositiveID(r.PathValue("itemId"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request", "invalid itemId")
		return
	}

	var requestedAssetID, requestedVersionID int64
	if raw := strings.TrimSpace(r.URL.Query().Get("asset_id")); raw != "" {
		id, valid := parsePositiveID(raw)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid asset_id parameter")
			return
		}
		requestedAssetID = id
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("version_id")); raw != "" {
		id, valid := parsePositiveID(raw)
		if !valid {
			writeError(w, http.StatusBadRequest, "invalid_request", "invalid version_id parameter")
			return
		}
		requestedVersionID = id
	}

	access := userAccessFromPrincipal(principal)
	detail, err := h.catalog.PlaybackSources(r.Context(), access, itemID)
	if err != nil {
		writeCatalogError(w, err)
		return
	}

	asset, found := selectDownloadAsset(detail, requestedVersionID, requestedAssetID)
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "no downloadable media asset found for item")
		return
	}

	ttl := h.ticketTTL
	libID := asset.LibraryID
	if libID <= 0 {
		libID = detail.LibraryID
	}
	claims := ticket.Claims{
		UserID:        principal.User.ID,
		SessionID:     principal.SessionID,
		AssetID:       asset.ID,
		LibraryID:     libID,
		RelPath:       asset.RelPath,
		FileSize:      asset.FileSize,
		Container:     asset.Container,
		MediaRevision: asset.MediaRevision,
		PolicyVersion: principal.User.PolicyVersion,
		AuthGen:       principal.User.AuthGen,
		AllowDirect:   true,
		AllowDownload: true,
	}
	if asset.ID > 0 && asset.MediaRevision > 0 && asset.FileSize > 0 {
		claims.ETag = ticket.DirectETag(asset.ID, asset.MediaRevision, asset.FileSize)
	}
	downloadURL, err := h.mediaPlane.SignedDownloadURL(asset.ID, claims, ttl)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to sign download URL")
		return
	}

	filename := path.Base(asset.RelPath)
	if filename == "" || filename == "." || filename == "/" {
		filename = detail.Title
	}
	writeJSON(w, http.StatusOK, ItemDownloadResponse{
		ItemID:      detail.ID,
		AssetID:     asset.ID,
		Filename:    filename,
		FileSize:    asset.FileSize,
		Container:   asset.Container,
		DownloadURL: downloadURL,
		ExpiresInMS: ttl.Milliseconds(),
	})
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

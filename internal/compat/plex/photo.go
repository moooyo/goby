package plex

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/mediaplane"
)

// GET/HEAD /photo/:/transcode?url=/library/metadata/{id}/thumb&width=...&height=...
func (a *Adapter) handlePhotoTranscode(w http.ResponseWriter, r *http.Request, principal identity.Principal) {
	if a.cfg.Catalog == nil || a.cfg.MediaPlane == nil {
		http.Error(w, "artwork services unavailable", http.StatusServiceUnavailable)
		return
	}

	q := r.URL.Query()
	rawTarget := strings.TrimSpace(q.Get("url"))
	if rawTarget == "" {
		http.Error(w, "missing url parameter", http.StatusBadRequest)
		return
	}

	itemID, backdrop, ok := parsePhotoTranscodeTarget(rawTarget)
	if !ok {
		http.Error(w, "invalid photo url", http.StatusBadRequest)
		return
	}

	access := userAccessFromPrincipal(principal)
	item, err := a.cfg.Catalog.GetItemSummary(r.Context(), access, itemID)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			detail, detErr := a.cfg.Catalog.GetDetail(r.Context(), access, itemID)
			if detErr != nil {
				writeCatalogError(w, detErr)
				return
			}
			item = detail.ItemSummary
		} else {
			writeCatalogError(w, err)
			return
		}
	}

	blobKey := item.PosterBlobKey
	if backdrop {
		blobKey = item.BackdropBlobKey
	}
	if blobKey == "" {
		http.Error(w, "artwork not found", http.StatusNotFound)
		return
	}

	req := mediaplane.ImageRequest{
		BlobKey:   blobKey,
		MaxWidth:  max(parseIntParam(r, "", "width", 0), 0),
		MaxHeight: max(parseIntParam(r, "", "height", 0), 0),
		Quality:   max(parseIntParam(r, "", "quality", 0), 0),
		Format:    q.Get("format"),
	}
	if err := a.cfg.MediaPlane.ServeImage(r.Context(), w, r, req); err != nil {
		writeMediaPlaneError(w, err)
	}
}

// parsePhotoTranscodeTarget strictly accepts /library/metadata/{id}/thumb[/{ts}]
// or /library/metadata/{id}/art[/{ts}] (or a same-format full URL's path).
func parsePhotoTranscodeTarget(raw string) (itemID int64, backdrop bool, ok bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return 0, false, false
	}
	p := strings.TrimSpace(u.Path)
	rest, found := strings.CutPrefix(p, "/library/metadata/")
	if !found {
		return 0, false, false
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false, false
	}
	id, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || id <= 0 {
		return 0, false, false
	}
	switch strings.ToLower(parts[1]) {
	case "thumb":
		return id, false, true
	case "art":
		return id, true, true
	default:
		return 0, false, false
	}
}

func (a *Adapter) readBlobBytes(ctx context.Context, blobKey string, limit int) ([]byte, error) {
	if a.cfg.MediaPlane == nil {
		return nil, mediaplane.ErrBlobNotFound
	}
	capWriter := &limitedCaptureWriter{
		header: make(http.Header),
		limit:  limit,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/media/v1/blobs/"+blobKey, nil)
	if err != nil {
		return nil, err
	}
	if err := a.cfg.MediaPlane.ServeBlob(ctx, capWriter, req, blobKey); err != nil {
		return nil, err
	}
	return capWriter.buf.Bytes(), nil
}

type limitedCaptureWriter struct {
	header http.Header
	status int
	limit  int
	buf    bytes.Buffer
}

func (w *limitedCaptureWriter) Header() http.Header { return w.header }

func (w *limitedCaptureWriter) WriteHeader(code int) {
	w.status = code
}

func (w *limitedCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.limit > 0 && w.buf.Len()+len(p) > w.limit {
		return 0, errors.New("plex: blob exceeds size limit")
	}
	return w.buf.Write(p)
}

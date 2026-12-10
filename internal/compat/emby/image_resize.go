package emby

import (
	"net/http"

	"github.com/moooyo/goby/internal/mediaplane"
)

func parseImageRequest(r *http.Request, blobKey string) mediaplane.ImageRequest {
	q := r.URL.Query()
	maxW := max(queryInt(q, "maxWidth", 0), 0)
	maxH := max(queryInt(q, "maxHeight", 0), 0)
	if w := queryInt(q, "width", 0); w > 0 && (maxW == 0 || w < maxW) {
		maxW = w
	}
	if h := queryInt(q, "height", 0); h > 0 && (maxH == 0 || h < maxH) {
		maxH = h
	}
	quality := max(queryInt(q, "quality", 0), 0)
	format := q.Get("format")
	return mediaplane.ImageRequest{
		BlobKey:   blobKey,
		MaxWidth:  maxW,
		MaxHeight: maxH,
		Quality:   quality,
		Format:    format,
	}
}

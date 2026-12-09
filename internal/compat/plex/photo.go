package plex

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"hash/fnv"
	"image"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/moooyo/goby/internal/core/catalog"
	"github.com/moooyo/goby/internal/core/identity"
	"github.com/moooyo/goby/internal/mediaplane"
)

const (
	photoDefaultQuality    = 85
	photoMinQuality        = 10
	photoMaxQuality        = 95
	photoMaxSourceBytes    = 32 << 20 // 32 MiB decode cap
	photoCacheShards       = 16
	photoCacheMaxEntries   = 256
	photoCacheMaxBytes     = 32 << 20 // 32 MiB total cache cap
	photoCacheControlValue = "public, max-age=86400"
)

type photoCacheKey struct {
	blobKey string
	width   int
	height  int
	quality int
}

type photoCacheEntry struct {
	key  photoCacheKey
	data []byte
}

type photoCacheShard struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	curBytes   int64
	lru        *list.List
	items      map[photoCacheKey]*list.Element
}

type photoResizeCache struct {
	shards [photoCacheShards]photoCacheShard
}

func newPhotoResizeCache(maxEntries int, maxBytes int64) *photoResizeCache {
	if maxEntries <= 0 {
		maxEntries = photoCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = photoCacheMaxBytes
	}
	perEntries := max(maxEntries/photoCacheShards, 1)
	perBytes := max(maxBytes/photoCacheShards, 1<<20)

	c := &photoResizeCache{}
	for i := range c.shards {
		c.shards[i] = photoCacheShard{
			maxEntries: perEntries,
			maxBytes:   perBytes,
			lru:        list.New(),
			items:      make(map[photoCacheKey]*list.Element, perEntries),
		}
	}
	return c
}

func (c *photoResizeCache) shardFor(k photoCacheKey) *photoCacheShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k.blobKey))
	var buf [12]byte
	buf[0] = byte(k.width)
	buf[1] = byte(k.width >> 8)
	buf[2] = byte(k.width >> 16)
	buf[3] = byte(k.width >> 24)
	buf[4] = byte(k.height)
	buf[5] = byte(k.height >> 8)
	buf[6] = byte(k.height >> 16)
	buf[7] = byte(k.height >> 24)
	buf[8] = byte(k.quality)
	_, _ = h.Write(buf[:9])
	return &c.shards[h.Sum32()%photoCacheShards]
}

func (c *photoResizeCache) Get(k photoCacheKey) ([]byte, bool) {
	if c == nil {
		return nil, false
	}
	sh := c.shardFor(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.items[k]
	if !ok {
		return nil, false
	}
	sh.lru.MoveToFront(el)
	return el.Value.(*photoCacheEntry).data, true
}

func (c *photoResizeCache) Set(k photoCacheKey, data []byte) {
	if c == nil || len(data) == 0 {
		return
	}
	sh := c.shardFor(k)
	size := int64(len(data))
	if size > sh.maxBytes {
		return
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if el, ok := sh.items[k]; ok {
		ent := el.Value.(*photoCacheEntry)
		sh.curBytes -= int64(len(ent.data))
		ent.data = data
		sh.curBytes += size
		sh.lru.MoveToFront(el)
	} else {
		ent := &photoCacheEntry{key: k, data: data}
		el := sh.lru.PushFront(ent)
		sh.items[k] = el
		sh.curBytes += size
	}

	for len(sh.items) > sh.maxEntries || sh.curBytes > sh.maxBytes {
		back := sh.lru.Back()
		if back == nil {
			break
		}
		evict := back.Value.(*photoCacheEntry)
		sh.lru.Remove(back)
		delete(sh.items, evict.key)
		sh.curBytes -= int64(len(evict.data))
	}
}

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

	maxW := max(parseIntParam(r, "", "width", 0), 0)
	maxH := max(parseIntParam(r, "", "height", 0), 0)
	quality := clampPhotoQuality(parseIntParam(r, "", "quality", photoDefaultQuality))

	if maxW <= 0 && maxH <= 0 {
		if err := a.cfg.MediaPlane.ServeBlob(r.Context(), w, r, blobKey); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	cacheKey := photoCacheKey{
		blobKey: blobKey,
		width:   maxW,
		height:  maxH,
		quality: quality,
	}
	if cached, hit := a.photoCache.Get(cacheKey); hit {
		writePhotoJPEG(w, r, cached)
		return
	}

	raw, err := a.readBlobBytes(r.Context(), blobKey, photoMaxSourceBytes)
	if err != nil {
		writeMediaPlaneError(w, err)
		return
	}

	resized, didResize := resizePhotoJPEG(raw, maxW, maxH, quality)
	if !didResize {
		if err := a.cfg.MediaPlane.ServeBlob(r.Context(), w, r, blobKey); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	a.photoCache.Set(cacheKey, resized)
	writePhotoJPEG(w, r, resized)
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

func writePhotoJPEG(w http.ResponseWriter, r *http.Request, data []byte) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", photoCacheControlValue)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func clampPhotoQuality(q int) int {
	if q <= 0 {
		return photoDefaultQuality
	}
	if q < photoMinQuality {
		return photoMinQuality
	}
	if q > photoMaxQuality {
		return photoMaxQuality
	}
	return q
}

func resizePhotoJPEG(raw []byte, maxW, maxH, quality int) ([]byte, bool) {
	if len(raw) == 0 || (maxW <= 0 && maxH <= 0) {
		return nil, false
	}
	src, format, err := image.Decode(bytes.NewReader(raw))
	if err != nil || (format != "jpeg" && format != "png") {
		return nil, false
	}

	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, false
	}

	scale := 1.0
	if maxW > 0 && srcW > maxW {
		if s := float64(maxW) / float64(srcW); s < scale {
			scale = s
		}
	}
	if maxH > 0 && srcH > maxH {
		if s := float64(maxH) / float64(srcH); s < scale {
			scale = s
		}
	}
	if scale >= 1.0 {
		return nil, false
	}

	dstW := max(int(math.Round(float64(srcW)*scale)), 1)
	dstH := max(int(math.Round(float64(srcH)*scale)), 1)
	if maxW > 0 && dstW > maxW {
		dstW = maxW
	}
	if maxH > 0 && dstH > maxH {
		dstH = maxH
	}
	if dstW >= srcW && dstH >= srcH {
		return nil, false
	}

	dst := bilinearScale(src, dstW, dstH)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: clampPhotoQuality(quality)}); err != nil {
		return nil, false
	}
	return out.Bytes(), true
}

func bilinearScale(src image.Image, dstW, dstH int) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()

	rgba, ok := src.(*image.RGBA)
	if !ok || b.Min.X != 0 || b.Min.Y != 0 {
		rgba = image.NewRGBA(image.Rect(0, 0, srcW, srcH))
		draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	}

	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	xRatio := float64(srcW) / float64(dstW)
	yRatio := float64(srcH) / float64(dstH)

	for dy := 0; dy < dstH; dy++ {
		sy := (float64(dy)+0.5)*yRatio - 0.5
		if sy < 0 {
			sy = 0
		}
		y0 := int(sy)
		y1 := y0 + 1
		if y0 >= srcH-1 {
			y0 = srcH - 1
			y1 = srcH - 1
		}
		fy := sy - float64(y0)
		if fy < 0 {
			fy = 0
		} else if fy > 1 {
			fy = 1
		}
		invFy := 1.0 - fy

		row0 := y0 * rgba.Stride
		row1 := y1 * rgba.Stride
		dstRow := dy * dst.Stride

		for dx := 0; dx < dstW; dx++ {
			sx := (float64(dx)+0.5)*xRatio - 0.5
			if sx < 0 {
				sx = 0
			}
			x0 := int(sx)
			x1 := x0 + 1
			if x0 >= srcW-1 {
				x0 = srcW - 1
				x1 = srcW - 1
			}
			fx := sx - float64(x0)
			if fx < 0 {
				fx = 0
			} else if fx > 1 {
				fx = 1
			}
			invFx := 1.0 - fx

			w00 := invFx * invFy
			w10 := fx * invFy
			w01 := invFx * fy
			w11 := fx * fy

			p00 := row0 + x0*4
			p10 := row0 + x1*4
			p01 := row1 + x0*4
			p11 := row1 + x1*4

			dp := dstRow + dx*4
			dst.Pix[dp+0] = clampU8(float64(rgba.Pix[p00+0])*w00 + float64(rgba.Pix[p10+0])*w10 + float64(rgba.Pix[p01+0])*w01 + float64(rgba.Pix[p11+0])*w11)
			dst.Pix[dp+1] = clampU8(float64(rgba.Pix[p00+1])*w00 + float64(rgba.Pix[p10+1])*w10 + float64(rgba.Pix[p01+1])*w01 + float64(rgba.Pix[p11+1])*w11)
			dst.Pix[dp+2] = clampU8(float64(rgba.Pix[p00+2])*w00 + float64(rgba.Pix[p10+2])*w10 + float64(rgba.Pix[p01+2])*w01 + float64(rgba.Pix[p11+2])*w11)
			dst.Pix[dp+3] = clampU8(float64(rgba.Pix[p00+3])*w00 + float64(rgba.Pix[p10+3])*w10 + float64(rgba.Pix[p01+3])*w01 + float64(rgba.Pix[p11+3])*w11)
		}
	}
	return dst
}

func clampU8(v float64) byte {
	iv := int(math.Round(v))
	if iv <= 0 {
		return 0
	}
	if iv >= 255 {
		return 255
	}
	return byte(iv)
}

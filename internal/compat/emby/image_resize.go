package emby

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
	"io"
	"math"
	"net/http"
	"strconv"
	"sync"

	"github.com/moooyo/goby/internal/mediaplane"
	"github.com/moooyo/goby/internal/platform/blob"
)

const (
	defaultImageQuality     = 85
	minImageQuality         = 10
	maxImageQuality         = 95
	maxImageSourceBytes     = 32 << 20 // 32 MiB cap when decoding source artwork
	imageCacheShards        = 16
	imageCacheMaxEntries    = 256
	imageCacheMaxBytes      = 32 << 20 // 32 MiB total resized image cache cap
	imageResizedCacheHeader = "public, max-age=86400"
)

type imageCacheKey struct {
	blobKey string
	maxW    int
	maxH    int
	quality int
}

type imageCacheEntry struct {
	key  imageCacheKey
	data []byte
}

type imageCacheShard struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	curBytes   int64
	lru        *list.List
	items      map[imageCacheKey]*list.Element
}

type imageResizeCache struct {
	shards [imageCacheShards]imageCacheShard
}

func newImageResizeCache(maxEntries int, maxBytes int64) *imageResizeCache {
	if maxEntries <= 0 {
		maxEntries = imageCacheMaxEntries
	}
	if maxBytes <= 0 {
		maxBytes = imageCacheMaxBytes
	}
	perEntries := max(maxEntries/imageCacheShards, 1)
	perBytes := max(maxBytes/imageCacheShards, 1<<20)

	c := &imageResizeCache{}
	for i := range c.shards {
		c.shards[i] = imageCacheShard{
			maxEntries: perEntries,
			maxBytes:   perBytes,
			lru:        list.New(),
			items:      make(map[imageCacheKey]*list.Element, perEntries),
		}
	}
	return c
}

func (c *imageResizeCache) shardFor(k imageCacheKey) *imageCacheShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k.blobKey))
	var buf [12]byte
	buf[0] = byte(k.maxW)
	buf[1] = byte(k.maxW >> 8)
	buf[2] = byte(k.maxW >> 16)
	buf[3] = byte(k.maxW >> 24)
	buf[4] = byte(k.maxH)
	buf[5] = byte(k.maxH >> 8)
	buf[6] = byte(k.maxH >> 16)
	buf[7] = byte(k.maxH >> 24)
	buf[8] = byte(k.quality)
	_, _ = h.Write(buf[:9])
	return &c.shards[h.Sum32()%imageCacheShards]
}

func (c *imageResizeCache) Get(k imageCacheKey) ([]byte, bool) {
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
	return el.Value.(*imageCacheEntry).data, true
}

func (c *imageResizeCache) Set(k imageCacheKey, data []byte) {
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
		ent := el.Value.(*imageCacheEntry)
		sh.curBytes -= int64(len(ent.data))
		ent.data = data
		sh.curBytes += size
		sh.lru.MoveToFront(el)
	} else {
		ent := &imageCacheEntry{key: k, data: data}
		el := sh.lru.PushFront(ent)
		sh.items[k] = el
		sh.curBytes += size
	}

	for len(sh.items) > sh.maxEntries || sh.curBytes > sh.maxBytes {
		back := sh.lru.Back()
		if back == nil {
			break
		}
		evict := back.Value.(*imageCacheEntry)
		sh.lru.Remove(back)
		delete(sh.items, evict.key)
		sh.curBytes -= int64(len(evict.data))
	}
}

func clampImageQuality(q int) int {
	if q <= 0 {
		return defaultImageQuality
	}
	if q < minImageQuality {
		return minImageQuality
	}
	if q > maxImageQuality {
		return maxImageQuality
	}
	return q
}

func parseImageResizeParams(r *http.Request) (maxW, maxH, quality int) {
	q := r.URL.Query()
	maxW = max(queryInt(q, "maxWidth", 0), 0)
	maxH = max(queryInt(q, "maxHeight", 0), 0)
	if w := queryInt(q, "width", 0); w > 0 && (maxW == 0 || w < maxW) {
		maxW = w
	}
	if h := queryInt(q, "height", 0); h > 0 && (maxH == 0 || h < maxH) {
		maxH = h
	}
	quality = clampImageQuality(queryInt(q, "quality", defaultImageQuality))
	return maxW, maxH, quality
}

// serveResizedImage checks the bounded LRU cache, decodes JPEG/PNG artwork,
// proportionally downscales using bilinear interpolation (never upscaling),
// encodes JPEG, caches, and serves it. When the blob is not JPEG/PNG or does
// not need downscaling, it falls back to serving the original blob via ServeBlob.
func (a *Adapter) serveResizedImage(w http.ResponseWriter, r *http.Request, blobKey string, maxW, maxH, quality int) {
	cacheKey := imageCacheKey{
		blobKey: blobKey,
		maxW:    maxW,
		maxH:    maxH,
		quality: quality,
	}
	if cached, ok := a.imgCache.Get(cacheKey); ok {
		writeResizedJPEG(w, r, cached)
		return
	}

	raw, err := a.readImageBlobBytes(r.Context(), blobKey)
	if err != nil {
		writeMediaPlaneError(w, err)
		return
	}

	resized, ok := resizeImageJPEG(raw, maxW, maxH, quality)
	if !ok {
		if err := a.mediaPlane.ServeBlob(r.Context(), w, r, blobKey); err != nil {
			writeMediaPlaneError(w, err)
		}
		return
	}

	a.imgCache.Set(cacheKey, resized)
	writeResizedJPEG(w, r, resized)
}

func writeResizedJPEG(w http.ResponseWriter, r *http.Request, data []byte) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", imageResizedCacheHeader)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func (a *Adapter) readImageBlobBytes(ctx context.Context, blobKey string) ([]byte, error) {
	if a.blobs != nil {
		rc, _, err := a.blobs.Get(ctx, blobKey)
		if err != nil {
			if errors.Is(err, blob.ErrNotFound) {
				return nil, mediaplane.ErrBlobNotFound
			}
			if errors.Is(err, blob.ErrInvalidKey) {
				return nil, mediaplane.ErrInvalidRequest
			}
			return nil, err
		}
		defer func() { _ = rc.Close() }()
		return io.ReadAll(io.LimitReader(rc, maxImageSourceBytes))
	}
	if a.mediaPlane != nil {
		capWriter := &imageCaptureWriter{header: make(http.Header)}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "/media/v1/blobs/"+blobKey, nil)
		if err != nil {
			return nil, err
		}
		if err := a.mediaPlane.ServeBlob(ctx, capWriter, req, blobKey); err != nil {
			return nil, err
		}
		return capWriter.buf.Bytes(), nil
	}
	return nil, mediaplane.ErrBlobNotFound
}

type imageCaptureWriter struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (w *imageCaptureWriter) Header() http.Header { return w.header }

func (w *imageCaptureWriter) WriteHeader(statusCode int) {
	w.status = statusCode
}

func (w *imageCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.buf.Len()+len(p) > maxImageSourceBytes {
		return 0, errors.New("image blob exceeds size limit")
	}
	return w.buf.Write(p)
}

// resizeImageJPEG decodes JPEG or PNG bytes, proportionally downscales them to
// fit inside (maxW, maxH) without upscaling, and encodes JPEG at quality [10,95].
// Returns (nil, false) when the input is not JPEG/PNG or does not need downscaling.
func resizeImageJPEG(raw []byte, maxW, maxH, quality int) ([]byte, bool) {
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

	dstW, dstH, downscale := computeDownscaleDims(srcW, srcH, maxW, maxH)
	if !downscale {
		return nil, false
	}

	dst := resizeBilinear(src, dstW, dstH)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: clampImageQuality(quality)}); err != nil {
		return nil, false
	}
	return out.Bytes(), true
}

func computeDownscaleDims(srcW, srcH, maxW, maxH int) (dstW, dstH int, downscale bool) {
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
		return srcW, srcH, false
	}
	dstW = max(int(math.Round(float64(srcW)*scale)), 1)
	dstH = max(int(math.Round(float64(srcH)*scale)), 1)
	if maxW > 0 && dstW > maxW {
		dstW = maxW
	}
	if maxH > 0 && dstH > maxH {
		dstH = maxH
	}
	if dstW >= srcW && dstH >= srcH {
		return srcW, srcH, false
	}
	return dstW, dstH, true
}

func resizeBilinear(src image.Image, dstW, dstH int) *image.RGBA {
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
			dst.Pix[dp+0] = clampByte(float64(rgba.Pix[p00+0])*w00 + float64(rgba.Pix[p10+0])*w10 + float64(rgba.Pix[p01+0])*w01 + float64(rgba.Pix[p11+0])*w11)
			dst.Pix[dp+1] = clampByte(float64(rgba.Pix[p00+1])*w00 + float64(rgba.Pix[p10+1])*w10 + float64(rgba.Pix[p01+1])*w01 + float64(rgba.Pix[p11+1])*w11)
			dst.Pix[dp+2] = clampByte(float64(rgba.Pix[p00+2])*w00 + float64(rgba.Pix[p10+2])*w10 + float64(rgba.Pix[p01+2])*w01 + float64(rgba.Pix[p11+2])*w11)
			dst.Pix[dp+3] = clampByte(float64(rgba.Pix[p00+3])*w00 + float64(rgba.Pix[p10+3])*w10 + float64(rgba.Pix[p01+3])*w01 + float64(rgba.Pix[p11+3])*w11)
		}
	}
	return dst
}

func clampByte(v float64) byte {
	iv := int(math.Round(v))
	if iv <= 0 {
		return 0
	}
	if iv >= 255 {
		return 255
	}
	return byte(iv)
}

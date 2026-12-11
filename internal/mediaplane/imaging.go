package mediaplane

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	defaultImageQuality      = 85
	maxImageSourceBytes      = 32 << 20   // 32 MiB cap when decoding source artwork
	maxImagePixels           = 64_000_000 // 64 MP cap to prevent PNG/JPEG decompression OOM bombs
	imageCacheShards         = 16
	defaultImageCacheEntries = 512
	defaultImageCacheBytes   = 64 << 20 // 64 MiB L1 in-memory LRU budget
	defaultImageL2CacheBytes = 64 << 20 // 64 MiB isolated L2 cache budget (decoupled from video segments)
)

var (
	imageDimensionBuckets = [...]int{240, 360, 480, 720, 1080, 1920}
	imageQualityBuckets   = [...]int{75, 85, 90}

	errImagePassthrough = errors.New("mediaplane: serve original image blob")
)

// ExternalImageResizer optionally offloads cold-path image decode, downscale,
// and encode (including WebP) to an external SIMD/libav worker on L1+L2 cache
// misses. Returning an error causes Service.ServeImage to transparently fall
// back to the built-in pure-Go resizer.
type ExternalImageResizer func(ctx context.Context, src []byte, width, height, quality int, format string) (resized []byte, contentType string, err error)

// ImageRequest describes an artwork delivery or on-demand resize request.
// Dimensions and quality are quantized to canonical buckets before caching and
// rendering to eliminate cache-busting cardinality explosions.
type ImageRequest struct {
	BlobKey   string
	MaxWidth  int
	MaxHeight int
	Quality   int
	Format    string // "", "jpeg", "jpg", "png", "webp"
}

// QuantizeImageDimension snaps a positive pixel bound upward to the nearest
// canonical ladder bucket [240, 360, 480, 720, 1080, 1920], capping values
// above 1920 to 1920. Zero or negative values return 0 (unconstrained axis).
func QuantizeImageDimension(v int) int {
	if v <= 0 {
		return 0
	}
	for _, b := range imageDimensionBuckets {
		if v <= b {
			return b
		}
	}
	return imageDimensionBuckets[len(imageDimensionBuckets)-1]
}

// QuantizeImageQuality snaps quality to the canonical ladder [75, 85, 90],
// defaulting to 85 when q <= 0.
func QuantizeImageQuality(q int) int {
	if q <= 0 {
		return defaultImageQuality
	}
	for _, b := range imageQualityBuckets {
		if q <= b {
			return b
		}
	}
	return imageQualityBuckets[len(imageQualityBuckets)-1]
}

// NormalizeImageFormat normalizes requested output format strings to "",
// "jpeg", "png", or "webp". Unrecognized values normalize to "".
func NormalizeImageFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "jpg", "jpeg":
		return "jpeg"
	case "png":
		return "png"
	case "webp":
		return "webp"
	default:
		return ""
	}
}

// QuantizeImageRequest returns a copy of req with canonicalized dimensions,
// quality, and format.
func QuantizeImageRequest(req ImageRequest) ImageRequest {
	return ImageRequest{
		BlobKey:   strings.TrimSpace(req.BlobKey),
		MaxWidth:  QuantizeImageDimension(req.MaxWidth),
		MaxHeight: QuantizeImageDimension(req.MaxHeight),
		Quality:   QuantizeImageQuality(req.Quality),
		Format:    NormalizeImageFormat(req.Format),
	}
}

type imgCacheKey struct {
	blobKey        string
	maxW           int
	maxH           int
	quality        int
	outFormat      string
	explicitFormat bool
}

type imgCacheEntry struct {
	key         imgCacheKey
	data        []byte
	contentType string
	passthrough bool
}

type imgCacheShard struct {
	mu         sync.Mutex
	maxEntries int
	maxBytes   int64
	curBytes   int64
	lru        *list.List
	items      map[imgCacheKey]*list.Element
}

type imgFlight struct {
	done chan struct{}
	data []byte
	err  error
}

type imageService struct {
	shards          [imageCacheShards]imgCacheShard
	flightMu        sync.Mutex
	flights         map[string]*imgFlight
	extMu           sync.RWMutex
	externalResizer ExternalImageResizer
	decodeCount     atomic.Int64
}

func (im *imageService) setExternalResizer(fn ExternalImageResizer) {
	if im == nil {
		return
	}
	im.extMu.Lock()
	im.externalResizer = fn
	im.extMu.Unlock()
}

func (im *imageService) getExternalResizer() ExternalImageResizer {
	if im == nil {
		return nil
	}
	im.extMu.RLock()
	fn := im.externalResizer
	im.extMu.RUnlock()
	return fn
}

// SetExternalResizer configures an optional external cold-path image resizer
// invoked only on L1+L2 cache misses after the O(1) pixel-bomb header check.
// L1 and L2 cache hits remain 100% zero-IPC in-process Go memory reads.
func (s *Service) SetExternalResizer(fn ExternalImageResizer) {
	if s == nil || s.imaging == nil {
		return
	}
	s.imaging.setExternalResizer(fn)
}

func newImageService(maxEntries int, maxBytes int64) *imageService {
	if maxEntries <= 0 {
		maxEntries = defaultImageCacheEntries
	}
	if maxBytes <= 0 {
		maxBytes = defaultImageCacheBytes
	}
	perEntries := max(maxEntries/imageCacheShards, 1)
	perBytes := max(maxBytes/imageCacheShards, 1<<20)

	svc := &imageService{
		flights: make(map[string]*imgFlight),
	}
	for i := range svc.shards {
		svc.shards[i] = imgCacheShard{
			maxEntries: perEntries,
			maxBytes:   perBytes,
			lru:        list.New(),
			items:      make(map[imgCacheKey]*list.Element, perEntries),
		}
	}
	return svc
}

func (im *imageService) shardFor(k imgCacheKey) *imgCacheShard {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k.blobKey))
	var buf [12]byte
	buf[0] = byte(k.maxW)
	buf[1] = byte(k.maxW >> 8)
	buf[2] = byte(k.maxH)
	buf[3] = byte(k.maxH >> 8)
	buf[4] = byte(k.quality)
	if k.explicitFormat {
		buf[5] = 1
	}
	_, _ = h.Write(buf[:6])
	_, _ = h.Write([]byte(k.outFormat))
	return &im.shards[h.Sum32()&(imageCacheShards-1)]
}

func (im *imageService) getL1(k imgCacheKey) (imgCacheEntry, bool) {
	if im == nil {
		return imgCacheEntry{}, false
	}
	sh := im.shardFor(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	el, ok := sh.items[k]
	if !ok {
		return imgCacheEntry{}, false
	}
	sh.lru.MoveToFront(el)
	return *el.Value.(*imgCacheEntry), true
}

func (im *imageService) putL1(entry imgCacheEntry) {
	if im == nil {
		return
	}
	size := int64(len(entry.data))
	sh := im.shardFor(entry.key)
	if size > sh.maxBytes {
		return
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()

	if el, ok := sh.items[entry.key]; ok {
		existing := el.Value.(*imgCacheEntry)
		sh.curBytes -= int64(len(existing.data))
		existing.data = entry.data
		existing.contentType = entry.contentType
		existing.passthrough = entry.passthrough
		sh.curBytes += size
		sh.lru.MoveToFront(el)
	} else {
		cp := entry
		el := sh.lru.PushFront(&cp)
		sh.items[entry.key] = el
		sh.curBytes += size
	}

	for len(sh.items) > sh.maxEntries || sh.curBytes > sh.maxBytes {
		back := sh.lru.Back()
		if back == nil {
			break
		}
		evict := back.Value.(*imgCacheEntry)
		sh.lru.Remove(back)
		delete(sh.items, evict.key)
		sh.curBytes -= int64(len(evict.data))
	}
}

func (im *imageService) doFlight(ctx context.Context, key string, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	im.flightMu.Lock()
	if f, ok := im.flights[key]; ok {
		im.flightMu.Unlock()
		select {
		case <-f.done:
			return f.data, f.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &imgFlight{done: make(chan struct{})}
	im.flights[key] = f
	im.flightMu.Unlock()

	go func() {
		f.data, f.err = fn(context.WithoutCancel(ctx))
		close(f.done)
		im.flightMu.Lock()
		delete(im.flights, key)
		im.flightMu.Unlock()
	}()

	select {
	case <-f.done:
		return f.data, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ServeImage delivers an artwork blob, performing quantized proportional
// downscaling and two-tier L1 LRU + L2 segcache caching with singleflight
// deduplication. When no resize or format conversion is needed (or the source
// is already smaller than the target bounds), it serves the original blob
// directly via ServeBlob without upscaling.
func (s *Service) ServeImage(ctx context.Context, w http.ResponseWriter, r *http.Request, req ImageRequest) error {
	qReq := QuantizeImageRequest(req)
	if !blob.IsValidKey(qReq.BlobKey) {
		return fmt.Errorf("%w: invalid blob key", ErrInvalidRequest)
	}
	if qReq.MaxWidth == 0 && qReq.MaxHeight == 0 && qReq.Format == "" {
		return s.ServeBlob(ctx, w, r, qReq.BlobKey)
	}

	outFmt := qReq.Format
	if outFmt == "" {
		outFmt = "jpeg"
	}

	cacheKey := imgCacheKey{
		blobKey:        qReq.BlobKey,
		maxW:           qReq.MaxWidth,
		maxH:           qReq.MaxHeight,
		quality:        qReq.Quality,
		outFormat:      outFmt,
		explicitFormat: qReq.Format != "",
	}
	derivedHex := deriveImageCacheHex(cacheKey)
	etag := `"img-` + derivedHex[:24] + `"`

	if entry, ok := s.imaging.getL1(cacheKey); ok {
		if entry.passthrough {
			return s.ServeBlob(ctx, w, r, qReq.BlobKey)
		}
		return writeRenderedImage(w, r, entry.data, entry.contentType, etag)
	}

	compute := func(computeCtx context.Context) ([]byte, error) {
		return s.renderImageBytes(computeCtx, qReq, outFmt)
	}

	var (
		rendered []byte
		err      error
	)
	if s.imageL2 != nil {
		segKey := segcache.SegmentKey{
			AssetID:       0,
			MediaRevision: 0,
			ProfileHash:   "imgv1-" + derivedHex[:32],
			Track:         "img",
			Index:         0,
		}
		rendered, err = s.imageL2.GetOrCompute(ctx, segKey, compute)
	} else {
		rendered, err = s.imaging.doFlight(ctx, derivedHex, compute)
	}

	if err != nil {
		if errors.Is(err, errImagePassthrough) {
			s.imaging.putL1(imgCacheEntry{
				key:         cacheKey,
				passthrough: true,
			})
			return s.ServeBlob(ctx, w, r, qReq.BlobKey)
		}
		return err
	}

	contentType := detectRenderedImageContentType(rendered, outFmt)
	s.imaging.putL1(imgCacheEntry{
		key:         cacheKey,
		data:        rendered,
		contentType: contentType,
		passthrough: false,
	})
	return writeRenderedImage(w, r, rendered, contentType, etag)
}

func contentTypeForImageFormat(outFmt string) string {
	switch outFmt {
	case "png":
		return "image/png"
	case "webp":
		return "image/webp"
	default:
		return "image/jpeg"
	}
}

func detectRenderedImageContentType(data []byte, outFmt string) string {
	switch {
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return "image/webp"
	case len(data) >= 8 && string(data[0:8]) == "\x89PNG\r\n\x1a\n":
		return "image/png"
	case len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8:
		return "image/jpeg"
	default:
		return contentTypeForImageFormat(outFmt)
	}
}

func (s *Service) renderImageBytes(ctx context.Context, qReq ImageRequest, outFmt string) ([]byte, error) {
	if s.blobs == nil {
		return nil, ErrBlobNotFound
	}
	rc, _, err := s.blobs.Get(ctx, qReq.BlobKey)
	if err != nil {
		return nil, mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	raw, err := io.ReadAll(io.LimitReader(rc, maxImageSourceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > maxImageSourceBytes {
		return nil, errImagePassthrough
	}

	// O(1) header-only pixel-bomb check before any IPC or full image decode.
	cfg, cfgFmt, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (cfgFmt != "jpeg" && cfgFmt != "png") {
		return nil, errImagePassthrough
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, errImagePassthrough
	}
	if int64(cfg.Width) > maxImagePixels/int64(cfg.Height) {
		return nil, fmt.Errorf("%w: image pixel count %dx%d exceeds limit", ErrInvalidRequest, cfg.Width, cfg.Height)
	}

	dstW, dstH, downscale := computeImageDownscaleDims(cfg.Width, cfg.Height, qReq.MaxWidth, qReq.MaxHeight)
	if !downscale && (qReq.Format == "" || qReq.Format == cfgFmt) {
		return nil, errImagePassthrough
	}

	if extResizer := s.imaging.getExternalResizer(); extResizer != nil {
		resized, _, extErr := extResizer(ctx, raw, dstW, dstH, qReq.Quality, outFmt)
		if extErr == nil && len(resized) > 0 {
			return resized, nil
		}
		// Transparently fall back to the built-in pure-Go resizer on error.
	}

	if s.imaging != nil {
		s.imaging.decodeCount.Add(1)
	}

	src, srcFmt, err := image.Decode(bytes.NewReader(raw))
	if err != nil || (srcFmt != "jpeg" && srcFmt != "png") {
		return nil, errImagePassthrough
	}

	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return nil, errImagePassthrough
	}

	dstW, dstH, downscale = computeImageDownscaleDims(srcW, srcH, qReq.MaxWidth, qReq.MaxHeight)
	if !downscale && (qReq.Format == "" || qReq.Format == srcFmt) {
		return nil, errImagePassthrough
	}

	target := src
	if downscale {
		target = downscaleArea(src, dstW, dstH)
	}

	var out bytes.Buffer
	switch outFmt {
	case "png":
		if err := png.Encode(&out, target); err != nil {
			return nil, errImagePassthrough
		}
	default:
		if err := jpeg.Encode(&out, target, &jpeg.Options{Quality: qReq.Quality}); err != nil {
			return nil, errImagePassthrough
		}
	}
	return out.Bytes(), nil
}

func writeRenderedImage(w http.ResponseWriter, r *http.Request, data []byte, contentType, etag string) error {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	w.Header().Set("ETag", etag)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	return nil
}

func deriveImageCacheHex(k imgCacheKey) string {
	expFlag := 0
	if k.explicitFormat {
		expFlag = 1
	}
	raw := fmt.Sprintf("imgv1|%s|%d|%d|%d|%s|%d", k.blobKey, k.maxW, k.maxH, k.quality, k.outFormat, expFlag)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func computeImageDownscaleDims(srcW, srcH, maxW, maxH int) (dstW, dstH int, downscale bool) {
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

type areaSpan struct {
	i0, i1 int
	s0, s1 float32
	inv    float32
}

// downscaleArea performs a pure-Go two-pass separable box/area-averaging
// downscale from src to (dstW, dstH) using row-major memory access and a
// []float32 intermediate buffer to halve temporary RAM and avoid cache thrashing.
func downscaleArea(src image.Image, dstW, dstH int) *image.RGBA {
	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()

	rgba, ok := src.(*image.RGBA)
	if !ok || b.Min.X != 0 || b.Min.Y != 0 {
		rgba = image.NewRGBA(image.Rect(0, 0, srcW, srcH))
		draw.Draw(rgba, rgba.Bounds(), src, b.Min, draw.Src)
	}

	xSpans := make([]areaSpan, dstW)
	xScale := float64(srcW) / float64(dstW)
	for dx := 0; dx < dstW; dx++ {
		sx0 := float64(dx) * xScale
		sx1 := float64(dx+1) * xScale
		ix0 := int(math.Floor(sx0))
		ix1 := int(math.Ceil(sx1))
		if ix1 > srcW {
			ix1 = srcW
		}
		xSpans[dx] = areaSpan{
			i0:  ix0,
			i1:  ix1,
			s0:  float32(sx0),
			s1:  float32(sx1),
			inv: float32(1.0 / (sx1 - sx0)),
		}
	}

	// Pass 1: Row-major horizontal area average (srcW x srcH -> dstW x srcH) in float32 RGBA.
	rowFloats := dstW * 4
	inter := make([]float32, srcH*rowFloats)
	for sy := 0; sy < srcH; sy++ {
		srcRow := rgba.Pix[sy*rgba.Stride:]
		dstRow := inter[sy*rowFloats : (sy+1)*rowFloats]
		for dx := 0; dx < dstW; dx++ {
			sp := xSpans[dx]
			var rSum, gSum, bSum, aSum float32
			for sx := sp.i0; sx < sp.i1; sx++ {
				fsx := float32(sx)
				left := sp.s0
				if fsx > left {
					left = fsx
				}
				right := sp.s1
				if fsx+1 < right {
					right = fsx + 1
				}
				w := right - left
				if w <= 0 {
					continue
				}
				p := sx * 4
				rSum += float32(srcRow[p+0]) * w
				gSum += float32(srcRow[p+1]) * w
				bSum += float32(srcRow[p+2]) * w
				aSum += float32(srcRow[p+3]) * w
			}
			dp := dx * 4
			dstRow[dp+0] = rSum * sp.inv
			dstRow[dp+1] = gSum * sp.inv
			dstRow[dp+2] = bSum * sp.inv
			dstRow[dp+3] = aSum * sp.inv
		}
	}

	// Pass 2: Row-major vertical area average (dstW x srcH -> dstW x dstH) into final *image.RGBA.
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	rowAcc := make([]float32, rowFloats)
	yScale := float64(srcH) / float64(dstH)
	for dy := 0; dy < dstH; dy++ {
		sy0 := float64(dy) * yScale
		sy1 := float64(dy+1) * yScale
		iy0 := int(math.Floor(sy0))
		iy1 := int(math.Ceil(sy1))
		if iy1 > srcH {
			iy1 = srcH
		}
		invH := float32(1.0 / (sy1 - sy0))
		clear(rowAcc)

		for sy := iy0; sy < iy1; sy++ {
			top := sy0
			if float64(sy) > top {
				top = float64(sy)
			}
			bot := sy1
			if float64(sy+1) < bot {
				bot = float64(sy + 1)
			}
			w := float32(bot - top)
			if w <= 0 {
				continue
			}
			srcRow := inter[sy*rowFloats : (sy+1)*rowFloats]
			for i := 0; i < rowFloats; i++ {
				rowAcc[i] += srcRow[i] * w
			}
		}

		dstRow := dst.Pix[dy*dst.Stride : dy*dst.Stride+rowFloats]
		for i := 0; i < rowFloats; i++ {
			dstRow[i] = clampImageByte(rowAcc[i] * invH)
		}
	}
	return dst
}

func clampImageByte(v float32) byte {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return byte(v + 0.5)
}

func parseImageQueryRequest(r *http.Request, blobKey string) ImageRequest {
	q := r.URL.Query()
	maxW := parsePositiveQueryInt(q.Get("w"))
	if maxW == 0 {
		maxW = parsePositiveQueryInt(q.Get("maxWidth"))
	}
	maxH := parsePositiveQueryInt(q.Get("h"))
	if maxH == 0 {
		maxH = parsePositiveQueryInt(q.Get("maxHeight"))
	}
	quality := parsePositiveQueryInt(q.Get("q"))
	if quality == 0 {
		quality = parsePositiveQueryInt(q.Get("quality"))
	}
	format := q.Get("fmt")
	if format == "" {
		format = q.Get("format")
	}
	return ImageRequest{
		BlobKey:   blobKey,
		MaxWidth:  maxW,
		MaxHeight: maxH,
		Quality:   quality,
		Format:    format,
	}
}

func parsePositiveQueryInt(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return 0
	}
	return v
}

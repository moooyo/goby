package mediaplane

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/kernel/cache"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
)

const (
	defaultImageQuality        = 85
	defaultImageFlightTimeout  = 30 * time.Second
	maxImageSourceBytes        = 32 << 20   // 32 MiB cap when decoding source artwork
	maxImagePixels             = 64_000_000 // 64 MP cap to prevent PNG/JPEG/WebP decompression OOM bombs
	defaultImageCacheEntries   = 8192
	defaultImageL2CacheBytes   = 64 << 20  // 64 MiB ephemeral font/subtitle/PGS L2 cache budget
	defaultArtworkL2CacheBytes = 128 << 20 // 128 MiB dedicated resized artwork RAM L2 cache budget
	defaultArtworkDiskMaxBytes = 1 << 30   // 1 GiB persistent local disk resized artwork cache budget
	staleArtworkTmpAge         = time.Hour
)

var (
	imageDimensionBuckets = [...]int{240, 360, 480, 720, 1080, 1920}
	imageQualityBuckets   = [...]int{75, 85, 90}

	errImagePassthrough = errors.New("mediaplane: serve original image blob")
)

type imagePassthroughErr struct {
	raw     []byte
	modTime time.Time
}

func (e *imagePassthroughErr) Error() string { return errImagePassthrough.Error() }
func (e *imagePassthroughErr) Unwrap() error { return errImagePassthrough }

type passthroughFileBox struct {
	mu     sync.Mutex
	file   *os.File
	size   int64
	closed bool
}

func (b *passthroughFileBox) store(f *os.File, size int64) bool {
	if b == nil || f == nil {
		return false
	}
	b.mu.Lock()
	if b.closed || b.file != nil {
		b.mu.Unlock()
		return false
	}
	b.file = f
	b.size = size
	b.mu.Unlock()
	return true
}

func (b *passthroughFileBox) take() (*os.File, int64, bool) {
	if b == nil {
		return nil, 0, false
	}
	b.mu.Lock()
	f := b.file
	sz := b.size
	b.file = nil
	b.size = 0
	b.closed = true
	b.mu.Unlock()
	if f == nil {
		return nil, 0, false
	}
	return f, sz, true
}

func (b *passthroughFileBox) closeUnused() {
	if b == nil {
		return
	}
	b.mu.Lock()
	f := b.file
	b.file = nil
	b.size = 0
	b.closed = true
	b.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
}

type artworkDiskEntry struct {
	size       int64
	lastAccess int64
}

// artworkDiskCache persists immutable resized artwork derivatives on local disk
// as <root>/<hex[0:2]>/<hex[2:4]>/<hex>.img so resized posters and backdrops
// survive RAM eviction and process restarts without re-reading or re-resizing
// source artwork. Startup indexing and over-budget eviction run on a single
// background worker goroutine cleanly stopped via close().
type artworkDiskCache struct {
	root     string
	tmpDir   string
	maxBytes int64

	loaded atomic.Bool

	mu         sync.Mutex
	entries    map[string]*artworkDiskEntry
	totalBytes int64
	lastPutKey string

	evictCh   chan struct{}
	closeCh   chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func newArtworkDiskCache(root string, maxBytes int64) (*artworkDiskCache, error) {
	cleanRoot := filepath.Clean(strings.TrimSpace(root))
	if cleanRoot == "" || cleanRoot == "." {
		return nil, errors.New("mediaplane: empty artwork cache dir")
	}
	if maxBytes <= 0 {
		maxBytes = defaultArtworkDiskMaxBytes
	}
	tmpDir := filepath.Join(cleanRoot, ".tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return nil, fmt.Errorf("mediaplane: create artwork cache dir: %w", err)
	}

	c := &artworkDiskCache{
		root:     cleanRoot,
		tmpDir:   tmpDir,
		maxBytes: maxBytes,
		entries:  make(map[string]*artworkDiskEntry),
		evictCh:  make(chan struct{}, 1),
		closeCh:  make(chan struct{}),
	}
	c.wg.Add(1)
	go c.runBackground()
	return c, nil
}

func (c *artworkDiskCache) close() {
	if c == nil {
		return
	}
	c.closeOnce.Do(func() { close(c.closeCh) })
	c.wg.Wait()
}

func (c *artworkDiskCache) closed() bool {
	select {
	case <-c.closeCh:
		return true
	default:
		return false
	}
}

func (c *artworkDiskCache) runBackground() {
	defer c.wg.Done()
	if entries, err := os.ReadDir(c.tmpDir); err == nil {
		cutoff := time.Now().UTC().Add(-staleArtworkTmpAge)
		for _, e := range entries {
			if !e.IsDir() && strings.HasPrefix(e.Name(), "art-") {
				if info, ierr := e.Info(); ierr == nil && info.ModTime().UTC().Before(cutoff) {
					_ = os.Remove(filepath.Join(c.tmpDir, e.Name()))
				}
			}
		}
	}
	if c.closed() {
		return
	}
	c.loadExisting()
	if c.closed() {
		return
	}
	c.evictIfNeeded()
	for {
		select {
		case <-c.closeCh:
			return
		case <-c.evictCh:
			c.evictIfNeeded()
		}
	}
}

func isLowerHex2(s string) bool {
	return len(s) == 2 &&
		((s[0] >= '0' && s[0] <= '9') || (s[0] >= 'a' && s[0] <= 'f')) &&
		((s[1] >= '0' && s[1] <= '9') || (s[1] >= 'a' && s[1] <= 'f'))
}

func (c *artworkDiskCache) filePath(hexKey string) string {
	return filepath.Join(c.root, hexKey[0:2], hexKey[2:4], hexKey+".img")
}

func (c *artworkDiskCache) loadExisting() {
	discovered := make(map[string]*artworkDiskEntry)
	l1Dirs, err := os.ReadDir(c.root)
	if err != nil {
		c.loaded.Store(true)
		return
	}
	for _, d1 := range l1Dirs {
		if c.closed() {
			return
		}
		if !d1.IsDir() || !isLowerHex2(d1.Name()) {
			continue
		}
		p1 := filepath.Join(c.root, d1.Name())
		l2Dirs, err := os.ReadDir(p1)
		if err != nil {
			continue
		}
		for _, d2 := range l2Dirs {
			if c.closed() {
				return
			}
			if !d2.IsDir() || !isLowerHex2(d2.Name()) {
				continue
			}
			files, err := os.ReadDir(filepath.Join(p1, d2.Name()))
			if err != nil {
				continue
			}
			for _, f := range files {
				if f.IsDir() || !strings.HasSuffix(f.Name(), ".img") {
					continue
				}
				key := strings.TrimSuffix(f.Name(), ".img")
				if !blob.IsValidKey(key) {
					continue
				}
				if info, ierr := f.Info(); ierr == nil && info.Mode().IsRegular() && info.Size() > 0 {
					discovered[key] = &artworkDiskEntry{size: info.Size(), lastAccess: info.ModTime().UTC().UnixNano()}
				}
			}
		}
	}
	c.mu.Lock()
	for key, ent := range discovered {
		if _, exists := c.entries[key]; !exists {
			c.entries[key] = ent
			c.totalBytes += ent.size
		}
	}
	c.loaded.Store(true)
	c.mu.Unlock()
}

func (c *artworkDiskCache) evictIfNeeded() {
	var removePaths []string
	c.mu.Lock()
	if c.maxBytes > 0 && c.totalBytes > c.maxBytes {
		removePaths = c.collectEvictionsLocked(c.lastPutKey)
	}
	c.mu.Unlock()
	for _, p := range removePaths {
		_ = os.Remove(p)
	}
}

func (c *artworkDiskCache) get(hexKey string) ([]byte, bool) {
	if c == nil || len(hexKey) != 64 {
		return nil, false
	}
	if c.loaded.Load() {
		c.mu.Lock()
		ent, ok := c.entries[hexKey]
		if !ok {
			c.mu.Unlock()
			return nil, false
		}
		ent.lastAccess = time.Now().UTC().UnixNano()
		c.mu.Unlock()

		data, err := os.ReadFile(c.filePath(hexKey))
		if err != nil || len(data) == 0 {
			if errors.Is(err, os.ErrNotExist) {
				c.mu.Lock()
				if cur, exists := c.entries[hexKey]; exists && cur == ent {
					delete(c.entries, hexKey)
					c.totalBytes -= cur.size
				}
				c.mu.Unlock()
			}
			return nil, false
		}
		return data, true
	}

	data, err := os.ReadFile(c.filePath(hexKey))
	if err != nil || len(data) == 0 {
		return nil, false
	}
	nowNS := time.Now().UTC().UnixNano()
	c.mu.Lock()
	if ent, ok := c.entries[hexKey]; ok {
		ent.lastAccess = nowNS
	} else {
		c.entries[hexKey] = &artworkDiskEntry{size: int64(len(data)), lastAccess: nowNS}
		c.totalBytes += int64(len(data))
	}
	c.mu.Unlock()
	return data, true
}

func (c *artworkDiskCache) put(hexKey string, data []byte) {
	if c == nil || len(hexKey) != 64 || len(data) == 0 {
		return
	}
	size := int64(len(data))
	if c.maxBytes > 0 && size > c.maxBytes {
		return
	}
	dst := c.filePath(hexKey)
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return
	}
	tmp, err := os.CreateTemp(c.tmpDir, "art-*")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		_ = os.Remove(tmpPath)
		return
	}

	nowNS := time.Now().UTC().UnixNano()
	needEvict := false
	c.mu.Lock()
	if old, exists := c.entries[hexKey]; exists {
		c.totalBytes += size - old.size
	} else {
		c.totalBytes += size
	}
	c.entries[hexKey] = &artworkDiskEntry{size: size, lastAccess: nowNS}
	c.lastPutKey = hexKey
	if c.maxBytes > 0 && c.totalBytes > c.maxBytes {
		needEvict = true
	}
	c.mu.Unlock()

	if needEvict {
		select {
		case c.evictCh <- struct{}{}:
		default:
		}
	}
}

func (c *artworkDiskCache) collectEvictionsLocked(protectedKey string) []string {
	target := (c.maxBytes * 4) / 5
	type victim struct {
		key        string
		size       int64
		lastAccess int64
	}
	victims := make([]victim, 0, len(c.entries))
	for k, ent := range c.entries {
		if k == protectedKey {
			continue
		}
		victims = append(victims, victim{key: k, size: ent.size, lastAccess: ent.lastAccess})
	}
	slices.SortFunc(victims, func(a, b victim) int {
		return cmp.Compare(a.lastAccess, b.lastAccess)
	})
	var removePaths []string
	for _, v := range victims {
		if c.totalBytes <= target {
			break
		}
		delete(c.entries, v.key)
		c.totalBytes -= v.size
		removePaths = append(removePaths, c.filePath(v.key))
	}
	return removePaths
}

// ExternalImageResizer optionally offloads cold-path image decode, downscale,
// and encode (including WebP) to an external SIMD/libav worker on L1+L2 cache
// misses. Returning an error causes Service.ServeImage to transparently fall
// back to the built-in pure-Go resizer.
type ExternalImageResizer func(ctx context.Context, src []byte, width, height, quality int, format string) (resized []byte, contentType string, err error)

// ExternalImageFileResizer is the zero-copy file-FD variant of
// ExternalImageResizer: passes an open read-only *os.File via SCM_RIGHTS so
// goby-cpu-worker reads/mmaps the artwork directly without copying up to 32 MiB
// into Go heap.
type ExternalImageFileResizer func(ctx context.Context, inFile *os.File, width, height, quality int, format string) (resized []byte, contentType string, err error)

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

type imageService struct {
	// passthrough remembers keys whose original blob should be served directly
	// without storing any image bytes in RAM.
	passthrough         *cache.ShardedSIEVE[imgCacheKey, struct{}]
	flights             *singleflight.Group[string, []byte]
	extMu               sync.RWMutex
	externalResizer     ExternalImageResizer
	externalFileResizer ExternalImageFileResizer
	decodeCount         atomic.Int64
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

func (im *imageService) setExternalFileResizer(fn ExternalImageFileResizer) {
	if im == nil {
		return
	}
	im.extMu.Lock()
	im.externalFileResizer = fn
	im.extMu.Unlock()
}

func (im *imageService) setExternalFileResizerIfUnset(fn ExternalImageFileResizer) {
	if im == nil || fn == nil {
		return
	}
	im.extMu.Lock()
	if im.externalFileResizer == nil {
		im.externalFileResizer = fn
	}
	im.extMu.Unlock()
}

func (im *imageService) getExternalFileResizer() ExternalImageFileResizer {
	if im == nil {
		return nil
	}
	im.extMu.RLock()
	fn := im.externalFileResizer
	im.extMu.RUnlock()
	return fn
}

// SetExternalResizer configures an optional external cold-path image resizer
// invoked only on cache misses after the O(1) pixel-bomb header check.
// Cache hits remain 100% zero-IPC in-process Go memory reads.
func (s *Service) SetExternalResizer(fn ExternalImageResizer) {
	if s == nil || s.imaging == nil {
		return
	}
	s.imaging.setExternalResizer(fn)
}

// SetExternalImageFileResizer configures the zero-copy *os.File variant of
// SetExternalResizer (passing LocalCAS file descriptors directly via SCM_RIGHTS).
func (s *Service) SetExternalImageFileResizer(fn ExternalImageFileResizer) {
	if s == nil || s.imaging == nil {
		return
	}
	s.imaging.setExternalFileResizer(fn)
}

func (s *Service) attachDefaultImageFileResizer(e RemuxEngine) {
	if s == nil || s.imaging == nil || e == nil {
		return
	}
	if fr, ok := e.(interface {
		ResizeImageFile(context.Context, *os.File, int, int, int, string) ([]byte, string, error)
	}); ok {
		s.imaging.setExternalFileResizerIfUnset(fr.ResizeImageFile)
	}
}

func newImageService(maxEntries int) *imageService {
	if maxEntries <= 0 {
		maxEntries = defaultImageCacheEntries
	}
	return &imageService{
		passthrough: cache.NewShardedSIEVE[imgCacheKey, struct{}](8, maxEntries, nil),
		flights:     singleflight.New[string, []byte](defaultImageFlightTimeout),
	}
}

// ServeImage delivers an artwork blob, performing quantized proportional
// downscaling and unified caching with singleflight deduplication. When no
// resize or format conversion is needed (or the source is already smaller than
// the target bounds), it serves the original without upscaling.
func (s *Service) ServeImage(ctx context.Context, w http.ResponseWriter, r *http.Request, req ImageRequest) error {
	qReq := QuantizeImageRequest(req)
	if !blob.IsValidKey(qReq.BlobKey) {
		return fmt.Errorf("%w: invalid blob key", ErrInvalidRequest)
	}
	blobETag := `"` + qReq.BlobKey + `"`
	if qReq.MaxWidth == 0 && qReq.MaxHeight == 0 && qReq.Format == "" {
		if r != nil && ifNoneMatchMatches(r.Header.Get("If-None-Match"), blobETag) {
			writeImageNotModified(w, blobETag)
			return nil
		}
		return s.serveBlobFrom(ctx, w, r, s.imageBlobs, qReq.BlobKey)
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

	// Short-circuit conditional 304 before touching BlobStore or decoding/resizing
	// when the client already holds either the deterministic resized ETag or the
	// passthrough original blob ETag.
	if r != nil {
		inm := r.Header.Get("If-None-Match")
		if ifNoneMatchMatches(inm, etag) {
			writeImageNotModified(w, etag)
			return nil
		}
		if ifNoneMatchMatches(inm, blobETag) {
			writeImageNotModified(w, blobETag)
			return nil
		}
	}

	if _, ok := s.imaging.passthrough.Get(cacheKey, 0); ok {
		return s.serveBlobFrom(ctx, w, r, s.imageBlobs, qReq.BlobKey)
	}

	ptBox := &passthroughFileBox{}
	defer ptBox.closeUnused()

	compute := func(computeCtx context.Context) ([]byte, error) {
		if s.artworkDisk != nil {
			if cached, ok := s.artworkDisk.get(derivedHex); ok {
				return cached, nil
			}
		}
		rendered, err := s.renderImageBytes(computeCtx, qReq, outFmt, ptBox)
		if err != nil {
			return nil, err
		}
		if s.artworkDisk != nil && len(rendered) > 0 {
			s.artworkDisk.put(derivedHex, rendered)
		}
		return rendered, nil
	}

	var (
		handle *segcache.SegmentHandle
		err    error
	)
	if s.artworkL2 != nil {
		segKey := segcache.SegmentKey{
			AssetID:       0,
			MediaRevision: 0,
			ProfileHash:   "imgv1-" + derivedHex[:32],
			Track:         "img",
			Index:         0,
		}
		handle, _, err = segcache.OpenOrCompute(ctx, s.artworkL2, segKey, compute)
	} else {
		var rendered []byte
		rendered, err = s.imaging.flights.Do(ctx, derivedHex, compute)
		if err == nil {
			handle = segcache.NewBytesHandle(rendered)
		}
	}

	if err != nil {
		if errors.Is(err, errImagePassthrough) {
			s.imaging.passthrough.Put(cacheKey, struct{}{}, 0)
			if f, sz, ok := ptBox.take(); ok {
				defer func() { _ = f.Close() }()
				return serveOpenBlobFile(w, r, f, sz, qReq.BlobKey)
			}
			var pt *imagePassthroughErr
			if errors.As(err, &pt) && len(pt.raw) > 0 {
				return serveBlobBytes(w, r, pt.raw, pt.modTime, qReq.BlobKey)
			}
			return s.serveBlobFrom(ctx, w, r, s.imageBlobs, qReq.BlobKey)
		}
		return err
	}
	defer func() { _ = handle.Close() }()

	var magic [12]byte
	mn, _ := handle.ReadAt(magic[:], 0)
	contentType := detectRenderedImageContentType(magic[:mn], outFmt)
	return writeRenderedImageHandle(w, r, handle, contentType, etag)
}

func writeImageNotModified(w http.ResponseWriter, etag string) {
	setBlobSecurityHeaders(w)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	w.Header().Set("ETag", etag)
	w.WriteHeader(http.StatusNotModified)
}

func isSupportedResizeSourceFormat(format string) bool {
	return format == "jpeg" || format == "png" || format == "webp"
}

// decodeImageConfig decodes JPEG, PNG, and WebP (VP8 / VP8L / VP8X) headers
// without decoding pixel buffers or depending on external image packages.
func decodeImageConfig(r io.Reader) (image.Config, string, error) {
	var hdr [32]byte
	n, err := io.ReadFull(r, hdr[:])
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return image.Config{}, "", err
	}
	peek := hdr[:n]
	if len(peek) >= 12 && string(peek[0:4]) == "RIFF" && string(peek[8:12]) == "WEBP" {
		if cfg, ok := parseWebPConfig(peek); ok {
			return cfg, "webp", nil
		}
		return image.Config{}, "", image.ErrFormat
	}
	return image.DecodeConfig(io.MultiReader(bytes.NewReader(peek), r))
}

func parseWebPConfig(hdr []byte) (image.Config, bool) {
	if len(hdr) < 25 || string(hdr[0:4]) != "RIFF" || string(hdr[8:12]) != "WEBP" {
		return image.Config{}, false
	}
	switch string(hdr[12:16]) {
	case "VP8 ":
		if len(hdr) < 30 || hdr[23] != 0x9d || hdr[24] != 0x01 || hdr[25] != 0x2a {
			return image.Config{}, false
		}
		w := int(binary.LittleEndian.Uint16(hdr[26:28]) & 0x3fff)
		h := int(binary.LittleEndian.Uint16(hdr[28:30]) & 0x3fff)
		if w <= 0 || h <= 0 {
			return image.Config{}, false
		}
		return image.Config{Width: w, Height: h}, true
	case "VP8L":
		if hdr[20] != 0x2f {
			return image.Config{}, false
		}
		bits := binary.LittleEndian.Uint32(hdr[21:25])
		w := int(bits&0x3fff) + 1
		h := int((bits>>14)&0x3fff) + 1
		return image.Config{Width: w, Height: h}, true
	case "VP8X":
		if len(hdr) < 30 {
			return image.Config{}, false
		}
		w := 1 + (int(hdr[24]) | int(hdr[25])<<8 | int(hdr[26])<<16)
		h := 1 + (int(hdr[27]) | int(hdr[28])<<8 | int(hdr[29])<<16)
		return image.Config{Width: w, Height: h}, true
	default:
		return image.Config{}, false
	}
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

func (s *Service) renderImageBytes(ctx context.Context, qReq ImageRequest, outFmt string, ptBox *passthroughFileBox) ([]byte, error) {
	if s.imageBlobs == nil {
		return nil, ErrBlobNotFound
	}
	rc, sz, err := s.imageBlobs.Get(ctx, qReq.BlobKey)
	if err != nil {
		return nil, mapBlobError(err)
	}
	defer func() {
		if rc != nil {
			_ = rc.Close()
		}
	}()

	passthroughFile := func(f *os.File, size int64) ([]byte, error) {
		if ptBox.store(f, size) {
			rc = nil
		}
		return nil, errImagePassthrough
	}

	triedFileResizer := false
	var (
		fileCfg    image.Config
		fileCfgFmt string
		hasFileCfg bool
	)
	if f, ok := rc.(*os.File); ok && f != nil {
		if sz <= 0 || sz > maxImageSourceBytes {
			return passthroughFile(f, sz)
		}
		cfg, cfgFmt, cfgErr := decodeImageConfig(f)
		if cfgErr != nil || !isSupportedResizeSourceFormat(cfgFmt) || cfg.Width <= 0 || cfg.Height <= 0 {
			return passthroughFile(f, sz)
		}
		if int64(cfg.Width) > maxImagePixels/int64(cfg.Height) {
			return nil, fmt.Errorf("%w: image pixel count %dx%d exceeds limit", ErrInvalidRequest, cfg.Width, cfg.Height)
		}
		dstW, dstH, downscale := computeImageDownscaleDims(cfg.Width, cfg.Height, qReq.MaxWidth, qReq.MaxHeight)
		if !downscale && (qReq.Format == "" || qReq.Format == cfgFmt) {
			return passthroughFile(f, sz)
		}

		// Zero-copy *os.File path: rewind to 0 and pass the FD directly via
		// SCM_RIGHTS so goby-cpu-worker resizes artwork without copying up to
		// 32 MiB into Go heap.
		if fileResizer := s.imaging.getExternalFileResizer(); fileResizer != nil {
			if _, serr := f.Seek(0, io.SeekStart); serr != nil {
				return nil, serr
			}
			triedFileResizer = true
			resized, _, extErr := fileResizer(ctx, f, dstW, dstH, qReq.Quality, outFmt)
			if extErr == nil && len(resized) > 0 {
				return resized, nil
			}
			if cfgFmt == "webp" {
				return passthroughFile(f, sz)
			}
		} else if cfgFmt == "webp" && s.imaging.getExternalResizer() == nil {
			return passthroughFile(f, sz)
		}

		if _, serr := f.Seek(0, io.SeekStart); serr != nil {
			return nil, serr
		}
		fileCfg, fileCfgFmt, hasFileCfg = cfg, cfgFmt, true
	}

	modTime := readerModTime(rc)
	raw, err := io.ReadAll(io.LimitReader(rc, maxImageSourceBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || len(raw) > maxImageSourceBytes {
		return nil, errImagePassthrough
	}

	passthroughRaw := func() ([]byte, error) {
		return nil, &imagePassthroughErr{raw: raw, modTime: modTime}
	}

	var (
		cfg    image.Config
		cfgFmt string
	)
	if hasFileCfg {
		cfg, cfgFmt = fileCfg, fileCfgFmt
	} else {
		// O(1) header-only pixel-bomb check before any IPC or full image decode.
		cfg, cfgFmt, err = decodeImageConfig(bytes.NewReader(raw))
		if err != nil || !isSupportedResizeSourceFormat(cfgFmt) || cfg.Width <= 0 || cfg.Height <= 0 {
			return passthroughRaw()
		}
		if int64(cfg.Width) > maxImagePixels/int64(cfg.Height) {
			return nil, fmt.Errorf("%w: image pixel count %dx%d exceeds limit", ErrInvalidRequest, cfg.Width, cfg.Height)
		}
	}

	dstW, dstH, downscale := computeImageDownscaleDims(cfg.Width, cfg.Height, qReq.MaxWidth, qReq.MaxHeight)
	if !downscale && (qReq.Format == "" || qReq.Format == cfgFmt) {
		return passthroughRaw()
	}

	if !triedFileResizer {
		if extResizer := s.imaging.getExternalResizer(); extResizer != nil {
			resized, _, extErr := extResizer(ctx, raw, dstW, dstH, qReq.Quality, outFmt)
			if extErr == nil && len(resized) > 0 {
				return resized, nil
			}
			// Transparently fall back to the built-in pure-Go resizer for JPEG/PNG.
		}
	}

	if cfgFmt == "webp" {
		return passthroughRaw()
	}

	if s.imaging != nil {
		s.imaging.decodeCount.Add(1)
	}

	src, srcFmt, err := image.Decode(bytes.NewReader(raw))
	if err != nil || (srcFmt != "jpeg" && srcFmt != "png") {
		return passthroughRaw()
	}

	b := src.Bounds()
	srcW, srcH := b.Dx(), b.Dy()
	if srcW <= 0 || srcH <= 0 {
		return passthroughRaw()
	}

	dstW, dstH, downscale = computeImageDownscaleDims(srcW, srcH, qReq.MaxWidth, qReq.MaxHeight)
	if !downscale && (qReq.Format == "" || qReq.Format == srcFmt) {
		return passthroughRaw()
	}

	target := src
	if downscale {
		target = downscaleArea(src, dstW, dstH)
	}

	var out bytes.Buffer
	switch outFmt {
	case "png":
		if err := png.Encode(&out, target); err != nil {
			return passthroughRaw()
		}
	default:
		if err := jpeg.Encode(&out, target, &jpeg.Options{Quality: qReq.Quality}); err != nil {
			return passthroughRaw()
		}
	}
	return out.Bytes(), nil
}

func writeRenderedImageHandle(w http.ResponseWriter, r *http.Request, handle *segcache.SegmentHandle, contentType, etag string) error {
	setBlobSecurityHeaders(w)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	w.Header().Set("ETag", etag)
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	w.Header().Set("Content-Length", strconv.FormatInt(handle.Len(), 10))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = handle.WriteTo(segmentTargetWriter(w, r))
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

package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/singleflight"
	"github.com/moooyo/goby/internal/kernel/ticket"
	"github.com/moooyo/goby/internal/platform/blob"
	"github.com/moooyo/goby/internal/platform/segcache"
	"github.com/moooyo/goby/internal/platform/storage"
)

const (
	defaultIndexCacheMaxItems = 256
	defaultIndexCacheMaxBytes = 128 << 20 // 128 MiB
	defaultIndexLoadTimeout   = 60 * time.Second
	defaultRetryAfterSeconds  = 2

	contentTypeHLS        = "application/vnd.apple.mpegurl"
	contentTypeMP4Video   = "video/mp4"
	contentTypeMP4Audio   = "audio/mp4"
	contentTypeISOSegment = "video/iso.segment"

	// TrickplayBIFFilename is the canonical attachment filename for BIF v0 trickplay archives.
	TrickplayBIFFilename = media.TrickplayBIFFilename
	// ContentTypeBIF is the MIME type served for .bif trickplay archives.
	ContentTypeBIF = media.ContentTypeBIF

	cacheControlImmutable = "private, max-age=31536000, immutable"
	cacheControlPlaylist  = "private, max-age=60"
	cacheControlSubtitle  = "private, max-age=86400"
	cacheControlNoStore   = "no-store"

	blobSandboxCSP = "default-src 'none'; sandbox"
)

func setBlobSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", blobSandboxCSP)
}

type requestClaimsContextKey struct{}

type resolvedAssetContextKey struct{}

type resolvedAssetEntry struct {
	assetID int64
	meta    AssetMeta
	backend storage.Backend
}

func withResolvedAsset(ctx context.Context, assetID int64, meta AssetMeta, backend storage.Backend) context.Context {
	return context.WithValue(ctx, resolvedAssetContextKey{}, resolvedAssetEntry{
		assetID: assetID,
		meta:    meta,
		backend: backend,
	})
}

func resolvedAssetFromContext(ctx context.Context, assetID int64) (resolvedAssetEntry, bool) {
	if ctx == nil || assetID <= 0 {
		return resolvedAssetEntry{}, false
	}
	ent, ok := ctx.Value(resolvedAssetContextKey{}).(resolvedAssetEntry)
	if !ok || ent.assetID != assetID || ent.meta.RelPath == "" {
		return resolvedAssetEntry{}, false
	}
	return ent, true
}

// WithTicketClaims attaches verified capability ticket claims to ctx so
// in-process protocol adapters propagate authorization grants and
// playable_segments [SegmentStartMS, SegmentEndMS) windows into mediaplane
// handlers.
func WithTicketClaims(ctx context.Context, claims ticket.Claims) context.Context {
	return withRequestClaims(ctx, claims)
}

// WithColdOriginDenied marks ctx as hot-plane only so any accidental cold-origin
// media storage access fails fast with storage.ErrColdOriginDenied.
func WithColdOriginDenied(ctx context.Context) context.Context {
	return storage.WithColdOriginDenied(ctx)
}

func withRequestClaims(ctx context.Context, claims ticket.Claims) context.Context {
	return context.WithValue(ctx, requestClaimsContextKey{}, claims)
}

func requestClaimsFromContext(ctx context.Context) (ticket.Claims, bool) {
	if ctx == nil {
		return ticket.Claims{}, false
	}
	c, ok := ctx.Value(requestClaimsContextKey{}).(ticket.Claims)
	return c, ok
}

type mediaWindow struct {
	startMS    int64
	endMS      int64
	durationMS int64
	active     bool
}

func resolveMediaWindow(ctx context.Context, claims *ticket.Claims, assetDurationMS int64) mediaWindow {
	var c ticket.Claims
	if claims != nil {
		c = *claims
	} else if rc, ok := requestClaimsFromContext(ctx); ok {
		c = rc
	}
	startMS := max(int64(0), c.SegmentStartMS)
	endMS := c.SegmentEndMS
	if endMS <= 0 || (assetDurationMS > 0 && endMS > assetDurationMS) {
		endMS = assetDurationMS
	}
	if assetDurationMS > 0 && startMS >= endMS {
		return mediaWindow{startMS: 0, endMS: assetDurationMS, durationMS: assetDurationMS, active: false}
	}
	durMS := endMS - startMS
	if durMS < 0 {
		durMS = 0
	}
	active := startMS > 0 || (assetDurationMS > 0 && endMS > 0 && endMS < assetDurationMS)
	return mediaWindow{
		startMS:    startMS,
		endMS:      endMS,
		durationMS: durMS,
		active:     active,
	}
}

func sliceWindowSegments(segments []cmaf.SegmentSpec, win mediaWindow) (sliced []cmaf.SegmentSpec, firstIdx int) {
	if !win.active || len(segments) == 0 {
		return segments, 0
	}
	startIdx := sort.Search(len(segments), func(i int) bool { return segments[i].EndMS > win.startMS })
	endIdx := len(segments)
	if win.endMS > 0 {
		endIdx = sort.Search(len(segments), func(i int) bool { return segments[i].StartMS >= win.endMS })
	}
	if endIdx <= startIdx {
		return nil, 0
	}
	return segments[startIdx:endIdx], startIdx
}

// RemuxAnchorMS returns the actual first physical segment start. A player
// decodes from this point but only presents the requested logical window.
func (s *Service) RemuxAnchorMS(ctx context.Context, assetID int64, revision int32, startMS int64) (int64, error) {
	if startMS <= 0 {
		return 0, nil
	}
	a, err := s.resolveAssetMeta(ctx, assetID)
	if err != nil {
		return 0, err
	}
	if revision != a.MediaRevision {
		return 0, errPlanChanged
	}
	idx, err := s.getOrLoadIndex(ctx, a)
	if err != nil {
		return 0, err
	}
	if len(idx.segments) == 0 {
		return 0, ErrInvalidSegment
	}
	seg := idx.segments[findSegmentIndexForMS(idx.segments, startMS)]
	if startMS < seg.StartMS || startMS >= seg.EndMS {
		return 0, ErrInvalidSegment
	}
	return seg.StartMS, nil
}

func windowScopedTrack(baseTrack string, win mediaWindow) string {
	if !win.active {
		return baseTrack
	}
	return fmt.Sprintf("%s@%d-%d", baseTrack, win.startMS, win.endMS)
}

func validateTicketAssetRevision(claims ticket.Claims, asset AssetMeta) error {
	if claims.MediaRevision > 0 && asset.MediaRevision > 0 && claims.MediaRevision != asset.MediaRevision {
		return ErrForbidden
	}
	return nil
}

func (s *Service) authorizeTranscodeProfile(claims ticket.Claims, profile string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if !claims.AllowTranscode {
		return ErrForbidden
	}
	spec, decoded := playback.DecodeProfileToken(strings.TrimSpace(profile))
	if claims.AllowedProfile != "" && claims.AllowedProfile != profile {
		allowCompanionAudio := decoded && spec.IsAudioOnly()
		if allowCompanionAudio {
			if allowedSpec, ok := playback.DecodeProfileToken(strings.TrimSpace(claims.AllowedProfile)); ok && allowedSpec.IsAudioOnly() {
				allowCompanionAudio = false
			}
		}
		if !allowCompanionAudio {
			return ErrForbidden
		}
	}
	if !decoded {
		if strings.Count(profile, "-") == 9 ||
			(strings.HasPrefix(profile, "audio-") && strings.Count(profile, "-") == 3) ||
			claims.MaxVideoWidth > 0 || claims.MaxVideoHeight > 0 || claims.MaxBitrateBPS > 0 {
			return ErrForbidden
		}
		return nil
	}
	if claims.MaxVideoWidth > 0 && spec.TargetWidth > claims.MaxVideoWidth {
		return ErrForbidden
	}
	if claims.MaxVideoHeight > 0 && spec.TargetHeight > claims.MaxVideoHeight {
		return ErrForbidden
	}
	if claims.MaxBitrateBPS > 0 && spec.VideoBitrateBPS > claims.MaxBitrateBPS {
		return ErrForbidden
	}
	return nil
}

// Config configures a protocol-neutral mediaplane Service.
type Config struct {
	Diagnostics                     *playback.DecisionLog
	MaxDownloadsPerUser             int   // defaults to DefaultMaxDownloadsPerUser (4)
	MaxBandwidthBytesPerSec         int64 // 0 disables per-user bandwidth throttling
	Signer                          *ticket.Signer
	Revocations                     RevocationChecker
	Assets                          AssetResolver
	Segments                        segcache.Store
	ImageL2Cache                    segcache.Store     // optional shared L2 cache override (used for both ephemeral and artwork L2 when set)
	ImageL2MaxBytes                 int64              // defaults to 64 MiB when ImageL2Cache is nil (ephemeral fonts/subtitles/PGS)
	ArtworkCacheDir                 string             // optional persistent local disk cache directory for resized artwork
	ArtworkCacheMaxBytes            int64              // RAM ring budget for dedicated resized artwork L2 (defaults to 128 MiB)
	CustomBlobs                     blob.Store         // PostgreSQL-backed curated blobs
	ImportedArtwork                 blob.Store         // optional local store for imported image originals
	DerivedBlobs                    blob.Store         // rebuildable local derivative blobs (extracted subtitles, fonts, PGS, trickplay.bif)
	SharedFonts                     *SharedFontLibrary // optional read-only operator font directory (GOBY_FONT_DIR)
	Transcoder                      TranscodeProvider
	RemuxEngine                     RemuxEngine
	IndexCacheMaxItems              int
	IndexCacheMaxBytes              int64
	BlockCacheBlockSize             int64 // max aligned read-ahead extent size (default 2 MiB, max 8 MiB)
	BlockCacheMaxBytes              int64 // total unified BlockReadAheadCache SLRU budget (default 128 MiB)
	BlockCacheMaxInFlightBytes      int64 // max concurrent in-flight origin read bytes (default 32 MiB)
	BlockCacheMaxForegroundRequests int   // max concurrent foreground origin storage requests (default 16)
	GridDurationMS                  int64
	TrustedProxies                  []string // proxy IPs/CIDRs permitted to supply X-Forwarded-Prefix
	Now                             func() time.Time
}

// Service implements Goby's unified 4-tier CMAF media delivery plane. It can be
// invoked directly in-process by protocol adapters with zero HTTP 302 redirects,
// or mounted at /media/v1/ via Handler().
type Service struct {
	diagnostics         *playback.DecisionLog
	maxDownloads        int
	maxBandwidthBps     int64
	downloads           downloadLimiter
	bandwidth           bandwidthLimiter
	originSizes         singleflight.Group[originSizeKey, int64]
	signer              *ticket.Signer
	revocations         RevocationChecker
	assets              AssetResolver
	segments            segcache.Store
	ownedSegments       *segcache.RingStore
	remuxAdmissionLimit int64
	imageL2             segcache.Store
	ownedImageL2        *segcache.RingStore
	artworkL2           segcache.Store
	ownedArtworkL2      *segcache.RingStore
	artworkDisk         *artworkDiskCache
	customBlobs         blob.Store
	imageBlobs          blob.Store
	derivedBlobs        blob.Store
	sharedFonts         *SharedFontLibrary
	transcoder          TranscodeProvider
	remuxEngine         RemuxEngine
	remuxFlights        *singleflight.Group[segcache.SegmentKey, remuxFlightResult]
	gridMS              int64
	trustedProxies      []netip.Prefix
	now                 func() time.Time
	indexCache          *mediaIndexCache
	blockCacheOpts      BlockCacheOptions
	blockCacheMu        sync.Mutex
	blockCacheClosed    bool
	blockCache          *BlockReadAheadCache
	blockCachePtr       atomic.Pointer[BlockReadAheadCache]
	rangeProxy          media.LoopbackRangeProxy
	imaging             *imageService
	fonts               *fontService
	pgs                 *pgsStreamService
}

// NewService constructs a Service with bounded index caching, isolated image L2
// caching, and video segment storage.
func NewService(cfg Config) (*Service, error) {
	if cfg.Signer == nil {
		return nil, errors.New("mediaplane: ticket signer is required")
	}
	segStore := cfg.Segments
	var ownedSegments *segcache.RingStore
	if segStore == nil {
		var err error
		ownedSegments, err = segcache.NewRingStore(256<<20, "")
		if err != nil {
			return nil, err
		}
		segStore = ownedSegments
	}
	imageL2 := cfg.ImageL2Cache
	var ownedImageL2 *segcache.RingStore
	if imageL2 == nil {
		imgMaxBytes := cfg.ImageL2MaxBytes
		if imgMaxBytes <= 0 {
			imgMaxBytes = defaultImageL2CacheBytes
		}
		var err error
		ownedImageL2, err = segcache.NewRingStore(imgMaxBytes, "")
		if err != nil {
			if ownedSegments != nil {
				_ = ownedSegments.Close()
			}
			return nil, err
		}
		imageL2 = ownedImageL2
	}
	artworkL2 := cfg.ImageL2Cache
	var ownedArtworkL2 *segcache.RingStore
	if artworkL2 == nil {
		artMaxBytes := cfg.ArtworkCacheMaxBytes
		if artMaxBytes <= 0 {
			artMaxBytes = defaultArtworkL2CacheBytes
		}
		var err error
		ownedArtworkL2, err = segcache.NewRingStore(artMaxBytes, "")
		if err != nil {
			if ownedImageL2 != nil {
				_ = ownedImageL2.Close()
			}
			if ownedSegments != nil {
				_ = ownedSegments.Close()
			}
			return nil, err
		}
		artworkL2 = ownedArtworkL2
	}
	var artworkDisk *artworkDiskCache
	if dir := strings.TrimSpace(cfg.ArtworkCacheDir); dir != "" {
		var err error
		artworkDisk, err = newArtworkDiskCache(dir, defaultArtworkDiskMaxBytes)
		if err != nil {
			if ownedArtworkL2 != nil {
				_ = ownedArtworkL2.Close()
			}
			if ownedImageL2 != nil {
				_ = ownedImageL2.Close()
			}
			if ownedSegments != nil {
				_ = ownedSegments.Close()
			}
			return nil, err
		}
	}
	gridMS := cfg.GridDurationMS
	if gridMS <= 0 {
		gridMS = hls.DefaultGridDurationMS
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	// Cache capacity is fixed at construction. Do not lock the spill LRU on
	// every cold segment to retrieve an invariant.
	admission := int64(segcache.MaxCacheableSegmentBytes)
	if capacity := segStore.Stats().MaxBytes; capacity > 0 {
		admission = min(admission, capacity)
	}
	maxDownloads := cfg.MaxDownloadsPerUser
	if maxDownloads <= 0 {
		maxDownloads = DefaultMaxDownloadsPerUser
	}
	svc := &Service{
		remuxAdmissionLimit: admission,
		originSizes:         singleflight.Group[originSizeKey, int64]{Timeout: time.Minute},
		diagnostics:         cfg.Diagnostics,
		maxDownloads:        maxDownloads,
		maxBandwidthBps:     max(0, cfg.MaxBandwidthBytesPerSec),
		signer:              cfg.Signer,
		revocations:         cfg.Revocations,
		assets:              cfg.Assets,
		segments:            segStore,
		ownedSegments:       ownedSegments,
		imageL2:             imageL2,
		ownedImageL2:        ownedImageL2,
		artworkL2:           artworkL2,
		ownedArtworkL2:      ownedArtworkL2,
		artworkDisk:         artworkDisk,
		customBlobs:         cfg.CustomBlobs,
		imageBlobs:          blob.NewReadFallbackStore(cfg.ImportedArtwork, cfg.CustomBlobs),
		derivedBlobs:        cfg.DerivedBlobs,
		sharedFonts:         cfg.SharedFonts,
		transcoder:          cfg.Transcoder,
		remuxEngine:         cfg.RemuxEngine,
		remuxFlights:        singleflight.New[segcache.SegmentKey, remuxFlightResult](defaultIndexLoadTimeout),
		gridMS:              gridMS,
		trustedProxies:      parseTrustedProxyPrefixes(cfg.TrustedProxies),
		now:                 nowFn,
		indexCache:          newMediaIndexCache(cfg.IndexCacheMaxItems, cfg.IndexCacheMaxBytes),
		blockCacheOpts: BlockCacheOptions{
			BlockSize:             cfg.BlockCacheBlockSize,
			MaxBytes:              cfg.BlockCacheMaxBytes,
			MaxInFlightBytes:      cfg.BlockCacheMaxInFlightBytes,
			MaxForegroundRequests: cfg.BlockCacheMaxForegroundRequests,
		},
		imaging: newImageService(defaultImageCacheEntries),
		fonts:   newFontService(),
		pgs:     newPGSStreamService(),
	}
	svc.attachDefaultImageFileResizer(cfg.RemuxEngine)
	return svc, nil
}

// SetRemuxEngine attaches the Tier-1 remux/indexing engine (RustRemuxEngine in production).
func (s *Service) SetRemuxEngine(e RemuxEngine) {
	if s == nil {
		return
	}
	s.remuxEngine = e
	s.attachDefaultImageFileResizer(e)
}

// ensureBlockCache lazily constructs the Service's BlockReadAheadCache on first
// non-POSIX/remote backend access so POSIX-only deployments allocate zero
// block-cache shards or background structures.
func (s *Service) ensureBlockCache() *BlockReadAheadCache {
	if s == nil {
		return nil
	}
	if bc := s.blockCachePtr.Load(); bc != nil {
		return bc
	}
	s.blockCacheMu.Lock()
	defer s.blockCacheMu.Unlock()
	if s.blockCacheClosed {
		return nil
	}
	if s.blockCache == nil {
		s.blockCache = NewBlockReadAheadCacheWithOptions(s.blockCacheOpts)
		s.blockCachePtr.Store(s.blockCache)
	}
	return s.blockCache
}

// BlockCache returns the Service's unified BlockReadAheadCache, initializing it
// lazily if not yet constructed.
func (s *Service) BlockCache() *BlockReadAheadCache {
	if s == nil {
		return nil
	}
	return s.ensureBlockCache()
}

// IOPressure reports whether foreground media I/O is currently under contention
// (queued foreground waiters or saturated foreground I/O request/byte budgets).
// Idle readers and background prefetch alone return false. Lock-free,
// allocation-free, and safe on a nil *Service.
func (s *Service) IOPressure() bool {
	if s == nil {
		return false
	}
	return s.blockCachePtr.Load().IOPressure()
}

// Close stops background block prefetch workers, shuts down the loopback Range
// proxy (if started), and releases cached buffers without initializing
// BlockReadAheadCache if it was never used.
func (s *Service) Close() error {
	if s == nil {
		return nil
	}
	rpErr := s.rangeProxy.Close()

	s.blockCacheMu.Lock()
	s.blockCacheClosed = true
	bc := s.blockCache
	s.blockCacheMu.Unlock()

	var bcErr, imgErr, artErr, segErr error
	if bc != nil {
		bcErr = bc.Close()
	}
	if s.artworkDisk != nil {
		s.artworkDisk.close()
	}
	if s.ownedImageL2 != nil {
		imgErr = s.ownedImageL2.Close()
	}
	if s.ownedArtworkL2 != nil {
		artErr = s.ownedArtworkL2.Close()
	}
	if s.ownedSegments != nil {
		segErr = s.ownedSegments.Close()
	}
	return errors.Join(rpErr, bcErr, imgErr, artErr, segErr)
}

// LookupTranscodeSpec statelessly reconstructs the structured TranscodeSpec
// directly from a canonical self-describing ProfileHash token. Any node in a
// multi-node cluster decodes identical parameters with zero shared memory and
// zero database round trips.
func (s *Service) LookupTranscodeSpec(profileHash string) (TranscodeSpec, bool) {
	decoded, ok := playback.DecodeProfileToken(strings.TrimSpace(profileHash))
	if !ok {
		return TranscodeSpec{}, false
	}
	return TranscodeSpec{
		VideoCodec:       decoded.VideoCodec,
		AudioCodec:       decoded.AudioCodec,
		TargetWidth:      decoded.TargetWidth,
		TargetHeight:     decoded.TargetHeight,
		VideoBitrateBPS:  decoded.VideoBitrateBPS,
		AudioChannels:    decoded.AudioChannels,
		TargetBitDepth:   decoded.TargetBitDepth,
		ToneMapSDR:       decoded.ToneMapSDR,
		SelectedAudioIdx: decoded.SelectedAudioIdx,
		BurnSubtitleIdx:  decoded.BurnSubtitleIdx,
	}, true
}

// --- Internal helpers ---

func (s *Service) resolveAssetMetaForAuth(ctx context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	if assetID <= 0 {
		return AssetMeta{}, nil, ErrInvalidRequest
	}
	if ent, ok := resolvedAssetFromContext(ctx, assetID); ok {
		return ent.meta, ent.backend, nil
	}
	if s.assets == nil {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	if metaResolver, ok := s.assets.(media.AssetMetaResolver); ok {
		meta, err := metaResolver.ResolveAssetMeta(ctx, assetID)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrAssetNotFound) {
				return AssetMeta{}, nil, ErrAssetNotFound
			}
			return AssetMeta{}, nil, err
		}
		if meta.RelPath == "" {
			return AssetMeta{}, nil, ErrAssetNotFound
		}
		return meta, nil, nil
	}
	return s.resolveAsset(ctx, assetID)
}

func (s *Service) resolveAssetMeta(ctx context.Context, assetID int64) (AssetMeta, error) {
	meta, _, err := s.resolveAssetMetaForAuth(ctx, assetID)
	return meta, err
}

func (s *Service) resolveBackend(ctx context.Context, asset AssetMeta) (storage.Backend, error) {
	if ent, ok := resolvedAssetFromContext(ctx, asset.AssetID); ok && ent.backend != nil {
		return ent.backend, nil
	}
	if s.assets == nil {
		return nil, ErrAssetNotFound
	}
	if opener, ok := s.assets.(storage.BackendOpener); ok && asset.StorageURI != "" {
		backend, err := opener.BackendForURI(asset.StorageURI)
		if err != nil {
			if errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrAssetNotFound) {
				return nil, ErrAssetNotFound
			}
			return nil, err
		}
		if backend == nil {
			return nil, ErrAssetNotFound
		}
		return backend, nil
	}
	_, backend, err := s.resolveAsset(ctx, asset.AssetID)
	return backend, err
}

func (s *Service) resolveAsset(ctx context.Context, assetID int64) (AssetMeta, storage.Backend, error) {
	if assetID <= 0 {
		return AssetMeta{}, nil, ErrInvalidRequest
	}
	if s.assets == nil {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	meta, backend, err := s.assets.ResolveAsset(ctx, assetID)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) || errors.Is(err, ErrAssetNotFound) {
			return AssetMeta{}, nil, ErrAssetNotFound
		}
		return AssetMeta{}, nil, err
	}
	if backend == nil || meta.RelPath == "" {
		return AssetMeta{}, nil, ErrAssetNotFound
	}
	return meta, backend, nil
}

func estimateBandwidthBPS(asset AssetMeta, durationMS int64) int64 {
	if durationMS <= 0 {
		durationMS = asset.DurationMS
	}
	if asset.FileSize > 0 && durationMS > 0 {
		bps := (asset.FileSize * 8 * 1000) / durationMS
		if bps > 0 {
			return bps
		}
	}
	return hls.DefaultBandwidthBPS
}

func isValidProfileHash(profile string) bool {
	if len(profile) == 0 || len(profile) > 128 {
		return false
	}
	if strings.Contains(profile, "..") {
		return false
	}
	for i := 0; i < len(profile); i++ {
		c := profile[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' {
			continue
		}
		return false
	}
	return true
}

func ticketQueryOnly(rawQuery string) string {
	tok := ticket.ExtractQueryParam(rawQuery, ticket.QueryParam)
	if tok == "" {
		return ""
	}
	return ticket.QueryParam + "=" + tok
}

func appendQuery(uri, query string) string {
	if query == "" {
		return uri
	}
	if strings.Contains(uri, "?") {
		return uri + "&" + query
	}
	return uri + "?" + query
}

func parseStartMSQuery(rawQuery string) (int64, error) {
	raw := ticket.ExtractQueryParam(rawQuery, "start_ms")
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("%w: invalid start_ms", ErrInvalidRequest)
	}
	return v, nil
}

func resolveAssetContentType(asset AssetMeta) string {
	if ct := strings.TrimSpace(asset.ContentType); ct != "" {
		return ct
	}
	key := strings.ToLower(strings.TrimSpace(asset.Container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(asset.RelPath)), ".")
	}
	switch key {
	case "mp4", "m4v":
		return "video/mp4"
	case "mov":
		return "video/quicktime"
	case "mkv", "matroska":
		return "video/x-matroska"
	case "webm":
		return "video/webm"
	case "ts", "m2ts", "mpegts":
		return "video/mp2t"
	case "m4a":
		return "audio/mp4"
	case "mp3":
		return "audio/mpeg"
	case "flac":
		return "audio/flac"
	case "ogg", "opus":
		return "audio/ogg"
	default:
		return "application/octet-stream"
	}
}

func detectBlobContentType(prefix []byte) string {
	if len(prefix) == 0 {
		return "application/octet-stream"
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(string(prefix), "\xef\xbb\xbf"))
	switch {
	case strings.HasPrefix(trimmed, "WEBVTT"):
		return "text/vtt; charset=utf-8"
	case strings.HasPrefix(trimmed, "[Script Info]"):
		return "text/x-ssa; charset=utf-8"
	case strings.HasPrefix(strings.ToLower(trimmed), "<svg"):
		return "application/octet-stream"
	}
	if len(prefix) >= 8 && string(prefix[:8]) == "\x89BIF\r\n\x1a\n" {
		return ContentTypeBIF
	}
	if len(prefix) >= 4 {
		switch {
		case prefix[0] == 0x00 && prefix[1] == 0x01 && prefix[2] == 0x00 && prefix[3] == 0x00:
			return "font/ttf"
		case string(prefix[:4]) == "OTTO":
			return "font/otf"
		case string(prefix[:4]) == "wOFF":
			return "font/woff"
		case string(prefix[:4]) == "wOF2":
			return "font/woff2"
		}
	}
	if len(prefix) >= 12 && string(prefix[4:8]) == "ftyp" {
		if brand := string(prefix[8:12]); brand == "avif" || brand == "avis" {
			return "image/avif"
		}
	}
	switch detected := http.DetectContentType(prefix); detected {
	case "image/jpeg", "image/png", "image/webp", "image/gif", "image/avif", "text/plain; charset=utf-8":
		return detected
	default:
		return "application/octet-stream"
	}
}

func ifNoneMatchMatches(headerVal, etag string) bool {
	if headerVal == "" {
		return false
	}
	for part := range strings.SplitSeq(headerVal, ",") {
		cand := strings.TrimSpace(part)
		if cand == "*" || cand == etag || strings.TrimPrefix(cand, "W/") == etag {
			return true
		}
	}
	return false
}

func writeBytesResponse(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, body []byte) {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// writeSegmentHandleResponse serves an immutable SegmentHandle with exact
// Content-Length, triggering kernel sendfile(2) when backed by an ArenaFile
// or NVMe spill file.
const maxInlineInitSegmentBytes = 16 << 10 // 16 KiB cap for inline session init.mp4

// LookupCachedInitSegment returns the raw CMAF init.mp4 bytes if already
// resident in RAM inside segcache without triggering origin I/O, NVMe spill
// reads, or transcoding. Returns (nil, false) when cold or larger than 16 KiB.
func (s *Service) LookupCachedInitSegment(
	ctx context.Context,
	assetID int64,
	mediaRev int32,
	profileHash string,
	track string,
	natural bool,
) ([]byte, bool) {
	if s == nil || s.segments == nil || assetID <= 0 || profileHash == "" || track == "" {
		return nil, false
	}
	key := segcache.SegmentKey{
		Timeline:      segcache.Timeline{GridMS: s.gridMS, Natural: natural},
		AssetID:       assetID,
		MediaRevision: mediaRev,
		ProfileHash:   profileHash,
		Track:         track,
		Index:         -1,
	}
	if !segcache.Resident(s.segments, key) {
		return nil, false
	}
	data, err := s.segments.Get(ctx, key)
	if err != nil || len(data) == 0 || len(data) > maxInlineInitSegmentBytes {
		return nil, false
	}
	return data, true
}

type writerOnly struct {
	io.Writer
}

func segmentTargetWriter(w http.ResponseWriter, r *http.Request) io.Writer {
	if r != nil && (r.TLS != nil || r.ProtoMajor >= 2) {
		return writerOnly{w}
	}
	return w
}

func writeSegmentHandleResponse(w http.ResponseWriter, r *http.Request, contentType, cacheControl string, handle *segcache.SegmentHandle) {
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	}
	w.Header().Set("Content-Length", strconv.FormatInt(handle.Len(), 10))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = handle.WriteTo(segmentTargetWriter(w, r))
}

func mapStorageError(err error) error {
	if errors.Is(err, storage.ErrNotFound) {
		return ErrAssetNotFound
	}
	if errors.Is(err, storage.ErrInvalidPath) || errors.Is(err, storage.ErrOutsideRoot) {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return err
}

func mapBlobError(err error) error {
	if errors.Is(err, blob.ErrNotFound) {
		return ErrBlobNotFound
	}
	if errors.Is(err, blob.ErrInvalidKey) {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return err
}

func (s *Service) hasSubtitleBlobStore(isExternal bool) bool {
	if !isExternal {
		return s.derivedBlobs != nil
	}
	return s.derivedBlobs != nil || s.customBlobs != nil
}

// openSubtitleBlob routes embedded subtitle reads strictly to s.derivedBlobs,
// while external subtitles check local s.derivedBlobs (sidecar subtitles) first
// and fall back to s.customBlobs (user-uploaded curated subtitles) on ErrNotFound.
func (s *Service) openSubtitleBlob(ctx context.Context, blobKey string, isExternal bool) (io.ReadCloser, int64, error) {
	if !isExternal {
		if s.derivedBlobs == nil {
			return nil, 0, ErrBlobNotFound
		}
		rc, size, err := s.derivedBlobs.Get(ctx, blobKey)
		if err != nil {
			return nil, 0, mapBlobError(err)
		}
		return rc, size, nil
	}
	if s.derivedBlobs != nil {
		rc, size, err := s.derivedBlobs.Get(ctx, blobKey)
		if err == nil {
			return rc, size, nil
		}
		if !errors.Is(err, blob.ErrNotFound) || s.customBlobs == nil || media.SameBlobStore(s.derivedBlobs, s.customBlobs) {
			return nil, 0, mapBlobError(err)
		}
	}
	if s.customBlobs != nil {
		rc, size, err := s.customBlobs.Get(ctx, blobKey)
		if err != nil {
			return nil, 0, mapBlobError(err)
		}
		return rc, size, nil
	}
	return nil, 0, ErrBlobNotFound
}

func parseTrustedProxyPrefixes(entries []string) []netip.Prefix {
	if len(entries) == 0 {
		return nil
	}
	out := make([]netip.Prefix, 0, len(entries))
	for _, raw := range entries {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "/") {
			if p, err := netip.ParsePrefix(raw); err == nil {
				out = append(out, p.Masked())
			}
			continue
		}
		if addr, err := netip.ParseAddr(raw); err == nil {
			addr = addr.Unmap()
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
		}
	}
	return out
}

func (s *Service) isTrustedProxyRequest(r *http.Request) bool {
	if s == nil || r == nil || len(s.trustedProxies) == 0 {
		return false
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, p := range s.trustedProxies {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func (s *Service) forwardedPrefix(r *http.Request) string {
	if !s.isTrustedProxyRequest(r) {
		return ""
	}
	return sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix"))
}

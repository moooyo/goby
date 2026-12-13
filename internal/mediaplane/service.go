package mediaplane

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/media"
	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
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

	// TrickplayBIFFilename is the canonical media_attachments.filename for BIF v0 trickplay archives.
	TrickplayBIFFilename = media.TrickplayBIFFilename
	// ContentTypeBIF is the MIME type served for Roku/Emby/Jellyfin .bif trickplay archives.
	ContentTypeBIF = media.ContentTypeBIF

	cacheControlImmutable = "private, max-age=31536000, immutable"
	cacheControlPlaylist  = "private, max-age=60"
	cacheControlSubtitle  = "private, max-age=86400"
	cacheControlNoStore   = "no-store"
)

type requestClaimsContextKey struct{}

// WithTicketClaims attaches verified capability ticket claims to ctx so
// in-process callers (such as compat/emby and compat/plex) propagate
// authorization grants and playable_segments [SegmentStartMS, SegmentEndMS)
// windows into mediaplane handlers.
func WithTicketClaims(ctx context.Context, claims ticket.Claims) context.Context {
	return withRequestClaims(ctx, claims)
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
	startIdx := -1
	endIdx := -1
	for i, seg := range segments {
		if seg.EndMS <= win.startMS {
			continue
		}
		if win.endMS > 0 && seg.StartMS >= win.endMS {
			break
		}
		if startIdx < 0 {
			startIdx = i
		}
		endIdx = i + 1
	}
	if startIdx < 0 || endIdx <= startIdx {
		return nil, 0
	}
	return segments[startIdx:endIdx], startIdx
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

// IndexStats captures precomputed goby.idx.v2 L2 index cache telemetry.
type IndexStats struct {
	BlobHits    uint64
	BlobMisses  uint64
	BlobCorrupt uint64
}

// ErrIndexBuilderUnavailable is returned by a MediaIndexBuilder when the
// resident Rust helper pool is disabled or temporarily unavailable, allowing
// mediaplane L3 fallback to index directly in Go.
var ErrIndexBuilderUnavailable = media.ErrIndexBuilderUnavailable

// MediaIndexBuilder constructs a binary goby.idx.v2 index blob for an asset
// (implemented in production by the resident Rust goby-gpu-helper pool).
type MediaIndexBuilder = media.MediaIndexBuilder

// Config configures a protocol-neutral mediaplane Service.
type Config struct {
	Signer                  *ticket.Signer
	Revocations             RevocationChecker
	Assets                  AssetResolver
	Segments                segcache.Store
	ImageL2Cache            segcache.Store // optional dedicated L2 image cache; defaults to an isolated bounded RingStore
	ImageL2MaxBytes         int64          // defaults to 64 MiB when ImageL2Cache is nil
	Blobs                   blob.Store
	SharedFonts             *SharedFontLibrary // optional read-only operator font directory (GOBY_FONT_DIR)
	Transcoder              TranscodeProvider
	IndexCacheMaxItems      int
	IndexCacheMaxBytes      int64
	MKVClusterCacheMaxBytes int64
	BlockCacheBlockSize     int64 // aligned read-ahead block size (default 2 MiB, max 8 MiB)
	BlockCacheMaxBytes      int64 // total BlockReadAheadCache LRU budget (default 64 MiB)
	GridDurationMS          int64
	IndexBuilder            MediaIndexBuilder
	OnIndexMiss             func(ctx context.Context, asset AssetMeta)
	Now                     func() time.Time
}

// Service implements Goby's unified 4-tier CMAF media delivery plane. It can be
// invoked directly in-process by protocol adapters (compat/emby, compat/plex)
// with zero HTTP 302 redirects, or mounted at /media/v1/ via Handler().
type Service struct {
	signer            *ticket.Signer
	revocations       RevocationChecker
	assets            AssetResolver
	segments          segcache.Store
	imageL2           segcache.Store
	blobs             blob.Store
	sharedFonts       *SharedFontLibrary
	transcoder   TranscodeProvider
	gridMS       int64
	now          func() time.Time
	indexCache   *mediaIndexCache
	clusterCache *mkvClusterCache
	blockCache   *BlockReadAheadCache
	imaging      *imageService
	fonts        *fontService
	pgs          *pgsStreamService

	onIndexMiss      func(ctx context.Context, asset AssetMeta)
	onIndexMissSem   chan struct{}
	indexBuilder     MediaIndexBuilder
	indexBlobHits    atomic.Uint64
	indexBlobMisses  atomic.Uint64
	indexBlobCorrupt atomic.Uint64
}

// NewService constructs a Service with bounded index caching, isolated image L2
// caching, and video segment storage.
func NewService(cfg Config) (*Service, error) {
	if cfg.Signer == nil {
		return nil, errors.New("mediaplane: ticket signer is required")
	}
	segStore := cfg.Segments
	if segStore == nil {
		var err error
		segStore, err = segcache.NewRingStore(256<<20, "")
		if err != nil {
			return nil, err
		}
	}
	imageL2 := cfg.ImageL2Cache
	if imageL2 == nil {
		imgMaxBytes := cfg.ImageL2MaxBytes
		if imgMaxBytes <= 0 {
			imgMaxBytes = defaultImageL2CacheBytes
		}
		var err error
		imageL2, err = segcache.NewRingStore(imgMaxBytes, "")
		if err != nil {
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
	return &Service{
		signer:         cfg.Signer,
		revocations:    cfg.Revocations,
		assets:         cfg.Assets,
		segments:       segStore,
		imageL2:        imageL2,
		blobs:          cfg.Blobs,
		sharedFonts:    cfg.SharedFonts,
		transcoder:     cfg.Transcoder,
		gridMS:         gridMS,
		now:            nowFn,
		indexCache:     newMediaIndexCache(cfg.IndexCacheMaxItems, cfg.IndexCacheMaxBytes),
		clusterCache:   newMKVClusterCache(cfg.MKVClusterCacheMaxBytes),
		blockCache:     NewBlockReadAheadCache(cfg.BlockCacheBlockSize, cfg.BlockCacheMaxBytes),
		imaging:        newImageService(defaultImageCacheEntries, defaultImageCacheBytes),
		fonts:          newFontService(),
		pgs:            newPGSStreamService(),
		indexBuilder:   cfg.IndexBuilder,
		onIndexMiss:    cfg.OnIndexMiss,
		onIndexMissSem: make(chan struct{}, 16),
	}, nil
}

// SetMediaIndexBuilder attaches an external goby.idx.v2 builder (the resident
// Rust goby-gpu-helper background pool in production) used on L2 index misses.
func (s *Service) SetMediaIndexBuilder(b MediaIndexBuilder) {
	if s == nil {
		return
	}
	s.indexBuilder = b
}

// BlockCache returns the Service's unified BlockReadAheadCache.
func (s *Service) BlockCache() *BlockReadAheadCache {
	if s == nil {
		return nil
	}
	return s.blockCache
}

// Close stops background block prefetch workers and releases cached buffers.
func (s *Service) Close() error {
	if s == nil || s.blockCache == nil {
		return nil
	}
	return s.blockCache.Close()
}

func (s *Service) newMKVReaderAt(ctx context.Context, backend storage.Backend, asset AssetMeta) io.ReaderAt {
	var spanReader cmaf.SpanReaderAt
	if s.clusterCache != nil {
		ra := s.clusterCache.newReaderAt(ctx, backend, asset)
		if sr, ok := ra.(cmaf.SpanReaderAt); ok {
			spanReader = sr
		}
	}
	var blockReader *BlockCachedReaderAt
	if s.blockCache != nil {
		blockReader = s.blockCache.WrapReaderAt(ctx, asset.AssetID, asset.MediaRevision, asset.FileSize, backend, asset.RelPath)
	}
	if spanReader != nil && blockReader != nil {
		return &hybridMKVReaderAt{
			spanReader:  spanReader,
			blockReader: blockReader,
		}
	}
	if spanReader != nil {
		return spanReader.(io.ReaderAt)
	}
	return blockReader
}

// IndexStats returns cumulative precomputed goby.idx.v2 L2 index blob counters.
func (s *Service) IndexStats() IndexStats {
	if s == nil {
		return IndexStats{}
	}
	return IndexStats{
		BlobHits:    s.indexBlobHits.Load(),
		BlobMisses:  s.indexBlobMisses.Load(),
		BlobCorrupt: s.indexBlobCorrupt.Load(),
	}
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

// AuthorizeRequest validates the stateless HMAC capability ticket in r's query
// string against the request path, expiry, and in-memory revocation cache.
// Performs zero database round trips and zero filesystem stat checks.
func (s *Service) AuthorizeRequest(r *http.Request) (ticket.Claims, error) {
	if r == nil || r.URL == nil {
		return ticket.Claims{}, ErrUnauthorized
	}
	tok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if tok == "" {
		return ticket.Claims{}, ErrUnauthorized
	}
	now := s.now()
	claims, err := s.signer.VerifyPath(tok, r.URL.Path, now)
	if err != nil {
		if errors.Is(err, ticket.ErrScopeMismatch) {
			return ticket.Claims{}, fmt.Errorf("%w: %v", ErrForbidden, err)
		}
		return ticket.Claims{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	if s.revocations != nil && s.revocations.IsTicketRevoked(claims, now) {
		return ticket.Claims{}, ErrTicketRevoked
	}
	return claims, nil
}

// MintAssetTicket signs a short-TTL capability ticket for playback bootstrap.
// When claims.AllowedPrefix is empty, it defaults to "/media/v1/assets/{AssetID}/".
func (s *Service) MintAssetTicket(claims ticket.Claims, ttl time.Duration) (token string, signedPrefix string, err error) {
	if claims.AllowedPrefix == "" && claims.AssetID > 0 {
		claims.AllowedPrefix = fmt.Sprintf("/media/v1/assets/%d/", claims.AssetID)
	}
	tok, signed, err := s.signer.Sign(claims, s.now(), ttl)
	if err != nil {
		return "", "", err
	}
	return tok, signed.AllowedPrefix, nil
}

// MintScopedBlobTicket signs a compact per-object b1 capability ticket bound
// strictly to claims.BlobKey. When ttl >= 1 hour, expiry is aligned upward to
// a 1-hour bucket so repeated responses within the same bucket emit identical
// signed URLs for maximum browser immutable cache hit rate.
func (s *Service) MintScopedBlobTicket(claims ticket.BlobClaims, ttl time.Duration) (token string, expiresUnix int64, err error) {
	now := s.now().UTC()
	if ttl <= 0 {
		ttl = ticket.DefaultBlobTTL
	}
	if ttl > ticket.MaxTTL {
		ttl = ticket.MaxTTL
	}
	effTTL := ttl
	if ttl >= ticket.DefaultBlobBucket {
		exp := ticket.BucketedExpiry(now, ttl, ticket.DefaultBlobBucket)
		if exp.Sub(now) > ticket.MaxTTL {
			exp = exp.Add(-ticket.DefaultBlobBucket)
		}
		if d := exp.Sub(now); d > 0 {
			effTTL = d
		}
	}
	return s.signer.SignBlob(claims, now, effTTL)
}

// SignedBlobURL mints a per-object scoped b1 ticket for blobKey bound to raw
// blob delivery and returns "/media/v1/blobs/{blobKey}?ticket={tok}".
func (s *Service) SignedBlobURL(blobKey string, claims ticket.BlobClaims, ttl time.Duration) (string, error) {
	claims.BlobKey = blobKey
	claims.Scope = ticket.BlobScopeRaw
	tok, _, err := s.MintScopedBlobTicket(claims, ttl)
	if err != nil {
		return "", err
	}
	return "/media/v1/blobs/" + blobKey + "?" + ticket.QueryParam + "=" + tok, nil
}

// SignedImageURL mints a per-object scoped b1 ticket for blobKey bound to the
// exact quantized image transform parameters and returns a quantized
// "/media/v1/images/{blobKey}?w=...&q=...&ticket={tok}" URL.
func (s *Service) SignedImageURL(blobKey string, maxW, maxH, quality int, claims ticket.BlobClaims, ttl time.Duration) (string, error) {
	qW := QuantizeImageDimension(maxW)
	qH := QuantizeImageDimension(maxH)
	qQ := 0
	if qW > 0 || qH > 0 {
		qQ = QuantizeImageQuality(quality)
	}
	claims.BlobKey = blobKey
	claims.Scope = ticket.ImageBlobScope(qW, qH, qQ, "")
	tok, _, err := s.MintScopedBlobTicket(claims, ttl)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.Grow(len(blobKey) + len(tok) + 48)
	sb.WriteString("/media/v1/images/")
	sb.WriteString(blobKey)
	sb.WriteByte('?')
	if qW > 0 {
		sb.WriteString("w=")
		sb.WriteString(strconv.Itoa(qW))
		sb.WriteByte('&')
	}
	if qH > 0 {
		sb.WriteString("h=")
		sb.WriteString(strconv.Itoa(qH))
		sb.WriteByte('&')
	}
	if qW > 0 || qH > 0 {
		sb.WriteString("q=")
		sb.WriteString(strconv.Itoa(qQ))
		sb.WriteByte('&')
	}
	sb.WriteString(ticket.QueryParam)
	sb.WriteByte('=')
	sb.WriteString(tok)
	return sb.String(), nil
}

// AuthorizeBlobRequest verifies a per-object scoped b1 blob ticket in r's query
// string against the exact blobKey (with empty endpoint scope) and checks the
// in-memory revocation cache with zero database round trips.
func (s *Service) AuthorizeBlobRequest(r *http.Request, blobKey string) (ticket.BlobClaims, error) {
	return s.AuthorizeBlobRequestScoped(r, blobKey, "")
}

// AuthorizeBlobRequestScoped verifies a per-object scoped b1 blob ticket in r's
// query string against both blobKey and expectedScope (such as BlobScopeRaw or
// ImageBlobScope) and checks the in-memory revocation cache with zero DB RTTs.
func (s *Service) AuthorizeBlobRequestScoped(r *http.Request, blobKey, expectedScope string) (ticket.BlobClaims, error) {
	if r == nil || r.URL == nil {
		return ticket.BlobClaims{}, ErrUnauthorized
	}
	tok := ticket.ExtractQueryParam(r.URL.RawQuery, ticket.QueryParam)
	if tok == "" {
		return ticket.BlobClaims{}, ErrUnauthorized
	}
	now := s.now()
	claims, err := s.signer.VerifyBlobScoped(tok, blobKey, expectedScope, now)
	if err != nil {
		if errors.Is(err, ticket.ErrScopeMismatch) {
			return ticket.BlobClaims{}, fmt.Errorf("%w: %v", ErrForbidden, err)
		}
		return ticket.BlobClaims{}, fmt.Errorf("%w: %v", ErrUnauthorized, err)
	}
	if s.revocations != nil && s.revocations.IsTicketRevoked(claims.ToRevocationClaims(), now) {
		return ticket.BlobClaims{}, ErrTicketRevoked
	}
	return claims, nil
}

// ServeDirect implements Tier 0 Direct Play, streaming the original asset from
// storage.Backend with HTTP Range (206 Partial Content) support via http.ServeContent.
// When the backend implements storage.SeekableOpener (such as POSIXBackend returning
// a confined *os.File), http.ServeContent receives *os.File directly so net/http
// preserves kernel sendfile(2) zero-copy for both full and bounded HTTP 206 ranges.
func (s *Service) ServeDirect(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}

	var (
		rs     io.ReadSeeker
		closer io.Closer
		size   int64
	)
	if so, ok := backend.(storage.SeekableOpener); ok {
		rsc, sz, openErr := so.OpenSeekable(ctx, asset.RelPath)
		if openErr != nil {
			return mapStorageError(openErr)
		}
		rs, closer, size = rsc, rsc, sz
	} else if s.blockCache != nil {
		st, statErr := backend.Stat(ctx, asset.RelPath)
		if statErr != nil {
			return mapStorageError(statErr)
		}
		bcra := s.blockCache.WrapReaderAt(ctx, asset.AssetID, asset.MediaRevision, st.Size, backend, asset.RelPath)
		closer, size = bcra, st.Size
		rs = io.NewSectionReader(bcra, 0, size)
	} else {
		ra, sz, openErr := backend.OpenReaderAt(ctx, asset.RelPath)
		if openErr != nil {
			return mapStorageError(openErr)
		}
		closer, size = ra, sz
		if seekable, ok := ra.(io.ReadSeeker); ok {
			rs = seekable
		} else {
			rs = io.NewSectionReader(ra, 0, size)
		}
	}
	defer func() { _ = closer.Close() }()

	if ct := resolveAssetContentType(asset); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", fmt.Sprintf("\"a%d-r%d-%x\"", asset.AssetID, asset.MediaRevision, size))

	var modTime time.Time
	if asset.MtimeNS > 0 {
		modTime = time.Unix(0, asset.MtimeNS).UTC()
	}
	name := path.Base(asset.RelPath)
	http.ServeContent(w, r, name, modTime, rs)
	return nil
}

// SignedDownloadURL mints a capability ticket with AllowDownload=true bound to
// assetID and returns a signed "/media/v1/assets/{assetId}/download?ticket=..." URL.
func (s *Service) SignedDownloadURL(assetID int64, claims ticket.Claims, ttl time.Duration) (string, error) {
	if assetID <= 0 {
		return "", ErrInvalidRequest
	}
	claims.AssetID = assetID
	claims.AllowDirect = true
	claims.AllowDownload = true
	tok, _, err := s.MintAssetTicket(claims, ttl)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/media/v1/assets/%d/download?%s=%s", assetID, ticket.QueryParam, tok), nil
}

// ServeDownload serves the original asset bytes as an RFC 5987 attachment with
// zero-copy HTTP Range / sendfile(2) support.
func (s *Service) ServeDownload(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	asset, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	name := path.Base(asset.RelPath)
	if name == "" || name == "." || name == "/" {
		name = fmt.Sprintf("media-%d", assetID)
	}
	w.Header().Set("Content-Disposition", formatAttachmentDisposition(name))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, no-store")
	return s.ServeDirect(ctx, w, r, assetID)
}

func formatAttachmentDisposition(filename string) string {
	cleaned := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return '_'
		}
		return r
	}, filename)
	if cleaned == "" {
		cleaned = "download"
	}
	var ascii strings.Builder
	for _, r := range cleaned {
		switch {
		case r >= 0x20 && r <= 0x7e && r != '"' && r != '\\' && r != ';':
			ascii.WriteRune(r)
		default:
			ascii.WriteByte('_')
		}
	}
	fallback := strings.TrimSpace(ascii.String())
	if fallback == "" {
		fallback = "download"
	}
	encoded := url.PathEscape(cleaned)
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, fallback, encoded)
}

// ServeProgressive delegates a protocol-neutral progressive transcode fallback
// stream (with millisecond StartMS) to the configured TranscodeProvider.
func (s *Service) ServeProgressive(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	req ProgressiveRequest,
) error {
	if s.transcoder == nil {
		return ErrNoTranscoder
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	req.Asset = asset
	req.Backend = backend
	req.Claims = claims
	return s.transcoder.ServeProgressive(ctx, w, r, req)
}

// ServeBlob serves immutable content-addressed blobs (artwork, extracted
// subtitles, deduplicated ASS fonts) from blob.Store with strong ETag,
// If-None-Match -> 304 Not Modified, and immutable Cache-Control headers.
func (s *Service) ServeBlob(ctx context.Context, w http.ResponseWriter, r *http.Request, blobKey string) error {
	if !blob.IsValidKey(blobKey) {
		return fmt.Errorf("%w: invalid blob key", ErrInvalidRequest)
	}
	if s.blobs == nil {
		return ErrBlobNotFound
	}
	info, err := s.blobs.Stat(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}

	etag := `"` + blobKey + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !info.ModTime.IsZero() {
		w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	}
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	rc, size, err := s.blobs.Get(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	var sniffBuf [512]byte
	n, readErr := io.ReadFull(rc, sniffBuf[:])
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return readErr
	}
	prefix := sniffBuf[:n]
	w.Header().Set("Content-Type", detectBlobContentType(prefix))
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	if len(prefix) > 0 {
		if _, err := w.Write(prefix); err != nil {
			return err
		}
	}
	if int64(len(prefix)) < size {
		if _, err := io.Copy(w, rc); err != nil {
			return err
		}
	}
	return nil
}

// ServeTrickplayBIF serves an asset's precomputed trickplay.bif attachment from
// BlobStore with immutable caching and Content-Type: application/x-bif. Returns
// ErrBlobNotFound (HTTP 404) when trickplay thumbnails have not yet been generated.
func (s *Service) ServeTrickplayBIF(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64) error {
	asset, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	var blobKey string
	for _, att := range asset.Attachments {
		if strings.EqualFold(strings.TrimSpace(att.Filename), TrickplayBIFFilename) && strings.TrimSpace(att.BlobKey) != "" {
			blobKey = strings.TrimSpace(att.BlobKey)
			break
		}
	}
	if blobKey == "" || s.blobs == nil {
		return ErrBlobNotFound
	}
	if !blob.IsValidKey(blobKey) {
		return ErrBlobNotFound
	}

	info, err := s.blobs.Stat(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}

	etag := `"` + blobKey + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", cacheControlImmutable)
	if !info.ModTime.IsZero() {
		w.Header().Set("Last-Modified", info.ModTime.UTC().Format(http.TimeFormat))
	}
	if r != nil && ifNoneMatchMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return nil
	}

	rc, size, err := s.blobs.Get(ctx, blobKey)
	if err != nil {
		return mapBlobError(err)
	}
	defer func() { _ = rc.Close() }()

	w.Header().Set("Content-Type", ContentTypeBIF)
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r != nil && r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return nil
	}
	w.WriteHeader(http.StatusOK)
	_, err = io.Copy(w, rc)
	return err
}

// ExtractEmbeddedSubtitle extracts an embedded text subtitle track directly from
// an MKV asset's clusters in pure Go (backed by the MKV cluster LRU cache and
// segcache.Store) without spawning FFmpeg. Returns ErrTrackNotFound when the
// asset is not MKV or the requested stream is not an extractable text subtitle.
func (s *Service) ExtractEmbeddedSubtitle(
	ctx context.Context,
	assetID int64,
	streamIndex int,
	format string,
) (data []byte, canonicalFormat string, err error) {
	if streamIndex < 0 {
		return nil, "", ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return nil, "", err
	}
	if !isMKVContainer(asset.Container, asset.RelPath) {
		return nil, "", ErrTrackNotFound
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) {
			return nil, "", ErrTrackNotFound
		}
		return nil, "", err
	}

	var (
		subTrack cmaf.SubtitleTrack
		found    bool
	)
	for _, st := range cached.index.SubtitleTracks {
		if st.ContainerTrackIndex == streamIndex {
			subTrack = st
			found = true
			break
		}
	}
	if !found || !subTrack.IsText() {
		return nil, "", ErrTrackNotFound
	}

	outFmt := canonicalSubtitleOutputFormat(format)
	if outFmt == "" {
		outFmt = canonicalSubtitleOutputFormat(subTrack.NormalizedCodec())
	}
	switch outFmt {
	case "vtt", "srt", "ass", "ssa":
	default:
		return nil, "", fmt.Errorf("%w: unsupported subtitle format %q", ErrInvalidRequest, format)
	}

	compute := func(computeCtx context.Context) ([]byte, error) {
		var ra io.ReaderAt
		if s.clusterCache != nil || s.blockCache != nil {
			ra = s.newMKVReaderAt(computeCtx, backend, asset)
		} else {
			rac, _, openErr := backend.OpenReaderAt(computeCtx, asset.RelPath)
			if openErr != nil {
				return nil, mapStorageError(openErr)
			}
			defer func() { _ = rac.Close() }()
			ra = rac
		}
		cues, extractErr := cmaf.ExtractMKVTextSubtitles(ra, cached.index, subTrack.TrackNumber, 0, 0)
		if extractErr != nil {
			if errors.Is(extractErr, cmaf.ErrUnsupported) {
				return nil, ErrTrackNotFound
			}
			return nil, extractErr
		}
		switch outFmt {
		case "vtt":
			return cmaf.RenderWebVTT(cues, subTrack.CodecID), nil
		case "ass", "ssa":
			return cmaf.RenderASS(cues, subTrack.CodecPrivate, subTrack.CodecID), nil
		case "srt":
			return cmaf.RenderSRT(cues, subTrack.CodecID), nil
		default:
			return nil, fmt.Errorf("%w: unsupported subtitle format %q", ErrInvalidRequest, format)
		}
	}

	if s.segments != nil {
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   "mkv-sub-extract",
			Track:         fmt.Sprintf("sub-%d-%s", streamIndex, outFmt),
			Index:         0,
		}
		data, err = s.segments.GetOrCompute(ctx, key, compute)
	} else {
		data, err = compute(ctx)
	}
	if err != nil {
		return nil, "", err
	}
	return data, outFmt, nil
}

// ServeEmbeddedSubtitle serves an embedded MKV text subtitle track extracted on
// the fly in pure Go whenever background subtitle extraction has not yet
// populated a BlobStore blob key.
func (s *Service) ServeEmbeddedSubtitle(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	assetID int64,
	streamIndex int,
	format string,
) error {
	data, outFmt, err := s.ExtractEmbeddedSubtitle(ctx, assetID, streamIndex, format)
	if err != nil {
		return err
	}
	writeBytesResponse(w, r, subtitleFormatContentType(outFmt), cacheControlSubtitle, data)
	return nil
}

func canonicalSubtitleOutputFormat(format string) string {
	switch strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), ".")) {
	case "vtt", "webvtt":
		return "vtt"
	case "srt", "subrip":
		return "srt"
	case "ass":
		return "ass"
	case "ssa":
		return "ssa"
	default:
		return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(format), "."))
	}
}

func subtitleFormatContentType(format string) string {
	switch format {
	case "vtt":
		return "text/vtt; charset=utf-8"
	case "ass", "ssa":
		return "text/x-ssa; charset=utf-8"
	case "srt":
		return "application/x-subrip; charset=utf-8"
	default:
		return "text/plain; charset=utf-8"
	}
}

// --- Internal helpers ---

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

func inferHybridAudioCodecString(profile string) string {
	if strings.Contains(strings.ToLower(profile), "opus") {
		return "opus"
	}
	return "mp4a.40.2"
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
	trimmed := strings.TrimSpace(string(prefix))
	switch {
	case strings.HasPrefix(trimmed, "WEBVTT"):
		return "text/vtt; charset=utf-8"
	case strings.HasPrefix(trimmed, "[Script Info]"):
		return "text/x-ssa; charset=utf-8"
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
	return http.DetectContentType(prefix)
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

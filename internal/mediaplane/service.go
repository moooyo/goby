package mediaplane

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/moooyo/goby/internal/core/playback"
	"github.com/moooyo/goby/internal/kernel/cmaf"
	"github.com/moooyo/goby/internal/kernel/cmaf/hls"
	"github.com/moooyo/goby/internal/kernel/mediaframe"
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

	// TrickplayBIFFilename is the canonical media_attachments.filename for BIF v0 trickplay archives.
	TrickplayBIFFilename = "trickplay.bif"
	// ContentTypeBIF is the MIME type served for Roku/Emby/Jellyfin .bif trickplay archives.
	ContentTypeBIF = "application/x-bif"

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

// Config configures a protocol-neutral mediaplane Service.
type Config struct {
	Signer                  *ticket.Signer
	Revocations             RevocationChecker
	Assets                  AssetResolver
	Segments                segcache.Store
	ImageL2Cache            segcache.Store // optional dedicated L2 image cache; defaults to an isolated bounded RingStore
	ImageL2MaxBytes         int64          // defaults to 64 MiB when ImageL2Cache is nil
	Blobs                   blob.Store
	Transcoder              TranscodeProvider
	IndexCacheMaxItems      int
	IndexCacheMaxBytes      int64
	MKVClusterCacheMaxBytes int64
	GridDurationMS          int64
	LLHLSBlockTimeout       time.Duration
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
	transcoder        TranscodeProvider
	gridMS            int64
	llhlsBlockTimeout time.Duration
	now               func() time.Time
	indexCache        *mediaIndexCache
	clusterCache      *mkvClusterCache
	imaging           *imageService
	llhls             *llhlsTracker

	onIndexMiss      func(ctx context.Context, asset AssetMeta)
	onIndexMissSem   chan struct{}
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
	llhlsBlockTimeout := cfg.LLHLSBlockTimeout
	if llhlsBlockTimeout <= 0 {
		llhlsBlockTimeout = defaultLLHLSBlockTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &Service{
		signer:            cfg.Signer,
		revocations:       cfg.Revocations,
		assets:            cfg.Assets,
		segments:          segStore,
		imageL2:           imageL2,
		blobs:             cfg.Blobs,
		transcoder:        cfg.Transcoder,
		gridMS:            gridMS,
		llhlsBlockTimeout: llhlsBlockTimeout,
		now:               nowFn,
		indexCache:        newMediaIndexCache(cfg.IndexCacheMaxItems, cfg.IndexCacheMaxBytes),
		clusterCache:      newMKVClusterCache(cfg.MKVClusterCacheMaxBytes),
		imaging:           newImageService(defaultImageCacheEntries, defaultImageCacheBytes),
		llhls:             newLLHLSTracker(defaultLLHLSMaxStreams),
		onIndexMiss:       cfg.OnIndexMiss,
		onIndexMissSem:    make(chan struct{}, 16),
	}, nil
}

// IndexStats returns cumulative precomputed goby.idx.v1 L2 index blob counters.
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

// ResolveAssetMeta resolves immutable metadata (including owning ItemID and
// LibraryID) for assetID so protocol adapters can enforce item-level RBAC before
// delegating to ServeDirect.
func (s *Service) ResolveAssetMeta(ctx context.Context, assetID int64) (AssetMeta, error) {
	meta, _, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return AssetMeta{}, err
	}
	return meta, nil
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

// ServeRemuxMaster implements Tier 1 Pure-Go CMAF Remux master.m3u8 generation.
func (s *Service) ServeRemuxMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, rawQuery string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) && s.transcoder != nil && asset.DurationMS > 0 {
			if rc, ok := requestClaimsFromContext(ctx); ok && !rc.AllowTranscode {
				return ErrForbidden
			}
			return s.serveFallbackTranscodeMaster(ctx, w, r, asset, "", rawQuery)
		}
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}

	audioMetaByIdx := indexAudioMeta(asset.AudioTracks)
	audioRenditions := make([]hls.AudioRendition, 0, len(cached.index.AudioTracks))
	for i, tr := range cached.index.AudioTracks {
		if !tr.CMAFMuxable {
			continue
		}
		meta, hasMeta := audioMetaByIdx[tr.ContainerTrackIndex]
		name := tr.Title
		if name == "" {
			name = fmt.Sprintf("Audio %d", len(audioRenditions)+1)
		}
		lang := tr.Config.Language
		channels := int(tr.Config.Channels)
		isDef := len(audioRenditions) == 0
		if hasMeta {
			if meta.Title != "" {
				name = meta.Title
			}
			if meta.Language != "" {
				lang = meta.Language
			}
			if meta.Channels > 0 {
				channels = meta.Channels
			}
			isDef = meta.IsDefault
		}
		if lang == "" {
			lang = "und"
		}
		if channels <= 0 {
			channels = 2
		}
		codecStr := ""
		if i < len(cached.audioCodecs) {
			codecStr = cached.audioCodecs[i]
		}
		audioRenditions = append(audioRenditions, hls.AudioRendition{
			Name:       name,
			Language:   lang,
			Channels:   channels,
			Codec:      codecStr,
			Default:    isDef,
			AutoSelect: true,
			URI:        fmt.Sprintf("audio-%d/main.m3u8", tr.ContainerTrackIndex),
		})
	}

	spec := hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        cached.videoCodec,
			URI:          "video/main.m3u8",
		},
		Audio:     audioRenditions,
		Subtitles: buildMasterSubtitleRenditions(r, asset, -1),
		Query:     ticketQueryOnly(rawQuery),
	}
	body, err := hls.BuildMasterPlaylist(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxPlaylist implements Tier 1 Pure-Go CMAF Remux natural-GOP media playlist generation.
func (s *Service) ServeRemuxPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track, rawQuery string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) && s.transcoder != nil && asset.DurationMS > 0 {
			if rc, ok := requestClaimsFromContext(ctx); ok && !rc.AllowTranscode {
				return ErrForbidden
			}
			return s.serveFallbackTranscodePlaylist(ctx, w, r, asset, track, rawQuery)
		}
		return err
	}
	if _, _, _, err := resolveRemuxTrack(cached.index, track); err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
	segments, _ := sliceWindowSegments(cached.segments, win)
	if len(segments) == 0 {
		return ErrInvalidSegment
	}

	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	tq := ticketQueryOnly(rawQuery)
	body, err := hls.BuildNaturalGOPPlaylist(hls.NaturalGOPPlaylistSpec{
		InitURI:  appendQuery("init.mp4", tq),
		StartMS:  startMS,
		Segments: segments,
		SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeRemuxInit implements Tier 1 Pure-Go CMAF Remux init.mp4 generation via segcache.Store.
func (s *Service) ServeRemuxInit(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string) error {
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	isVideo, audioPos, canonicalTrack, err := resolveRemuxTrack(cached.index, track)
	if err != nil {
		return err
	}

	var prebuilt []byte
	if cached.prebuiltInits != nil {
		if isVideo {
			prebuilt = cached.prebuiltInits.Video
		} else if audioPos >= 0 && audioPos < len(cached.prebuiltInits.Audios) {
			prebuilt = cached.prebuiltInits.Audios[audioPos]
		}
	}

	var data []byte
	if len(prebuilt) > 0 {
		data = prebuilt
	} else {
		key := segcache.SegmentKey{
			AssetID:       asset.AssetID,
			MediaRevision: asset.MediaRevision,
			ProfileHash:   "cmaf-remux",
			Track:         canonicalTrack,
			Index:         -1,
		}
		data, err = s.segments.GetOrCompute(ctx, key, func(_ context.Context) ([]byte, error) {
			if isVideo {
				return cached.index.BuildVideoInitSegment()
			}
			return cached.index.BuildAudioInitSegment(audioPos)
		})
		if err != nil {
			return err
		}
	}

	ct := contentTypeMP4Video
	if !isVideo {
		ct = contentTypeMP4Audio
	}
	writeBytesResponse(w, r, ct, cacheControlImmutable, data)
	return nil
}

// ServeRemuxSegment implements Tier 1 Pure-Go CMAF Remux segN.m4s generation via
// segcache.Store with zero FFmpeg execution and zero temporary disk writes.
func (s *Service) ServeRemuxSegment(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, track string, segIndex int) error {
	if segIndex < 0 {
		return ErrInvalidSegment
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return err
	}
	isVideo, audioPos, canonicalTrack, err := resolveRemuxTrack(cached.index, track)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
	segments, firstIdx := sliceWindowSegments(cached.segments, win)
	if segIndex >= len(segments) {
		return ErrInvalidSegment
	}
	physicalIdx := firstIdx + segIndex
	segSpec := cached.segments[physicalIdx]

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   "cmaf-remux",
		Track:         canonicalTrack,
		Index:         physicalIdx,
	}
	data, err := s.segments.GetOrCompute(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		seq := uint32(physicalIdx + 1)
		if cached.index.Container == "mkv" && s.clusterCache != nil {
			ra := s.clusterCache.newReaderAt(computeCtx, backend, asset)
			if isVideo {
				return cached.index.BuildVideoMediaSegment(ra, seq, segSpec)
			}
			return cached.index.BuildAudioMediaSegment(ra, audioPos, seq, segSpec)
		}
		ra, _, openErr := backend.OpenReaderAt(computeCtx, asset.RelPath)
		if openErr != nil {
			return nil, mapStorageError(openErr)
		}
		defer func() { _ = ra.Close() }()
		if isVideo {
			return cached.index.BuildVideoMediaSegment(ra, seq, segSpec)
		}
		return cached.index.BuildAudioMediaSegment(ra, audioPos, seq, segSpec)
	})
	if err != nil {
		return err
	}

	ct := contentTypeISOSegment
	if !isVideo {
		ct = contentTypeMP4Audio
	}
	writeBytesResponse(w, r, ct, cacheControlImmutable, data)
	return nil
}

// ServeHybridMaster implements Tier 2 Demuxed Hybrid master.m3u8 generation.
// The video variant points directly to Tier 1 Pure-Go CMAF video remux (zero FFmpeg),
// while audio renditions point to audio-only transcoded CMAF tracks.
func (s *Service) ServeHybridMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		if errors.Is(err, cmaf.ErrUnsupported) && s.transcoder != nil && asset.DurationMS > 0 {
			if rc, ok := requestClaimsFromContext(ctx); ok && !rc.AllowTranscode {
				return ErrForbidden
			}
			return s.serveFallbackTranscodeMaster(ctx, w, r, asset, profile, rawQuery)
		}
		return err
	}
	if cached.index.VideoTrack == nil {
		return ErrTrackNotFound
	}

	targetAudioCodec := inferHybridAudioCodecString(profile)
	if spec, ok := s.LookupTranscodeSpec(profile); ok && spec.AudioCodec != "" {
		targetAudioCodec = inferHybridAudioCodecString(spec.AudioCodec)
	}
	audioRenditions := make([]hls.AudioRendition, 0, max(1, len(asset.AudioTracks)))
	if len(asset.AudioTracks) > 0 {
		for i, tr := range asset.AudioTracks {
			name := tr.Title
			if name == "" {
				name = fmt.Sprintf("Audio %d", i+1)
			}
			lang := tr.Language
			if lang == "" {
				lang = "und"
			}
			ch := tr.Channels
			if ch <= 0 {
				ch = 2
			}
			audioRenditions = append(audioRenditions, hls.AudioRendition{
				Name:       name,
				Language:   lang,
				Channels:   ch,
				Codec:      targetAudioCodec,
				Default:    tr.IsDefault,
				AutoSelect: true,
				URI:        fmt.Sprintf("audio/audio-%d/main.m3u8", tr.Index),
			})
		}
	} else {
		audioRenditions = append(audioRenditions, hls.AudioRendition{
			Name:       "Audio 1",
			Language:   "und",
			Channels:   2,
			Codec:      targetAudioCodec,
			Default:    true,
			AutoSelect: true,
			URI:        "audio/audio-1/main.m3u8",
		})
	}

	spec := hls.MasterPlaylistSpec{
		Video: hls.VideoRendition{
			BandwidthBPS: estimateBandwidthBPS(asset, cached.index.DurationMS),
			Width:        int(cached.index.VideoTrack.Width),
			Height:       int(cached.index.VideoTrack.Height),
			Codec:        cached.videoCodec,
			URI:          resolveHybridVideoURI(r, assetID, profile),
		},
		Audio:     audioRenditions,
		Subtitles: buildMasterSubtitleRenditions(r, asset, -1),
		Query:     ticketQueryOnly(rawQuery),
	}
	body, err := hls.BuildMasterPlaylist(spec)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeHybridAudioPlaylist implements Tier 2 Demuxed Hybrid audio-only CMAF
// playlist generation. For CMAF-indexable containers it emits the exact same
// natural-GOP schedule as Tier 1 video (ServeRemuxPlaylist); otherwise it falls
// back to a deterministic 4s fixed-grid playlist.
func (s *Service) ServeHybridAudioPlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, track, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	if _, _, err := parseHybridAudioTrack(track); err != nil {
		return err
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	tq := ticketQueryOnly(rawQuery)

	cached, idxErr := s.getOrLoadIndex(ctx, asset, backend)
	if idxErr == nil && len(cached.segments) > 0 {
		win := resolveMediaWindow(ctx, nil, max(cached.index.DurationMS, asset.DurationMS))
		segments, _ := sliceWindowSegments(cached.segments, win)
		if len(segments) == 0 {
			return ErrInvalidSegment
		}
		body, err := hls.BuildNaturalGOPPlaylist(hls.NaturalGOPPlaylistSpec{
			InitURI:  appendQuery("init.mp4", tq),
			StartMS:  startMS,
			Segments: segments,
			SegmentURI: func(index int, _ cmaf.SegmentSpec) string {
				return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
			},
		})
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
		}
		writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
		return nil
	}
	if errors.Is(idxErr, cmaf.ErrUnsupported) && s.transcoder == nil {
		return idxErr
	}

	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	durMS := win.durationMS
	if durMS <= 0 {
		return ErrInvalidRequest
	}
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS: durMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery("init.mp4", tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeHybridAudioSegment implements Tier 2 Demuxed Hybrid audio-only CMAF init
// (segIndex == -1) and media segment (segIndex >= 0) delivery through segcache.Store
// and TranscodeProvider (mode = "audio_cmaf").
func (s *Service) ServeHybridAudioSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile, track string,
	segIndex int,
) error {
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		return err
	}
	if segIndex < -1 {
		return ErrInvalidSegment
	}
	audioIdx, canonicalTrack, err := parseHybridAudioTrack(track)
	if err != nil {
		return err
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}

	var (
		cached      *cachedMediaIndex
		schedule    []cmaf.SegmentSpec
		startMS     int64
		durMS       int64
		cacheIdx    = segIndex
		trackKey    = canonicalTrack
		reqSegIndex = segIndex
	)
	if idxCached, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && len(idxCached.segments) > 0 {
		cached = idxCached
		schedule = idxCached.segments
		win := resolveMediaWindow(ctx, &claims, max(idxCached.index.DurationMS, asset.DurationMS))
		sliced, firstIdx := sliceWindowSegments(schedule, win)
		if segIndex >= 0 {
			if segIndex >= len(sliced) {
				return ErrInvalidSegment
			}
			physicalIdx := firstIdx + segIndex
			cacheIdx = physicalIdx
			reqSegIndex = physicalIdx
			startMS = schedule[physicalIdx].StartMS
			durMS = schedule[physicalIdx].DurationMS()
		} else if win.active && firstIdx > 0 && firstIdx < len(schedule) {
			startMS = schedule[firstIdx].StartMS
		}
	} else {
		win := resolveMediaWindow(ctx, &claims, asset.DurationMS)
		var relStartMS int64
		relStartMS, durMS, err = s.gridSlotBounds(win.durationMS, segIndex)
		if err != nil {
			return err
		}
		startMS = win.startMS + relStartMS
		if segIndex == -1 {
			startMS = win.startMS
		}
		trackKey = windowScopedTrack(canonicalTrack, win)
	}

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         trackKey,
		Index:         cacheIdx,
	}
	data, err := s.getOrEnsureTranscodedSegment(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		if s.transcoder == nil {
			return nil, ErrNoTranscoder
		}
		var specPtr *TranscodeSpec
		if spec, ok := s.LookupTranscodeSpec(profile); ok {
			specCopy := spec
			specPtr = &specCopy
		}
		req := TranscodeRequest{
			Mode:            TranscodeModeAudioCMAF,
			Asset:           asset,
			Backend:         backend,
			Claims:          claims,
			ProfileHash:     profile,
			Track:           trackKey,
			AudioTrackIdx:   audioIdx,
			SegmentIndex:    reqSegIndex,
			GridMS:          s.gridMS,
			StartMS:         startMS,
			DurationMS:      durMS,
			Spec:            specPtr,
			SegmentSchedule: schedule,
		}
		if cached != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
			s.attachDemuxWindowReader(&req, cached, asset, backend, false, audioIdx, false)
		}
		return s.transcoder.EnsureSegment(computeCtx, req)
	})
	if err != nil {
		return err
	}
	writeBytesResponse(w, r, contentTypeMP4Audio, cacheControlImmutable, mediaframe.RawPayload(data))
	return nil
}

type transcodeMasterMeta struct {
	vcodec           string
	acodec           string
	width            int
	height           int
	bps              int64
	bitDepth         int
	audioChannels    int
	selectedAudioIdx int
	toneMapSDR       bool
	burnSubtitleIdx  int
}

// ServeTranscodeMaster implements Tier 3 Windowed Deterministic Transcode
// HLS v7 master.m3u8 generation with fully decoupled video rungs, per-track
// audio renditions (reusing Tier 1 Pure-Go audio when compatible or Tier 2
// audio-only CMAF transcode otherwise), WebVTT subtitle renditions, and
// multi-rung ABR ladder variants sharing canonical video-only ProfileHash
// tokens identical to playback.Plan.
func (s *Service) ServeTranscodeMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	return s.serveTranscodeMaster(ctx, w, r, asset, backend, profile, rawQuery, "video/main.m3u8")
}

func (s *Service) serveTranscodeMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, backend storage.Backend, profile, rawQuery, primaryURI string) error {
	if _, err := parseStartMSQuery(rawQuery); err != nil {
		return err
	}

	meta := resolveTranscodeMasterMeta(s, profile, asset)
	audioRenditions := s.buildTranscodeAudioRenditions(ctx, r, asset, backend, meta, rawQuery)
	subRenditions := buildMasterSubtitleRenditions(r, asset, meta.burnSubtitleIdx)

	primaryVideoCodec := buildTranscodeRFC6381Codecs(meta.vcodec, "", meta.width, meta.height, meta.bitDepth, false)

	query := ticketQueryOnly(rawQuery)
	if rawStart := ticket.ExtractQueryParam(rawQuery, "start_ms"); rawStart != "" {
		if query != "" {
			query += "&start_ms=" + rawStart
		} else {
			query = "start_ms=" + rawStart
		}
	}
	if llVal := strings.TrimSpace(ticket.ExtractQueryParam(rawQuery, "ll")); llVal == "1" || strings.EqualFold(llVal, "true") {
		if query != "" {
			query += "&ll=1"
		} else {
			query = "ll=1"
		}
	}

	variants := make([]hls.VideoRendition, 0, len(playback.StandardLadder)+1)
	variants = append(variants, hls.VideoRendition{
		BandwidthBPS: meta.bps,
		Width:        meta.width,
		Height:       meta.height,
		Codec:        primaryVideoCodec,
		URI:          primaryURI,
	})

	if meta.burnSubtitleIdx < 0 && !isAtOrBelowLowestABRRung(meta.width, meta.height, meta.bps) {
		srcW, srcH := meta.width, meta.height
		if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
			srcW, srcH = asset.Video.Width, asset.Video.Height
		}
		for _, rung := range playback.StandardLadder {
			if rung.BitrateBPS >= meta.bps {
				continue
			}
			if meta.width > 0 && meta.height > 0 && rung.Width > meta.width && rung.Height > meta.height {
				continue
			}
			rungW, rungH := playback.FitDimensions(srcW, srcH, rung.Width, rung.Height)
			if rungW <= 0 || rungH <= 0 {
				continue
			}
			if (meta.width > 0 && rungW > meta.width) || (meta.height > 0 && rungH > meta.height) {
				continue
			}
			rungProfile := playback.EncodeVideoProfileToken(playback.ProfileSpec{
				Label:           rung.Name,
				VideoCodec:      meta.vcodec,
				TargetWidth:     rungW,
				TargetHeight:    rungH,
				VideoBitrateBPS: rung.BitrateBPS,
				TargetBitDepth:  meta.bitDepth,
				ToneMapSDR:      meta.toneMapSDR,
				BurnSubtitleIdx: -1,
			})
			if !isValidProfileHash(rungProfile) || rungProfile == profile {
				continue
			}
			rungCodecs := buildTranscodeRFC6381Codecs(meta.vcodec, "", rungW, rungH, meta.bitDepth, false)
			variants = append(variants, hls.VideoRendition{
				BandwidthBPS: rung.BitrateBPS,
				Width:        rungW,
				Height:       rungH,
				Codec:        rungCodecs,
				URI:          resolveTranscodeSiblingURI(r, asset.AssetID, profile, rungProfile),
			})
		}
	}

	body, err := hls.BuildMasterPlaylist(hls.MasterPlaylistSpec{
		Variants:  variants,
		Audio:     audioRenditions,
		Subtitles: subRenditions,
		Query:     query,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

func (s *Service) buildTranscodeAudioRenditions(
	ctx context.Context,
	r *http.Request,
	asset AssetMeta,
	backend storage.Backend,
	meta transcodeMasterMeta,
	rawQuery string,
) []hls.AudioRendition {
	if len(asset.AudioTracks) == 0 {
		return nil
	}

	targetAudioCodec := meta.acodec
	targetChannels := meta.audioChannels
	selectedAudioIdx := meta.selectedAudioIdx
	if rawAudioProf := strings.TrimSpace(ticket.ExtractQueryParam(rawQuery, "audio_profile")); rawAudioProf != "" {
		if apSpec, ok := playback.DecodeProfileToken(rawAudioProf); ok {
			if apSpec.AudioCodec != "" {
				targetAudioCodec = apSpec.AudioCodec
			}
			if apSpec.AudioChannels > 0 {
				targetChannels = apSpec.AudioChannels
			}
			if apSpec.SelectedAudioIdx >= 0 {
				selectedAudioIdx = apSpec.SelectedAudioIdx
			}
		}
	}
	if targetAudioCodec == "" {
		targetAudioCodec = "aac"
	}

	// Best-effort check for CMAF-indexable assets so compatible audio tracks reuse
	// Tier 1 Pure-Go audio remux (zero FFmpeg) while incompatible tracks route to
	// Tier 2 Audio-Only CMAF transcode.
	var cached *cachedMediaIndex
	if backend != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		if c, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && c != nil && c.index != nil {
			cached = c
		}
	}

	renditions := make([]hls.AudioRendition, 0, len(asset.AudioTracks))
	for i, tr := range asset.AudioTracks {
		name := tr.Title
		if name == "" {
			name = fmt.Sprintf("Audio %d", i+1)
		}
		lang := tr.Language
		if lang == "" {
			lang = "und"
		}
		srcCh := tr.Channels
		if srcCh <= 0 {
			srcCh = 2
		}

		isDef := tr.IsDefault
		if selectedAudioIdx >= 0 {
			isDef = tr.Index == selectedAudioIdx
		}

		if cached != nil {
			if pos := findAudioTrackPos(cached.index, tr.Index); pos >= 0 &&
				normalizeAudioCodecName(tr.Codec) == targetAudioCodec &&
				(targetChannels <= 0 || srcCh <= targetChannels) {
				codecStr := ""
				if pos < len(cached.audioCodecs) {
					codecStr = cached.audioCodecs[pos]
				}
				if codecStr == "" {
					codecStr = inferHybridAudioCodecString(targetAudioCodec)
				}
				renditions = append(renditions, hls.AudioRendition{
					Name:       name,
					Language:   lang,
					Channels:   srcCh,
					Codec:      codecStr,
					Default:    isDef,
					AutoSelect: true,
					URI:        resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("remux/audio-%d/main.m3u8", tr.Index)),
				})
				continue
			}
		}

		outCh := srcCh
		if targetChannels > 0 && outCh > targetChannels {
			outCh = targetChannels
		}
		audioProfile := playback.EncodeAudioProfileToken(targetAudioCodec, outCh, -1)
		renditions = append(renditions, hls.AudioRendition{
			Name:       name,
			Language:   lang,
			Channels:   outCh,
			Codec:      inferHybridAudioCodecString(targetAudioCodec),
			Default:    isDef,
			AutoSelect: true,
			URI:        resolveAssetSubpathURI(r, asset.AssetID, fmt.Sprintf("hybrid/%s/audio/audio-%d/main.m3u8", audioProfile, tr.Index)),
		})
	}
	return renditions
}

func normalizeAudioCodecName(codec string) string {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "mp4a":
		return "aac"
	case "opus":
		return "opus"
	case "ac3", "ac-3":
		return "ac3"
	case "eac3", "ec-3":
		return "eac3"
	case "flac":
		return "flac"
	default:
		return strings.ToLower(strings.TrimSpace(codec))
	}
}

// serveFallbackTranscodeMaster seamlessly transitions a Tier 1 (remux) or Tier 2
// (hybrid) master playlist request to a Tier 3 deterministic-grid transcode
// master when pure-Go CMAF indexing returns cmaf.ErrUnsupported. All emitted
// URIs stay under /media/v1/assets/{assetID}/ so the existing ticket authorizes
// cleanly with zero 403.
func (s *Service) serveFallbackTranscodeMaster(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, sourceProfile, rawQuery string) error {
	fallbackProfile := s.buildFallbackTranscodeProfile(ctx, asset, sourceProfile, "")
	primaryURI := resolveTranscodeAssetURI(r, asset.AssetID, fallbackProfile, "video/main.m3u8")
	effQuery := rawQuery
	if sourceProfile != "" && ticket.ExtractQueryParam(rawQuery, "audio_profile") == "" {
		acodec := ""
		ch := 2
		selIdx := -1
		if spec, ok := s.LookupTranscodeSpec(sourceProfile); ok {
			acodec = spec.AudioCodec
			if spec.AudioChannels > 0 {
				ch = spec.AudioChannels
			}
			selIdx = spec.SelectedAudioIdx
		} else if strings.Contains(strings.ToLower(sourceProfile), "opus") {
			acodec = "opus"
		}
		if acodec != "" {
			ap := playback.EncodeAudioProfileToken(acodec, ch, selIdx)
			if effQuery != "" {
				effQuery += "&audio_profile=" + ap
			} else {
				effQuery = "audio_profile=" + ap
			}
		}
	}
	w.Header().Set("X-Goby-Fallback-Tier", string(playback.TierWindowTranscode))
	return s.serveTranscodeMaster(ctx, w, r, asset, nil, fallbackProfile, effQuery, primaryURI)
}

// serveFallbackTranscodePlaylist seamlessly transitions a Tier 1 remux media
// playlist request to a Tier 3 deterministic-grid media playlist when pure-Go
// CMAF indexing returns cmaf.ErrUnsupported.
func (s *Service) serveFallbackTranscodePlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, asset AssetMeta, track, rawQuery string) error {
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	fallbackProfile := s.buildFallbackTranscodeProfile(ctx, asset, "", track)
	tq := ticketQueryOnly(rawQuery)
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS: win.durationMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery(resolveTranscodeAssetURI(r, asset.AssetID, fallbackProfile, "video/init.mp4"), tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(resolveTranscodeAssetURI(r, asset.AssetID, fallbackProfile, fmt.Sprintf("video/seg/%d.m4s", index)), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	w.Header().Set("X-Goby-Fallback-Tier", string(playback.TierWindowTranscode))
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

func (s *Service) buildFallbackTranscodeProfile(ctx context.Context, asset AssetMeta, sourceProfile, track string) string {
	srcW, srcH := 1920, 1080
	if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
		srcW, srcH = asset.Video.Width, asset.Video.Height
	}
	var maxW, maxH int
	var maxBPS int64
	if rc, ok := requestClaimsFromContext(ctx); ok {
		maxW = rc.MaxVideoWidth
		maxH = rc.MaxVideoHeight
		maxBPS = rc.MaxBitrateBPS
	}
	rung := playback.SnapToLadder(srcW, srcH, maxW, maxH, maxBPS)
	targetW, targetH := playback.FitDimensions(srcW, srcH, rung.Width, rung.Height)

	toneMapSDR := false
	if asset.Video != nil && (asset.Video.DVProfile > 0 || isHDRColorTransfer(asset.Video.ColorTransfer)) {
		toneMapSDR = true
	}

	return playback.EncodeVideoProfileToken(playback.ProfileSpec{
		Label:           rung.Name,
		VideoCodec:      "h264",
		TargetWidth:     targetW,
		TargetHeight:    targetH,
		VideoBitrateBPS: rung.BitrateBPS,
		TargetBitDepth:  8,
		ToneMapSDR:      toneMapSDR,
		BurnSubtitleIdx: -1,
	})
}

func isHDRColorTransfer(transfer string) bool {
	switch strings.ToLower(strings.TrimSpace(transfer)) {
	case "smpte2084", "pq", "arib-std-b67", "hlg", "hdr10", "hdr10+":
		return true
	default:
		return false
	}
}

func resolveTranscodeMasterMeta(s *Service, profile string, asset AssetMeta) transcodeMasterMeta {
	meta := transcodeMasterMeta{
		selectedAudioIdx: defaultAudioTrackIndex(asset),
		burnSubtitleIdx:  -1,
	}
	if len(asset.AudioTracks) > 0 {
		meta.audioChannels = 2
	}
	if spec, ok := s.LookupTranscodeSpec(profile); ok {
		meta.vcodec = strings.ToLower(strings.TrimSpace(spec.VideoCodec))
		meta.acodec = strings.ToLower(strings.TrimSpace(spec.AudioCodec))
		meta.width = spec.TargetWidth
		meta.height = spec.TargetHeight
		meta.bps = spec.VideoBitrateBPS
		meta.bitDepth = spec.TargetBitDepth
		if spec.AudioChannels > 0 {
			meta.audioChannels = spec.AudioChannels
		}
		meta.toneMapSDR = spec.ToneMapSDR
		meta.selectedAudioIdx = spec.SelectedAudioIdx
		meta.burnSubtitleIdx = spec.BurnSubtitleIdx
	}
	lower := strings.ToLower(profile)
	if meta.vcodec == "" {
		switch {
		case strings.Contains(lower, "av1"):
			meta.vcodec = "av1"
		case strings.Contains(lower, "hevc"), strings.Contains(lower, "h265"):
			meta.vcodec = "hevc"
		default:
			meta.vcodec = "h264"
		}
	}
	if meta.acodec == "" {
		if strings.Contains(lower, "opus") {
			meta.acodec = "opus"
		} else {
			meta.acodec = "aac"
		}
	}
	if meta.bitDepth <= 0 {
		if strings.Contains(lower, "10bit") {
			meta.bitDepth = 10
		} else {
			meta.bitDepth = 8
		}
	}
	if meta.bps <= 0 {
		switch {
		case strings.HasPrefix(lower, "2160p"):
			meta.bps = 20_000_000
		case strings.HasPrefix(lower, "1080p-8m"):
			meta.bps = 8_000_000
		case strings.HasPrefix(lower, "1080p"):
			meta.bps = 4_000_000
		case strings.HasPrefix(lower, "720p"):
			meta.bps = 3_000_000
		case strings.HasPrefix(lower, "480p"):
			meta.bps = 1_500_000
		default:
			meta.bps = estimateBandwidthBPS(asset, asset.DurationMS)
		}
	}
	if meta.width <= 0 || meta.height <= 0 {
		switch {
		case strings.HasPrefix(lower, "2160p"):
			meta.width, meta.height = 3840, 2160
		case strings.HasPrefix(lower, "1080p"):
			meta.width, meta.height = 1920, 1080
		case strings.HasPrefix(lower, "720p"):
			meta.width, meta.height = 1280, 720
		case strings.HasPrefix(lower, "480p"):
			meta.width, meta.height = 854, 480
		default:
			if asset.Video != nil && asset.Video.Width > 0 && asset.Video.Height > 0 {
				meta.width, meta.height = asset.Video.Width, asset.Video.Height
			} else {
				meta.width, meta.height = 1920, 1080
			}
		}
	}
	return meta
}

func isAtOrBelowLowestABRRung(width, height int, bps int64) bool {
	lowest := playback.StandardLadder[len(playback.StandardLadder)-1]
	if bps <= lowest.BitrateBPS {
		return true
	}
	if width > 0 && height > 0 && width <= lowest.Width && height <= lowest.Height {
		return true
	}
	return false
}

// buildTranscodeRFC6381Codecs computes an accurate RFC 6381 codec/profile/level
// string for a rendition's actual dimensions, bit depth, and audio codec.
func buildTranscodeRFC6381Codecs(vcodec, acodec string, width, height, bitDepth int, hasAudio bool) string {
	pixels := int64(width) * int64(height)
	var vTag string
	switch vcodec {
	case "av1":
		bdStr := "08"
		if bitDepth >= 10 {
			bdStr = "10"
		}
		levelIdx := "08" // Level 4.0 (1080p)
		switch {
		case pixels > 4096*2160 || width > 4096 || height > 2160:
			levelIdx = "13" // Level 5.1 (>4K)
		case pixels > 1920*1080 || width > 1920 || height > 1080:
			levelIdx = "12" // Level 5.0 (4K)
		case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
			levelIdx = "04" // Level 3.0 (480p)
		case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
			levelIdx = "05" // Level 3.1 (720p)
		}
		vTag = fmt.Sprintf("av01.0.%sM.%s", levelIdx, bdStr)
	case "hevc", "h265":
		profileCompat := "1.6"
		if bitDepth >= 10 {
			profileCompat = "2.4"
		}
		levelTag := "L120" // Level 4.0 (1080p)
		switch {
		case pixels > 4096*2160 || width > 4096 || height > 2160:
			levelTag = "L153" // Level 5.1 (>4K)
		case pixels > 1920*1080 || width > 1920 || height > 1080:
			levelTag = "L150" // Level 5.0 (4K)
		case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
			levelTag = "L90" // Level 3.0 (480p)
		case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
			levelTag = "L93" // Level 3.1 (720p)
		}
		vTag = fmt.Sprintf("hvc1.%s.%s.B0", profileCompat, levelTag)
	default:
		levelHex := "28" // Level 4.0 (1080p)
		switch {
		case pixels > 4096*2160 || width > 4096 || height > 2160:
			levelHex = "34" // Level 5.2 (>4K)
		case pixels > 1920*1080 || width > 1920 || height > 1080:
			levelHex = "33" // Level 5.1 (4K)
		case pixels > 0 && pixels <= 854*480 && width <= 854 && height <= 576:
			levelHex = "1E" // Level 3.0 (480p)
		case pixels > 0 && pixels <= 1280*720 && width <= 1280 && height <= 720:
			levelHex = "1F" // Level 3.1 (720p)
		}
		vTag = "avc1.6400" + levelHex
	}
	if !hasAudio {
		return vTag
	}
	aTag := "mp4a.40.2"
	if acodec == "opus" {
		aTag = "opus"
	}
	return vTag + "," + aTag
}

// ServeTranscodePlaylist implements Tier 3 Windowed Deterministic Transcode
// 0ms fixed-grid video media playlist generation purely from the active window
// duration (or AssetMeta.DurationMS when unwindowed). When LL-HLS parameters
// (ll=1 or _HLS_msn/_HLS_part) are present, it serves a spec-compliant LL-HLS
// playlist with #EXT-X-PART, #EXT-X-PRELOAD-HINT, and optional blocking reload.
func (s *Service) ServeTranscodePlaylist(ctx context.Context, w http.ResponseWriter, r *http.Request, assetID int64, profile, rawQuery string) error {
	if !isValidProfileHash(profile) {
		return ErrInvalidRequest
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, nil, asset.DurationMS)
	if win.durationMS <= 0 {
		return ErrInvalidRequest
	}
	startMS, err := parseStartMSQuery(rawQuery)
	if err != nil {
		return err
	}
	llParams, err := parseLLHLSPlaylistParams(rawQuery)
	if err != nil {
		return err
	}
	if llParams.enabled {
		return s.serveTranscodeLLHLSPlaylist(ctx, w, r, asset, backend, profile, rawQuery, win, startMS, llParams)
	}
	tq := ticketQueryOnly(rawQuery)
	body, err := hls.BuildFixedGridPlaylist(hls.FixedGridPlaylistSpec{
		DurationMS: win.durationMS,
		GridMS:     s.gridMS,
		StartMS:    startMS,
		InitURI:    appendQuery("init.mp4", tq),
		SegmentURI: func(index int, _, _ int64) string {
			return appendQuery(fmt.Sprintf("seg/%d.m4s", index), tq)
		},
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	writeBytesResponse(w, r, contentTypeHLS, cacheControlPlaylist, body)
	return nil
}

// ServeTranscodeSegment implements Tier 3 Windowed Deterministic Transcode
// video-only init.mp4 (segIndex == -1) and segN.m4s (segIndex >= 0) delivery
// through segcache.Store and TranscodeProvider (mode = "window_cmaf",
// Track = "video", AudioTrackIdx = -1).
func (s *Service) ServeTranscodeSegment(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	claims ticket.Claims,
	assetID int64,
	profile string,
	segIndex int,
) error {
	if err := s.authorizeTranscodeProfile(claims, profile); err != nil {
		return err
	}
	if decoded, ok := playback.DecodeProfileToken(strings.TrimSpace(profile)); ok && decoded.IsAudioOnly() {
		return ErrInvalidRequest
	}
	if segIndex < -1 {
		return ErrInvalidSegment
	}
	asset, backend, err := s.resolveAsset(ctx, assetID)
	if err != nil {
		return err
	}
	if err := validateTicketAssetRevision(claims, asset); err != nil {
		return err
	}
	win := resolveMediaWindow(ctx, &claims, asset.DurationMS)
	relStartMS, durMS, err := s.gridSlotBounds(win.durationMS, segIndex)
	if err != nil {
		return err
	}
	startMS := win.startMS + relStartMS
	if segIndex == -1 {
		startMS = win.startMS
	}
	trackKey := windowScopedTrack("video", win)

	key := segcache.SegmentKey{
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
		ProfileHash:   profile,
		Track:         trackKey,
		Index:         segIndex,
	}
	ct := contentTypeISOSegment
	if segIndex == -1 {
		ct = contentTypeMP4Video
	}

	buildReq := func(computeCtx context.Context) TranscodeRequest {
		return s.buildTranscodeVideoRequest(computeCtx, asset, backend, claims, profile, trackKey, segIndex, startMS, durMS)
	}

	// Warm segcache fast path: serve with exact Content-Length and zero chunked overhead.
	if s.segments != nil {
		if data, hitErr := s.segments.Get(ctx, key); hitErr == nil {
			writeBytesResponse(w, r, ct, cacheControlImmutable, mediaframe.RawPayload(data))
			return nil
		}
	}

	// Cold miss progressive streaming path for media segments when supported by transcoder.
	mfProg, hasMF := s.transcoder.(MediaFrameTranscodeProvider)
	prog, hasProg := s.transcoder.(ProgressiveTranscodeProvider)
	if (hasMF || hasProg) && segIndex >= 0 && (r == nil || r.Method != http.MethodHead) {
		req := buildReq(ctx)
		flusher, _ := w.(http.Flusher)
		headersWritten := false
		cacher, hasCacher := s.transcoder.(segmentCachingTranscoder)
		shouldPutCache := s.segments != nil && (!hasCacher || !cacher.CachesSegments())
		var (
			cacheBuf     []byte
			bundleBuild  mediaframe.BundleBuilder
			allPartsMeta = true
		)

		sKey := llhlsStreamKey{
			assetID:       asset.AssetID,
			mediaRevision: asset.MediaRevision,
			profileHash:   profile,
			track:         trackKey,
		}
		llStream := s.llhls.getOrCreate(sKey, s.now())
		llStarted, _ := llStream.beginSegment(segIndex, true)
		partIdx := 0
		partPutCtx := context.WithoutCancel(ctx)

		handleChunk := func(hdr mediaframe.Header, chunk []byte) error {
			if len(chunk) == 0 {
				return nil
			}
			// Publish completed chunk as an atomic LL-HLS part only when
			// this caller owns the segment slot, preventing concurrent part overwrites.
			if llStarted {
				s.publishLLHLSChunkWithHeader(partPutCtx, llStream, asset, profile, trackKey, segIndex, partIdx, durMS, hdr, chunk)
				partIdx++
			}

			if !headersWritten {
				w.Header().Set("Content-Type", ct)
				w.Header().Set("Cache-Control", cacheControlNoStore)
				w.WriteHeader(http.StatusOK)
				headersWritten = true
			}
			if shouldPutCache {
				if hdr.Type == mediaframe.TypePart {
					cp := make([]byte, len(chunk))
					copy(cp, chunk)
					bundleBuild.AddPart(hdr, cp)
				} else {
					allPartsMeta = false
				}
				cacheBuf = append(cacheBuf, chunk...)
			}
			if _, werr := w.Write(chunk); werr != nil {
				return werr
			}
			if flusher != nil {
				flusher.Flush()
			}
			return nil
		}

		var streamErr error
		if hasMF {
			_, streamErr = mfProg.StreamSegmentFrames(ctx, req, handleChunk)
		} else {
			_, streamErr = prog.StreamSegment(ctx, req, func(chunk []byte) error {
				return handleChunk(mediaframe.Header{}, chunk)
			})
		}
		if streamErr != nil {
			if llStarted {
				llStream.completeSegment(segIndex, streamErr)
			}
			if !headersWritten {
				return streamErr
			}
			// Abort the HTTP response so proxies and players never observe a clean
			// chunked EOF over a truncated segment.
			panic(http.ErrAbortHandler)
		}
		if shouldPutCache && len(cacheBuf) > 0 {
			if allPartsMeta && bundleBuild.Len() > 0 {
				_ = s.segments.Put(partPutCtx, key, bundleBuild.Build())
			} else {
				_ = s.segments.Put(partPutCtx, key, cacheBuf)
			}
		}
		if llStarted || partIdx > 0 {
			llStream.completeSegment(segIndex, nil)
		}
		if !headersWritten {
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Cache-Control", cacheControlNoStore)
			w.WriteHeader(http.StatusOK)
		}
		return nil
	}

	data, err := s.getOrEnsureTranscodedSegment(ctx, key, func(computeCtx context.Context) ([]byte, error) {
		if s.transcoder == nil {
			return nil, ErrNoTranscoder
		}
		return s.transcoder.EnsureSegment(computeCtx, buildReq(computeCtx))
	})
	if err != nil {
		return err
	}

	writeBytesResponse(w, r, ct, cacheControlImmutable, mediaframe.RawPayload(data))
	return nil
}

// BuildTranscodeRequest resolves AssetMeta, read-only storage.Backend, and any
// precomputed goby.idx.v1 index locally on this node so a Compute Owner can
// execute a peer-forwarded segment request with zero media bytes on the wire.
func (s *Service) BuildTranscodeRequest(ctx context.Context, p InternalTranscodeParams) (TranscodeRequest, error) {
	if p.AssetID <= 0 || !isValidProfileHash(p.ProfileHash) || strings.TrimSpace(p.Track) == "" {
		return TranscodeRequest{}, ErrInvalidRequest
	}
	if p.SegmentIndex < -1 {
		return TranscodeRequest{}, ErrInvalidSegment
	}
	if p.Mode != TranscodeModeWindowCMAF && p.Mode != TranscodeModeAudioCMAF {
		return TranscodeRequest{}, ErrInvalidRequest
	}

	asset, backend, err := s.resolveAsset(ctx, p.AssetID)
	if err != nil {
		return TranscodeRequest{}, err
	}
	if p.MediaRevision > 0 && asset.MediaRevision == 0 {
		asset.MediaRevision = p.MediaRevision
	}

	gridMS := p.GridMS
	if gridMS <= 0 {
		gridMS = s.gridMS
	}

	specPtr := p.Spec
	if specPtr == nil {
		if spec, ok := s.LookupTranscodeSpec(p.ProfileHash); ok {
			specCopy := spec
			specPtr = &specCopy
		}
	}

	claims := ticket.Claims{
		SessionID:     p.SessionID,
		UserID:        p.UserID,
		PolicyVersion: p.PolicyVersion,
		AuthGen:       p.AuthGen,
		AssetID:       asset.AssetID,
		MediaRevision: asset.MediaRevision,
	}
	if rc, ok := requestClaimsFromContext(ctx); ok {
		if claims.PolicyVersion == 0 {
			claims.PolicyVersion = rc.PolicyVersion
		}
		if claims.AuthGen == 0 {
			claims.AuthGen = rc.AuthGen
		}
	}

	switch p.Mode {
	case TranscodeModeAudioCMAF:
		audioIdx := p.AudioTrackIdx
		canonicalTrack := strings.TrimSpace(p.Track)
		if parsedIdx, parsedTrack, parseErr := parseHybridAudioTrack(canonicalTrack); parseErr == nil {
			if audioIdx < 0 {
				audioIdx = parsedIdx
			}
			canonicalTrack = parsedTrack
		}

		var (
			cached   *cachedMediaIndex
			schedule []cmaf.SegmentSpec
			startMS  = p.StartMS
			durMS    = p.DurationMS
		)
		if idxCached, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && len(idxCached.segments) > 0 {
			cached = idxCached
			schedule = idxCached.segments
			if p.SegmentIndex >= 0 {
				if p.SegmentIndex >= len(schedule) {
					return TranscodeRequest{}, ErrInvalidSegment
				}
				if durMS <= 0 {
					startMS = schedule[p.SegmentIndex].StartMS
					durMS = schedule[p.SegmentIndex].DurationMS()
				}
			}
		} else if p.SegmentIndex >= 0 && durMS <= 0 {
			startMS, durMS, err = s.gridSlotBounds(asset.DurationMS, p.SegmentIndex)
			if err != nil {
				return TranscodeRequest{}, err
			}
		}

		req := TranscodeRequest{
			Mode:            TranscodeModeAudioCMAF,
			Asset:           asset,
			Backend:         backend,
			Claims:          claims,
			ProfileHash:     p.ProfileHash,
			Track:           canonicalTrack,
			AudioTrackIdx:   audioIdx,
			SegmentIndex:    p.SegmentIndex,
			GridMS:          gridMS,
			StartMS:         startMS,
			DurationMS:      durMS,
			Spec:            specPtr,
			SegmentSchedule: schedule,
		}
		if cached != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
			s.attachDemuxWindowReader(&req, cached, asset, backend, false, audioIdx, false)
		}
		return req, nil

	default: // TranscodeModeWindowCMAF
		startMS := p.StartMS
		durMS := p.DurationMS
		if p.SegmentIndex >= 0 && durMS <= 0 {
			startMS, durMS, err = s.gridSlotBounds(asset.DurationMS, p.SegmentIndex)
			if err != nil {
				return TranscodeRequest{}, err
			}
		}
		trackName := strings.TrimSpace(p.Track)
		isVideoOnlyTrack := trackName == "video" || strings.HasPrefix(trackName, "video@")
		audioIdx := p.AudioTrackIdx
		if isVideoOnlyTrack {
			audioIdx = -1
			if specPtr != nil {
				specCopy := *specPtr
				specCopy.AudioCodec = ""
				specCopy.AudioChannels = 0
				specCopy.SelectedAudioIdx = -1
				specPtr = &specCopy
			}
		} else if audioIdx < 0 && len(asset.AudioTracks) > 0 {
			audioIdx = defaultAudioTrackIndex(asset)
			if specPtr != nil && specPtr.SelectedAudioIdx >= 0 && hasAudioTrackIndex(asset, specPtr.SelectedAudioIdx) {
				audioIdx = specPtr.SelectedAudioIdx
			}
		}
		req := TranscodeRequest{
			Mode:          TranscodeModeWindowCMAF,
			Asset:         asset,
			Backend:       backend,
			Claims:        claims,
			ProfileHash:   p.ProfileHash,
			Track:         trackName,
			AudioTrackIdx: audioIdx,
			SegmentIndex:  p.SegmentIndex,
			GridMS:        gridMS,
			StartMS:       startMS,
			DurationMS:    durMS,
			Spec:          specPtr,
		}
		needsEmbeddedSub := specPtr != nil && specPtr.BurnSubtitleIdx >= 0 && !isExternalSubtitleIndex(asset, specPtr.BurnSubtitleIdx)
		if isCMAFIndexableContainer(asset.Container, asset.RelPath) && (!needsEmbeddedSub || isMKVContainer(asset.Container, asset.RelPath)) {
			if cached, idxErr := s.getOrLoadIndex(ctx, asset, backend); idxErr == nil && cached.index.VideoTrack != nil && len(cached.segments) > 0 {
				s.attachDemuxWindowReader(&req, cached, asset, backend, true, audioIdx, needsEmbeddedSub)
			}
		}
		return req, nil
	}
}

func (s *Service) getOrEnsureTranscodedSegment(
	ctx context.Context,
	key segcache.SegmentKey,
	computeFn func(context.Context) ([]byte, error),
) ([]byte, error) {
	if cacher, ok := s.transcoder.(segmentCachingTranscoder); ok && cacher.CachesSegments() {
		if data, err := s.segments.Get(ctx, key); err == nil {
			return data, nil
		}
		return computeFn(ctx)
	}
	return s.segments.GetOrCompute(ctx, key, computeFn)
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
		if s.clusterCache != nil {
			ra = s.clusterCache.newReaderAt(computeCtx, backend, asset)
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

func (s *Service) gridSlotBounds(durationMS int64, segIndex int) (startMS, durMS int64, err error) {
	if segIndex == -1 {
		return 0, 0, nil
	}
	if segIndex < 0 {
		return 0, 0, ErrInvalidSegment
	}
	startMS = int64(segIndex) * s.gridMS
	if durationMS > 0 {
		rem := durationMS - startMS
		if rem <= 0 || (segIndex > 0 && rem < hls.MinFixedGridTailMS) {
			return 0, 0, ErrInvalidSegment
		}
		durMS = min(s.gridMS, rem)
		if rem > s.gridMS && rem-s.gridMS < hls.MinFixedGridTailMS {
			durMS = rem
		}
	} else {
		durMS = s.gridMS
	}
	return startMS, durMS, nil
}

func (s *Service) getOrLoadIndex(ctx context.Context, asset AssetMeta, backend storage.Backend) (*cachedMediaIndex, error) {
	key := indexCacheKey{assetID: asset.AssetID, mediaRev: asset.MediaRevision}
	return s.indexCache.getOrLoad(ctx, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
		videoIdx, audioIdxs := ResolveIndexTrackSelection(asset)

		// L2: load precomputed goby.idx.v2 from BlobStore without opening source media.
		if s.blobs != nil && asset.IndexBlobKey != "" {
			if idx, prebuilt, ok := s.loadPrecomputedIndexBlob(loadCtx, asset, videoIdx, audioIdxs); ok {
				s.indexBlobHits.Add(1)
				return s.buildCachedMediaIndex(idx, prebuilt), nil
			}
			s.indexBlobCorrupt.Add(1)
		}

		// L3: fall back to direct source container indexing via storage.Backend.
		s.indexBlobMisses.Add(1)
		ra, size, err := backend.OpenReaderAt(loadCtx, asset.RelPath)
		if err != nil {
			return nil, mapStorageError(err)
		}
		defer func() { _ = ra.Close() }()

		idx, err := cmaf.IndexMultiAudio(ra, size, videoIdx, audioIdxs)
		if err != nil && len(audioIdxs) > 0 {
			// Fall back to video-only (or MKV auto-discovered) indexing so Tier 2
			// Demuxed Hybrid can still serve pure-Go CMAF video even when audio
			// track metadata is out of sync or non-CMAF.
			idx, err = cmaf.IndexMultiAudio(ra, size, videoIdx, nil)
		}
		if err != nil {
			return nil, err
		}

		if s.onIndexMiss != nil && isCMAFIndexableContainer(asset.Container, asset.RelPath) {
			select {
			case s.onIndexMissSem <- struct{}{}:
				missCtx := context.WithoutCancel(loadCtx)
				go func(a AssetMeta) {
					defer func() { <-s.onIndexMissSem }()
					s.onIndexMiss(missCtx, a)
				}(asset)
			default:
			}
		}

		return s.buildCachedMediaIndex(idx, nil), nil
	})
}

func (s *Service) loadPrecomputedIndexBlob(
	ctx context.Context,
	asset AssetMeta,
	expectedVideoIdx int,
	expectedAudioIdxs []int,
) (*cmaf.MultiAudioIndex, *cmaf.PrebuiltInits, bool) {
	rc, size, err := s.blobs.Get(ctx, asset.IndexBlobKey)
	if err != nil {
		return nil, nil, false
	}
	if size > cmaf.MaxIndexMemoryBytes {
		_ = rc.Close()
		return nil, nil, false
	}
	raw, readErr := io.ReadAll(io.LimitReader(rc, cmaf.MaxIndexMemoryBytes+1))
	_ = rc.Close()
	if readErr != nil || int64(len(raw)) > cmaf.MaxIndexMemoryBytes {
		return nil, nil, false
	}
	idx, prebuilt, err := cmaf.UnmarshalMultiAudioIndex(raw, asset.FileSize)
	if err != nil {
		return nil, nil, false
	}
	if !indexMatchesSelectedTracks(idx, expectedVideoIdx, expectedAudioIdxs) {
		return nil, nil, false
	}
	return idx, prebuilt, true
}

func indexMatchesSelectedTracks(idx *cmaf.MultiAudioIndex, expectedVideoIdx int, expectedAudioIdxs []int) bool {
	if idx == nil || idx.VideoTrackIdx != expectedVideoIdx {
		return false
	}
	if expectedVideoIdx >= 0 && idx.VideoTrack == nil {
		return false
	}
	if len(idx.AudioTracks) == 0 || len(expectedAudioIdxs) == 0 {
		// Video-only fallback index or auto-discovered MKV track index.
		return true
	}
	if len(idx.AudioTracks) != len(expectedAudioIdxs) {
		return false
	}
	for i, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex != expectedAudioIdxs[i] {
			return false
		}
	}
	return true
}

func (s *Service) buildCachedMediaIndex(idx *cmaf.MultiAudioIndex, prebuilt *cmaf.PrebuiltInits) *cachedMediaIndex {
	var videoCodec string
	if idx.VideoTrack != nil {
		if cs, csErr := cmaf.CodecString(*idx.VideoTrack); csErr == nil {
			videoCodec = cs
		}
	}
	audioCodecs := make([]string, len(idx.AudioTracks))
	for i, tr := range idx.AudioTracks {
		if !tr.CMAFMuxable {
			continue
		}
		if cs, csErr := cmaf.CodecString(tr.Config); csErr == nil {
			audioCodecs[i] = cs
		}
	}
	memBytes := idx.MemoryBytes()
	if prebuilt != nil {
		memBytes += int64(len(prebuilt.Video))
		for _, a := range prebuilt.Audios {
			memBytes += int64(len(a))
		}
	}
	if memBytes < 1024 {
		memBytes = 1024
	}
	return &cachedMediaIndex{
		index:         idx,
		segments:      idx.Segments(s.gridMS),
		videoCodec:    videoCodec,
		audioCodecs:   audioCodecs,
		prebuiltInits: prebuilt,
		sizeBytes:     memBytes,
	}
}

// ResolveIndexTrackSelection computes the deterministic 0-based video and audio
// container track indices selected when indexing asset. For Matroska/WebM assets,
// all audio tracks (including non-CMAF Blu-ray/legacy codecs such as TrueHD, DTS,
// PCM, Vorbis, and MP3) are included so goby.idx.v2 captures the full track table.
func ResolveIndexTrackSelection(asset AssetMeta) (videoIdx int, audioIdxs []int) {
	if isMKVContainer(asset.Container, asset.RelPath) {
		return resolveVideoTrackIndex(asset), selectAllAudioTrackIndices(asset)
	}
	return resolveVideoTrackIndex(asset), selectCMAFAudioTrackIndices(asset)
}

// IsCMAFIndexableContainer reports whether container/relPath is a CMAF-indexable
// MP4/MOV/MKV/WebM container.
func IsCMAFIndexableContainer(container, relPath string) bool {
	return isCMAFIndexableContainer(container, relPath)
}

func resolveVideoTrackIndex(asset AssetMeta) int {
	if asset.Video != nil && asset.Video.Index >= 0 {
		return asset.Video.Index
	}
	taken := make(map[int]bool, len(asset.AudioTracks)+len(asset.Subtitles))
	for _, a := range asset.AudioTracks {
		if a.Index >= 0 {
			taken[a.Index] = true
		}
	}
	for _, sub := range asset.Subtitles {
		if !sub.IsExternal && sub.Index >= 0 {
			taken[sub.Index] = true
		}
	}
	for idx := 0; idx < 16; idx++ {
		if !taken[idx] {
			return idx
		}
	}
	return 0
}

func selectAllAudioTrackIndices(asset AssetMeta) []int {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(asset.AudioTracks))
	out := make([]int, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		if tr.Index < 0 || seen[tr.Index] {
			continue
		}
		seen[tr.Index] = true
		out = append(out, tr.Index)
	}
	return out
}

func selectCMAFAudioTrackIndices(asset AssetMeta) []int {
	if len(asset.AudioTracks) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(asset.AudioTracks))
	out := make([]int, 0, len(asset.AudioTracks))
	for _, tr := range asset.AudioTracks {
		if tr.Index < 0 || seen[tr.Index] {
			continue
		}
		if tr.Codec != "" && !isCMAFAudioCodecName(tr.Codec) {
			continue
		}
		seen[tr.Index] = true
		out = append(out, tr.Index)
	}
	return out
}

func isCMAFAudioCodecName(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "mp4a", "opus", "ac3", "ac-3", "eac3", "ec-3", "flac":
		return true
	default:
		return false
	}
}

func resolveRemuxTrack(idx *cmaf.MultiAudioIndex, track string) (isVideo bool, audioPos int, canonical string, err error) {
	if track == "video" {
		if idx.VideoTrack == nil {
			return false, -1, "", ErrTrackNotFound
		}
		return true, -1, "video", nil
	}
	if raw, ok := strings.CutPrefix(track, "audio-"); ok {
		n, parseErr := strconv.Atoi(raw)
		if parseErr != nil || n < 0 {
			return false, -1, "", ErrTrackNotFound
		}
		for pos, tr := range idx.AudioTracks {
			if tr.ContainerTrackIndex == n {
				if !tr.CMAFMuxable {
					return false, -1, "", ErrTrackNotFound
				}
				return false, pos, fmt.Sprintf("audio-%d", tr.ContainerTrackIndex), nil
			}
		}
		if n < len(idx.AudioTracks) && idx.AudioTracks[n].CMAFMuxable {
			return false, n, fmt.Sprintf("audio-%d", idx.AudioTracks[n].ContainerTrackIndex), nil
		}
	}
	return false, -1, "", ErrTrackNotFound
}

func parseHybridAudioTrack(track string) (audioIdx int, canonical string, err error) {
	raw := track
	if trimmed, ok := strings.CutPrefix(track, "audio-"); ok {
		raw = trimmed
	}
	n, parseErr := strconv.Atoi(raw)
	if parseErr != nil || n < 0 {
		return -1, "", ErrTrackNotFound
	}
	return n, fmt.Sprintf("audio-%d", n), nil
}

func defaultAudioTrackIndex(asset AssetMeta) int {
	if len(asset.AudioTracks) == 0 {
		return -1
	}
	for _, tr := range asset.AudioTracks {
		if tr.IsDefault {
			return tr.Index
		}
	}
	return asset.AudioTracks[0].Index
}

func indexAudioMeta(tracks []TrackMeta) map[int]TrackMeta {
	out := make(map[int]TrackMeta, len(tracks))
	for _, tr := range tracks {
		out[tr.Index] = tr
	}
	return out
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

// --- Bounded LRU CMAF index cache with singleflight deduplication ---

type indexCacheKey struct {
	assetID  int64
	mediaRev int32
}

type cachedMediaIndex struct {
	index         *cmaf.MultiAudioIndex
	segments      []cmaf.SegmentSpec
	videoCodec    string
	audioCodecs   []string
	prebuiltInits *cmaf.PrebuiltInits
	sizeBytes     int64
}

type indexCacheEntry struct {
	key   indexCacheKey
	value *cachedMediaIndex
}

type mediaIndexCache struct {
	maxItems int
	maxBytes int64

	mu        sync.Mutex
	usedBytes int64
	items     map[indexCacheKey]*list.Element
	lru       *list.List

	flights *singleflight.Group[indexCacheKey, *cachedMediaIndex]
}

func newMediaIndexCache(maxItems int, maxBytes int64) *mediaIndexCache {
	if maxItems <= 0 {
		maxItems = defaultIndexCacheMaxItems
	}
	if maxBytes <= 0 {
		maxBytes = defaultIndexCacheMaxBytes
	}
	return &mediaIndexCache{
		maxItems: maxItems,
		maxBytes: maxBytes,
		items:    make(map[indexCacheKey]*list.Element),
		lru:      list.New(),
		flights:  singleflight.New[indexCacheKey, *cachedMediaIndex](defaultIndexLoadTimeout),
	}
}

func (c *mediaIndexCache) get(key indexCacheKey) (*cachedMediaIndex, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(el)
	return el.Value.(*indexCacheEntry).value, true
}

func (c *mediaIndexCache) put(key indexCacheKey, val *cachedMediaIndex) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		old := el.Value.(*indexCacheEntry)
		c.usedBytes -= old.value.sizeBytes
		old.value = val
		c.usedBytes += val.sizeBytes
		c.lru.MoveToFront(el)
		c.evictLocked()
		return
	}
	el := c.lru.PushFront(&indexCacheEntry{key: key, value: val})
	c.items[key] = el
	c.usedBytes += val.sizeBytes
	c.evictLocked()
}

func (c *mediaIndexCache) evictLocked() {
	for (c.lru.Len() > c.maxItems || c.usedBytes > c.maxBytes) && c.lru.Len() > 1 {
		victim := c.lru.Back()
		if victim == nil {
			break
		}
		ent := victim.Value.(*indexCacheEntry)
		c.usedBytes -= ent.value.sizeBytes
		delete(c.items, ent.key)
		c.lru.Remove(victim)
	}
}

func (c *mediaIndexCache) getOrLoad(
	ctx context.Context,
	key indexCacheKey,
	load func(context.Context) (*cachedMediaIndex, error),
) (*cachedMediaIndex, error) {
	if val, ok := c.get(key); ok {
		return val, nil
	}
	return c.flights.Do(ctx, key, func(loadCtx context.Context) (*cachedMediaIndex, error) {
		if val, ok := c.get(key); ok {
			return val, nil
		}
		val, err := load(loadCtx)
		if err == nil && val != nil {
			c.put(key, val)
		}
		return val, err
	})
}

// --- Hybrid relative URI resolution & Demux-at-Edge GOP window streaming ---

func resolveHybridVideoURI(r *http.Request, assetID int64, profile string) string {
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		var (
			base    string
			matched bool
		)
		if prefix, ok := strings.CutSuffix(p, "/hybrid/"+profile+"/master.m3u8"); ok {
			base = prefix
			matched = true
		} else if idx := strings.LastIndex(p, "/hybrid/"); idx >= 0 && strings.HasSuffix(p, "/master.m3u8") {
			base = p[:idx]
			matched = true
		}
		if matched {
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/remux/video/main.m3u8")
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return fmt.Sprintf("/media/v1/assets/%d/remux/video/main.m3u8", assetID)
}

func resolveTranscodeSiblingURI(r *http.Request, assetID int64, profile, rungProfile string) string {
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		var (
			base    string
			matched bool
		)
		if prefix, ok := strings.CutSuffix(p, "/"+profile+"/master.m3u8"); ok {
			base = prefix
			matched = true
		} else if idx := strings.LastIndex(p, "/transcode/"); idx >= 0 && strings.HasSuffix(p, "/master.m3u8") {
			base = p[:idx+len("/transcode")]
			matched = true
		}
		if matched {
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/" + rungProfile + "/video/main.m3u8")
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return resolveTranscodeAssetURI(r, assetID, rungProfile, "video/main.m3u8")
}

// resolveTranscodeAssetURI constructs an absolute URI under
// /media/v1/assets/{assetID}/transcode/{profile}/{suffix}, preserving any
// reverse-proxy subpath or X-Forwarded-Prefix from r so Tier 1/2 -> Tier 3
// runtime fallbacks stay within the existing asset ticket AllowedPrefix.
func resolveTranscodeAssetURI(r *http.Request, assetID int64, profile, suffix string) string {
	assetNeedle := fmt.Sprintf("/assets/%d/", assetID)
	if r != nil && r.URL != nil && r.URL.Path != "" {
		p := path.Clean(r.URL.Path)
		if idx := strings.LastIndex(p, assetNeedle); idx >= 0 {
			base := p[:idx+len(assetNeedle)] + "transcode/" + profile
			if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" &&
				base != fwd && !strings.HasPrefix(base, fwd+"/") {
				base = fwd + base
			}
			candidate := path.Clean(base + "/" + suffix)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	fallback := fmt.Sprintf("/media/v1/assets/%d/transcode/%s/%s", assetID, profile, suffix)
	if r != nil {
		if fwd := sanitizeForwardedPrefix(r.Header.Get("X-Forwarded-Prefix")); fwd != "" {
			candidate := path.Clean(fwd + fallback)
			if hls.ValidManifestURI(candidate) {
				return candidate
			}
		}
	}
	return fallback
}

func sanitizeForwardedPrefix(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if i := strings.IndexByte(raw, ','); i >= 0 {
		raw = strings.TrimSpace(raw[:i])
	}
	if !strings.HasPrefix(raw, "/") || strings.Contains(raw, "..") {
		return ""
	}
	cleaned := path.Clean(raw)
	if cleaned == "/" || cleaned == "." || !strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}

func isMKVContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

func isCMAFIndexableContainer(container, relPath string) bool {
	key := strings.ToLower(strings.TrimSpace(container))
	if key == "" {
		key = strings.TrimPrefix(strings.ToLower(path.Ext(relPath)), ".")
	}
	switch key {
	case "mp4", "m4v", "mov", "mkv", "matroska", "webm":
		return true
	default:
		return false
	}
}

func findAudioTrackPos(idx *cmaf.MultiAudioIndex, containerTrackIdx int) int {
	if idx == nil || containerTrackIdx < 0 {
		return -1
	}
	for pos, tr := range idx.AudioTracks {
		if tr.ContainerTrackIndex == containerTrackIdx && tr.CMAFMuxable {
			return pos
		}
	}
	return -1
}

// attachDemuxWindowReader attaches a Demux-at-Edge bounded GOP window reader to
// req. For Matroska/WebM assets with a pre-assembled raw header in goby.idx.v2,
// it attaches a raw Matroska window stream ("matroska") supporting ALL audio
// codecs (including TrueHD, DTS-HD, PCM, Vorbis, MP3) and embedded subtitles
// (PGS, VobSub, ASS, SRT) with zero re-muxing. For MP4 assets, it attaches a
// remuxed fMP4 window stream ("mp4") when the selected audio track is CMAF-muxable.
func (s *Service) attachDemuxWindowReader(
	req *TranscodeRequest,
	cached *cachedMediaIndex,
	asset AssetMeta,
	backend storage.Backend,
	includeVideo bool,
	audioIdx int,
	needsEmbeddedSub bool,
) {
	if req == nil || cached == nil || cached.index == nil || len(cached.segments) == 0 {
		return
	}
	if cached.index.Container == "mkv" && cached.index.HasMKVRawHeader() {
		extraLeadingCues := 0
		if needsEmbeddedSub {
			// Back up one additional CuePoint so embedded subtitle cues that began
			// before the immediately preceding keyframe cluster and span into the
			// window are preserved for burn-in.
			extraLeadingCues = 1
		}
		req.DemuxInputFormat = "matroska"
		req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, int64, error) {
			return s.streamMKVRawWindow(readCtx, asset, backend, cached, winStartMS, winMS, extraLeadingCues)
		}
		return
	}
	if !includeVideo {
		if audioPos := findAudioTrackPos(cached.index, audioIdx); audioPos >= 0 {
			req.DemuxInputFormat = "mp4"
			req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, int64, error) {
				return s.streamDemuxWindow(readCtx, asset, backend, cached, false, audioPos, winStartMS, winMS)
			}
		}
		return
	}
	if needsEmbeddedSub || cached.index.VideoTrack == nil {
		return
	}
	audioPos := -1
	if audioIdx >= 0 {
		audioPos = findAudioTrackPos(cached.index, audioIdx)
		if audioPos < 0 {
			return
		}
	}
	req.DemuxInputFormat = "mp4"
	req.DemuxWindowReader = func(readCtx context.Context, winStartMS, winMS int64) (io.ReadCloser, int64, error) {
		return s.streamDemuxWindow(readCtx, asset, backend, cached, true, audioPos, winStartMS, winMS)
	}
}

func hasAudioTrackIndex(asset AssetMeta, idx int) bool {
	if len(asset.AudioTracks) == 0 {
		return false
	}
	for _, tr := range asset.AudioTracks {
		if tr.Index == idx {
			return true
		}
	}
	return false
}

func isExternalSubtitleIndex(asset AssetMeta, idx int) bool {
	for _, sub := range asset.Subtitles {
		if sub.Index == idx {
			return sub.IsExternal || sub.BlobKey != ""
		}
	}
	return false
}

// selectWindowSegments returns the keyframe-aligned natural GOP segments
// covering [startMS, startMS + windowMS), or [startMS, EOF) when windowMS <= 0.
func selectWindowSegments(segments []cmaf.SegmentSpec, startMS, windowMS int64) []cmaf.SegmentSpec {
	if len(segments) == 0 {
		return nil
	}
	if startMS < 0 {
		startMS = 0
	}
	hasEnd := windowMS > 0
	endMS := startMS + windowMS

	out := make([]cmaf.SegmentSpec, 0, min(len(segments), 8))
	for _, seg := range segments {
		if seg.EndMS <= startMS && !(seg.StartMS == startMS && seg.EndMS == startMS) {
			continue
		}
		if hasEnd && seg.StartMS >= endMS {
			break
		}
		out = append(out, seg)
	}
	if len(out) == 0 {
		if startMS < segments[0].StartMS {
			return segments[:1]
		}
		return segments[len(segments)-1:]
	}
	return out
}

// openDemuxWindowStream opens a bounded GOP window stream covering
// [startMS, startMS + windowMS) (or [startMS, EOF) when windowMS <= 0) for an
// indexable MP4/MKV asset so FFmpeg only reads the requested GOP window,
// returning the stream reader and exact keyframe preRollMS before startMS.
// For MKV assets, it streams a raw Matroska window preserving all audio and
// subtitle codecs verbatim; for MP4 assets, it streams a remuxed fMP4 window.
func (s *Service) openDemuxWindowStream(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	audioTrackIdx int,
	startMS, windowMS int64,
) (io.ReadCloser, int64, error) {
	if !isCMAFIndexableContainer(asset.Container, asset.RelPath) {
		return nil, 0, cmaf.ErrUnsupported
	}
	cached, err := s.getOrLoadIndex(ctx, asset, backend)
	if err != nil {
		return nil, 0, err
	}
	if cached.index.Container == "mkv" && cached.index.HasMKVRawHeader() {
		return s.streamMKVRawWindow(ctx, asset, backend, cached, startMS, windowMS, 0)
	}
	if cached.index.VideoTrack == nil || len(cached.segments) == 0 {
		return nil, 0, ErrTrackNotFound
	}
	audioPos := -1
	if audioTrackIdx >= 0 {
		audioPos = findAudioTrackPos(cached.index, audioTrackIdx)
		if audioPos < 0 {
			return nil, 0, cmaf.ErrUnsupported
		}
	}
	return s.streamDemuxWindow(ctx, asset, backend, cached, true, audioPos, startMS, windowMS)
}

func (s *Service) streamMKVRawWindow(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	cached *cachedMediaIndex,
	startMS, windowMS int64,
	extraLeadingCues int,
) (io.ReadCloser, int64, error) {
	if cached == nil || cached.index == nil || !cached.index.HasMKVRawHeader() {
		return nil, 0, ErrInvalidSegment
	}
	var endMS int64
	if windowMS > 0 {
		endMS = startMS + windowMS
	}
	span, err := cmaf.ResolveMKVWindowSpanWithExtraCues(cached.index, startMS, endMS, extraLeadingCues)
	if err != nil {
		return nil, 0, err
	}

	var (
		ra      io.ReaderAt
		closeRA func()
	)
	if s.clusterCache != nil {
		ra = s.clusterCache.newReaderAt(ctx, backend, asset)
		closeRA = func() {}
	} else {
		rac, _, openErr := backend.OpenReaderAt(ctx, asset.RelPath)
		if openErr != nil {
			return nil, 0, mapStorageError(openErr)
		}
		ra = rac
		closeRA = func() { _ = rac.Close() }
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
		case <-done:
		}
	}()

	go func() {
		defer close(done)
		defer closeRA()

		if wErr := cmaf.WriteMKVRawWindowWithExtraCues(ctx, ra, cached.index, startMS, endMS, extraLeadingCues, pw); wErr != nil {
			_ = pw.CloseWithError(wErr)
			return
		}
		_ = pw.Close()
	}()

	return pr, span.PreRollMS, nil
}

func (s *Service) streamDemuxWindow(
	ctx context.Context,
	asset AssetMeta,
	backend storage.Backend,
	cached *cachedMediaIndex,
	includeVideo bool,
	audioPos int,
	startMS, windowMS int64,
) (io.ReadCloser, int64, error) {
	if cached == nil || cached.index == nil || len(cached.segments) == 0 {
		return nil, 0, ErrInvalidSegment
	}
	if includeVideo && cached.index.VideoTrack == nil {
		return nil, 0, ErrTrackNotFound
	}
	if !includeVideo && (audioPos < 0 || audioPos >= len(cached.index.AudioTracks)) {
		return nil, 0, ErrTrackNotFound
	}

	selected := selectWindowSegments(cached.segments, startMS, windowMS)
	if len(selected) == 0 {
		return nil, 0, ErrInvalidSegment
	}
	preRollMS := max(int64(0), startMS-selected[0].StartMS)

	var (
		initBytes []byte
		err       error
	)
	switch {
	case includeVideo && audioPos >= 0:
		vCfg := *cached.index.VideoTrack
		vCfg.TrackID = 1
		aCfg := cached.index.AudioTracks[audioPos].Config
		aCfg.TrackID = 2
		initBytes, err = cmaf.BuildInitSegment([]cmaf.TrackConfig{vCfg, aCfg})
	case includeVideo:
		initBytes, err = cached.index.BuildVideoInitSegment()
	default:
		initBytes, err = cached.index.BuildAudioInitSegment(audioPos)
	}
	if err != nil {
		return nil, 0, err
	}

	ra, _, err := backend.OpenReaderAt(ctx, asset.RelPath)
	if err != nil {
		return nil, 0, mapStorageError(err)
	}

	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = pw.CloseWithError(ctx.Err())
		case <-done:
		}
	}()

	go func() {
		defer close(done)
		defer func() { _ = ra.Close() }()

		if _, wErr := pw.Write(initBytes); wErr != nil {
			_ = pw.CloseWithError(wErr)
			return
		}

		for i, seg := range selected {
			if ctxErr := ctx.Err(); ctxErr != nil {
				_ = pw.CloseWithError(ctxErr)
				return
			}
			seq := uint32(i + 1)
			var (
				segBytes []byte
				segErr   error
			)
			switch {
			case includeVideo && audioPos >= 0:
				vTr, vErr := cached.index.ReadVideoSegment(ra, seg)
				if vErr != nil {
					_ = pw.CloseWithError(vErr)
					return
				}
				vTr.TrackID = 1
				tracks := make([]cmaf.SegmentTrack, 0, 2)
				tracks = append(tracks, vTr)
				aTr, aErr := cached.index.ReadAudioSegment(ra, audioPos, seg)
				if aErr != nil {
					// Tail segments whose video extends slightly past audio may return
					// segment_empty; propagate all real storage/read/malformed errors
					// instead of silently dropping audio.
					if !errors.Is(aErr, cmaf.ErrFallback{Reason: "segment_empty"}) {
						_ = pw.CloseWithError(aErr)
						return
					}
				} else if len(aTr.Samples) > 0 {
					aTr.TrackID = 2
					tracks = append(tracks, aTr)
				}
				segBytes, segErr = cmaf.BuildMediaSegment(seq, tracks)
			case includeVideo:
				segBytes, segErr = cached.index.BuildVideoMediaSegment(ra, seq, seg)
			default:
				segBytes, segErr = cached.index.BuildAudioMediaSegment(ra, audioPos, seq, seg)
			}
			if segErr != nil {
				_ = pw.CloseWithError(segErr)
				return
			}
			if _, wErr := pw.Write(segBytes); wErr != nil {
				_ = pw.CloseWithError(wErr)
				return
			}
		}
		_ = pw.Close()
	}()

	return pr, preRollMS, nil
}
